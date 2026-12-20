package review

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"github.com/rafaelromao/sandman/internal/atomicfs"
	"github.com/rafaelromao/sandman/internal/prompt"
	"github.com/rafaelromao/sandman/internal/reviewpub"
)

// reviewContractName is the per-run diagnostic that records how a reviewer
// decision matched the review report contract (#3124). It is evidence for
// diagnosing review quality, never lifecycle or approval state.
const reviewContractName = "review-contract.json"

// reviewPromptIdentity identifies the review prompt template a reviewer was
// launched with: its path, content digest and whether it is the current
// default, an unedited earlier default or a customization.
type reviewPromptIdentity struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Origin string `json:"origin"`
}

// reviewContractRecord is the content of review-contract.json.
type reviewContractRecord struct {
	Version         int                   `json:"version"`
	PR              int                   `json:"pr"`
	Request         string                `json:"request"`
	Head            string                `json:"head"`
	Agent           string                `json:"agent,omitempty"`
	Model           string                `json:"model,omitempty"`
	PromptTemplate  *reviewPromptIdentity `json:"prompt_template,omitempty"`
	PriorReview     bool                  `json:"prior_review"`
	Verdict         string                `json:"verdict"`
	EscalationLevel int                   `json:"escalation_level"`
	Gaps            []string              `json:"gaps"`
}

// readReviewPromptIdentity identifies the template at path. A missing or
// blank file renders the built-in default.
func readReviewPromptIdentity(path string) *reviewPromptIdentity {
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		data = []byte(prompt.DefaultPRReviewPrompt())
	}
	sum := sha256.Sum256(data)
	return &reviewPromptIdentity{Path: path, SHA256: hex.EncodeToString(sum[:]), Origin: prompt.ReviewPromptOrigin(data)}
}

// recordReviewContract checks a reviewer decision against the review report
// contract, writes the result next to the run's decision copy and logs it.
// It is diagnostic only: publication, the verdict and the retry budget are
// unchanged whatever it finds, so a genuine finding is never discarded and an
// incomplete report is never approved on Sandman's own initiative.
func (d *Daemon) recordReviewContract(prNumber int, request, runDir string, body []byte) {
	snapshot, err := readReviewSnapshot(runDir)
	if err != nil {
		d.logf("PR #%d: review contract not checked for request %s: read review snapshot: %v", prNumber, request, err)
		return
	}
	contract := reviewpub.CheckContract(string(body), snapshot.PriorReview)
	record := reviewContractRecord{
		Version: 1, PR: prNumber, Request: request, Head: snapshot.Head,
		Agent: snapshot.Agent, Model: snapshot.Model, PromptTemplate: snapshot.PromptTemplate,
		PriorReview: snapshot.PriorReview, Verdict: string(contract.Verdict),
		EscalationLevel: contract.EscalationLevel, Gaps: contract.Gaps,
	}
	if record.Gaps == nil {
		record.Gaps = []string{}
	}
	path := filepath.Join(runDir, reviewContractName)
	if err := atomicfs.WriteAtomicJSON(path, record, 0o644); err != nil {
		d.logf("PR #%d: record review contract for request %s: %v", prNumber, request, err)
	}
	if len(contract.Gaps) > 0 {
		d.logf("PR #%d: review decision for request %s misses the review contract: %s (see %s)",
			prNumber, request, strings.Join(contract.Gaps, "; "), path)
		return
	}
	d.logf("PR #%d: review decision for request %s meets the review contract (verdict %s, escalation level %d)",
		prNumber, request, contract.Verdict, contract.EscalationLevel)
}
