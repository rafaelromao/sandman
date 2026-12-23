// Command reviewevalhelper exposes Sandman's production review code to the
// review evaluation harness (scripts/review_skill_eval.py): it installs the
// embedded skills, renders the reviewer prompt exactly as the daemon does and
// checks a decision against the review report contract.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/review"
	"github.com/rafaelromao/sandman/internal/reviewpub"
	"github.com/rafaelromao/sandman/internal/skill"
)

// productionCase is the subset of a production-path evaluation case that
// shapes the reviewer prompt. Paths are relative to the case directory.
type productionCase struct {
	Head        string `json:"head"`
	BaseBranch  string `json:"base_branch"`
	PullRequest struct {
		Number   int    `json:"number"`
		Title    string `json:"title"`
		BodyFile string `json:"body_file"`
	} `json:"pull_request"`
	WorkItem struct {
		Number   int    `json:"number"`
		BodyFile string `json:"body_file"`
	} `json:"work_item"`
	Focus   string `json:"focus"`
	History []struct {
		File      string    `json:"file"`
		CreatedAt time.Time `json:"created_at"`
	} `json:"history"`
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "reviewevalhelper:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: reviewevalhelper install-skills|materialize|render|check [flags]")
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "install-skills":
		home := flags.String("home", "", "isolated HOME that receives the shared skills")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		return skill.Sync(skill.SyncOptions{HomeDir: *home})
	case "materialize":
		worktree := flags.String("worktree", "", "review worktree")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		// The daemon copies the quality rules into every review worktree.
		path := filepath.Join(*worktree, ".sandman", "reviews", "quality-rules.md")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return atomicfs.WriteAtomic(path, []byte(prompt.DefaultQualityRules()), 0o644)
	case "render":
		caseDir := flags.String("case", "", "production case directory")
		template := flags.String("template", "", "project review prompt; empty renders the built-in default")
		runDir := flags.String("run-dir", "", "decision destination supplied to the reviewer")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		rendered, err := render(*caseDir, *template, *runDir)
		if err != nil {
			return err
		}
		_, err = io.WriteString(stdout, rendered)
		return err
	case "check":
		decision := flags.String("decision", "", "decision.md to check")
		prior := flags.Bool("prior", false, "the reviewer received prior-review history")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		body, err := os.ReadFile(*decision)
		if err != nil {
			return err
		}
		contract := reviewpub.CheckContract(string(body), *prior)
		gaps := contract.Gaps
		if gaps == nil {
			gaps = []string{}
		}
		return json.NewEncoder(stdout).Encode(map[string]any{
			"verdict": string(contract.Verdict), "escalation_level": contract.EscalationLevel, "gaps": gaps,
		})
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// caseMaintainer is the author of every history entry in an evaluation case. It
// has write access, so the whole case history reaches the reviewer.
type caseMaintainer struct{}

const caseMaintainerLogin = "maintainer"

func (caseMaintainer) CollaboratorPermission(context.Context, string) (string, error) {
	return "write", nil
}

// render builds the reviewer prompt through the daemon's own history,
// prompt-data and template code, then prepends the review snapshot header.
func render(caseDir, template, runDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(caseDir, "case.json"))
	if err != nil {
		return "", err
	}
	var c productionCase
	if err := json.Unmarshal(data, &c); err != nil {
		return "", fmt.Errorf("parse case.json: %w", err)
	}
	read := func(rel string) (string, error) {
		body, err := os.ReadFile(filepath.Join(caseDir, rel))
		return string(body), err
	}
	pr := &github.PR{Number: c.PullRequest.Number, Title: c.PullRequest.Title}
	if pr.Body, err = read(c.PullRequest.BodyFile); err != nil {
		return "", err
	}
	issue := &github.Issue{Number: c.WorkItem.Number}
	if issue.Body, err = read(c.WorkItem.BodyFile); err != nil {
		return "", err
	}
	var comments []github.PRComment
	for _, entry := range c.History {
		body, err := read(entry.File)
		if err != nil {
			return "", err
		}
		comments = append(comments, github.PRComment{Body: body, AuthorLogin: caseMaintainerLogin, CreatedAt: entry.CreatedAt})
	}
	exists, history, err := review.PriorReviewContext(context.Background(), comments, nil, nil, caseMaintainer{})
	if err != nil {
		return "", err
	}
	rendered, err := (&prompt.Engine{}).RenderReview(prompt.RenderConfig{ReviewPromptFile: template},
		review.ReviewPromptData(pr, issue, c.Focus, runDir, exists, history))
	if err != nil {
		return "", err
	}
	return review.ReviewSnapshotHeader(c.Head, c.BaseBranch) + rendered, nil
}
