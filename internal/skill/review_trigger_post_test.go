package skill

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	reviewRepository   = "owner/repo"
	reviewPullRequest  = "42"
	reviewHeadSHA      = "abc123"
	reviewPrefix       = "/sandman review"
	initialTriggerURL  = "https://github.com/owner/repo/pull/42#issuecomment-1001"
	followUpTriggerURL = "https://github.com/owner/repo/pull/42#issuecomment-1002"
)

func TestSyncReviewPost_PersistsConfirmedPrimaryTrigger(t *testing.T) {
	checkPrimaryTrigger(t, "")
}

func TestSyncReviewPost_CarriesScopeQuestionAfterRepair(t *testing.T) {
	checkPrimaryTrigger(t, `Does "retain filters" include the user's date range?`)
}

func checkPrimaryTrigger(t *testing.T, question string) {
	t.Helper()
	root, skillText := installRenderedPRReviewSkill(t)
	workDir := t.TempDir()
	stateDir := filepath.Join(workDir, "cycle-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	requestFile := filepath.Join(stateDir, "42.review_request.json")
	headFile := filepath.Join(stateDir, "42.head_sha")
	bin := t.TempDir()
	postMarker := filepath.Join(t.TempDir(), "post-count")
	writePrimaryReviewGH(t, bin)

	script := reviewHarnessScript(
		root,
		reviewGuardBlock(t, skillText, requestFile, headFile),
		"clarification="+shellQuote(question)+"\n"+reviewPrimaryPostBlock(t, skillText, requestFile, headFile),
	)
	runReviewHarness(t, script, workDir, bin, root, postMarker)
	context, err := os.ReadFile(postMarker + ".context")
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.TrimSuffix(string(context), "\n") != question {
		t.Errorf("new head request context = %q, want %q", context, question)
	}

	var request map[string]any
	readJSONFile(t, requestFile, &request)
	if request["protocol"] != "review-wait/v1" || request["repository"] != reviewRepository || request["pull_request"] != float64(42) {
		t.Fatalf("request identity = %#v", request)
	}
	if request["head_sha"] != reviewHeadSHA || request["trigger_id"] != initialTriggerURL || request["trigger_prefix"] != reviewPrefix {
		t.Fatalf("confirmed trigger identity = %#v", request)
	}
	if request["trigger_created_at"] != "2026-08-11T18:00:01Z" {
		t.Fatalf("trigger_created_at = %v, want server timestamp", request["trigger_created_at"])
	}

	head, err := os.ReadFile(headFile)
	if err != nil {
		t.Fatalf("read head sidecar: %v", err)
	}
	if string(head) != reviewHeadSHA+"\n" {
		t.Fatalf("head sidecar = %q, want %q", head, reviewHeadSHA+"\\n")
	}
	assertReviewStateFiles(t, stateDir, requestFile, headFile)
	assertPostCount(t, postMarker, 1)
}

// A repository may use any reviewer's trigger. The cycle passes the resolved
// command as one quoted value, so shell metacharacters reach the request
// helper and the confirmed envelope verbatim.
func TestSyncReviewPost_DeliversAnyReviewCommandVerbatim(t *testing.T) {
	const reviewCommand = `@bot "$HOME" it's review`
	root, skillText := installRenderedPRReviewSkill(t)
	workDir := t.TempDir()
	stateDir := filepath.Join(workDir, "cycle-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	requestFile := filepath.Join(stateDir, "42.review_request.json")
	headFile := filepath.Join(stateDir, "42.head_sha")
	bin := t.TempDir()
	postMarker := filepath.Join(t.TempDir(), "post-count")
	posted, err := json.Marshal(map[string]any{
		"headRefOid": reviewHeadSHA,
		"comments": []map[string]string{{
			"id":        "1001",
			"url":       initialTriggerURL,
			"body":      reviewCommand,
			"createdAt": "2026-08-11T18:00:01Z",
		}},
	})
	if err != nil {
		t.Fatalf("encode posted pull request view: %v", err)
	}
	writeReviewGH(t, bin, `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  if [ -f "$POST_MARKER" ]; then
    printf '%s\n' `+shellQuote(string(posted))+`
  else
    printf '%s\n' '{"headRefOid":"abc123"}'
  fi
  exit 0
fi
if [ "$1" = "api" ]; then
  case "$2" in
    */issues/*/comments|*/reviews|*/comments) printf '%s\n' '[]' ;;
    *) exit 2 ;;
  esac
  exit 0
fi
exit 2
`)

	script := reviewHarnessScriptFor(
		root,
		reviewCommand,
		reviewGuardBlock(t, skillText, requestFile, headFile),
		reviewPrimaryPostBlock(t, skillText, requestFile, headFile),
	)
	runReviewHarness(t, script, workDir, bin, root, postMarker)

	prefixes, err := os.ReadFile(postMarker + ".prefix")
	if err != nil {
		t.Fatalf("read prefix passed to the request helper: %v", err)
	}
	if string(prefixes) != reviewCommand+"\n" {
		t.Fatalf("request helper received prefix %q, want %q", prefixes, reviewCommand)
	}
	var request map[string]any
	readJSONFile(t, requestFile, &request)
	if request["trigger_prefix"] != reviewCommand {
		t.Fatalf("confirmed envelope trigger_prefix = %#v, want %q", request["trigger_prefix"], reviewCommand)
	}
	assertPostCount(t, postMarker, 1)
}

// An agent shell that does not keep variables between commands must not post
// an empty trigger: every block that uses the resolved values stops first.
func TestSyncReviewPost_StopsBeforePostingWithoutResolvedContext(t *testing.T) {
	_, skillText := installRenderedPRReviewSkill(t)
	workDir := t.TempDir()
	stateDir := filepath.Join(workDir, "cycle-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	requestFile := filepath.Join(stateDir, "42.review_request.json")
	headFile := filepath.Join(stateDir, "42.head_sha")
	bin := t.TempDir()
	postMarker := filepath.Join(t.TempDir(), "post-count")
	writePrimaryReviewGH(t, bin)

	for name, block := range map[string]string{
		"guard":    reviewGuardBlock(t, skillText, requestFile, headFile),
		"primary":  renderReviewBashBlock(t, skillText, "request_result=$(sh \"$skill_root/review-request/review-request-v1.sh\"", requestFile, headFile),
		"envelope": renderReviewBashBlock(t, skillText, "request_started_unix=$(date +%s) || record REVIEW_TIMEOUT_STATE_ERROR", requestFile, headFile),
		"wait":     renderReviewBashBlock(t, skillText, "wait_result=$(sh \"$skill_root/pr-review/review-wait-v1.sh\"", requestFile, headFile),
		"followup": reviewFollowUpPostBlock(t, skillText, requestFile, headFile),
	} {
		script := strings.Join([]string{
			"set -u",
			"cycle_request_file=\"$CYCLE_REQUEST_FILE\"",
			"cycle_head_file=\"$CYCLE_HEAD_FILE\"",
			"repo=" + shellQuote(reviewRepository),
			"pr_number=" + shellQuote(reviewPullRequest),
			"head_sha=" + reviewHeadSHA,
			"request_file=\"$CYCLE_REQUEST_FILE\"",
			"record() { printf '%s\\n' \"$*\" >&2; return 1; }",
			block,
		}, "\n")
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = workDir
		cmd.Env = append(environWithout("PATH", "SANDMAN_SKILL_ROOT"),
			"PATH="+bin+":"+os.Getenv("PATH"),
			"CYCLE_REQUEST_FILE="+requestFile,
			"CYCLE_HEAD_FILE="+headFile,
			"POST_MARKER="+postMarker,
		)
		output, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("%s block ran without a resolved review context:\n%s", name, output)
		}
		if !strings.Contains(string(output), "resolve the review context first") {
			t.Errorf("%s block did not stop at its guard:\n%s", name, output)
		}
	}
	if _, err := os.Stat(postMarker); !os.IsNotExist(err) {
		t.Fatalf("a block posted without a resolved review context, stat error = %v", err)
	}
}

// skillReviewContextBlock returns the skill's own "Resolve the review context"
// block with the agent-filled values supplied, so a test runs the skill's real
// definitions (including record) rather than harness stand-ins.
func skillReviewContextBlock(t *testing.T, skillText, root string) string {
	t.Helper()
	block := renderReviewBashBlock(t, skillText, "review_command='<resolved review command>'", "", "")
	return "SANDMAN_SKILL_ROOT=" + shellQuote(root) + "\n" + strings.NewReplacer(
		"<pull request number>", reviewPullRequest,
		"<resolved review command>", reviewPrefix,
		"<resolved review timeout in seconds>", "1800",
		"<resolved base branch>", "main",
		"<resolved current branch>", "feature",
	).Replace(block)
}

// A guard refusal must stop the cycle: the skill's record helper ends the
// block, so the request is never posted after a refused delivery.
func TestSyncReviewPost_GuardRefusalStopsBeforePosting(t *testing.T) {
	root, skillText := installRenderedPRReviewSkill(t)
	workDir := t.TempDir()
	stateDir := filepath.Join(workDir, "cycle-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	requestFile := filepath.Join(stateDir, "42.review_request.json")
	headFile := filepath.Join(stateDir, "42.head_sha")
	bin := t.TempDir()
	postMarker := filepath.Join(t.TempDir(), "post-count")
	writeBlockedReviewGH(t, bin)

	script := strings.Join([]string{
		"cycle_request_file=\"$CYCLE_REQUEST_FILE\"",
		"cycle_head_file=\"$CYCLE_HEAD_FILE\"",
		"repo=" + shellQuote(reviewRepository),
		"pr_number=" + shellQuote(reviewPullRequest),
		"head_sha=" + reviewHeadSHA,
		skillReviewContextBlock(t, skillText, root),
		reviewGuardBlock(t, skillText, requestFile, headFile),
		reviewPrimaryPostBlock(t, skillText, requestFile, headFile),
	}, "\n")
	requester := filepath.Join(root, "review-request", "review-request-v1.sh")
	if err := os.WriteFile(requester, []byte("#!/bin/sh\nprintf x >> \"$POST_MARKER\"\n"), 0o700); err != nil {
		t.Fatalf("write review request shim: %v", err)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = workDir
	cmd.Env = append(environWithout("PATH", "HOME", "SANDMAN_SKILL_ROOT"),
		"HOME="+t.TempDir(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"CYCLE_REQUEST_FILE="+requestFile,
		"CYCLE_HEAD_FILE="+headFile,
		"POST_MARKER="+postMarker,
	)
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("cycle continued after the guard refused delivery:\n%s", output)
	}
	if !strings.Contains(string(output), "REVIEW_TRIGGER_GUARD_BLOCKED") {
		t.Fatalf("guard refusal was not recorded:\n%s", output)
	}
	if _, err := os.Stat(postMarker); !os.IsNotExist(err) {
		t.Fatalf("review was posted after the guard refused delivery, stat error = %v", err)
	}
}

// installProjectOnlySkill installs the skill tree the way a project-scoped
// installation lays it out, under the repository's .agents/skills, and returns
// the repository and an empty HOME that has no Sandman skills.
func installProjectOnlySkill(t *testing.T) (repo, root, emptyHome string) {
	t.Helper()
	repo = t.TempDir()
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := Sync(SyncOptions{HomeDir: repo}); err != nil {
		t.Fatalf("install project-scoped skill: %v", err)
	}
	return repo, filepath.Join(repo, ".agents", "skills", embeddedSkillRoot), t.TempDir()
}

func environWithout(keys ...string) []string {
	var env []string
	for _, item := range os.Environ() {
		drop := false
		for _, key := range keys {
			if strings.HasPrefix(item, key+"=") {
				drop = true
			}
		}
		if !drop {
			env = append(env, item)
		}
	}
	return env
}

// A project-only installation has no copy under HOME, so a helper must find
// its sibling helpers from its own location.
func TestReviewRequestFindsSiblingGuardInProjectOnlyInstall(t *testing.T) {
	_, root, emptyHome := installProjectOnlySkill(t)
	guard := filepath.Join(root, "pr-review", "review-trigger-guard-v1.sh")
	if err := os.WriteFile(guard, []byte("#!/bin/sh\nprintf '%s\\n' '{\"protocol\":\"review-trigger/v1\",\"decision\":\"allow\",\"reason\":\"no-prior-request\"}'\n"), 0o700); err != nil {
		t.Fatalf("write guard shim: %v", err)
	}
	bin := t.TempDir()
	writeReviewGH(t, bin, `#!/bin/sh
case "$*" in
  *"--json state,headRefOid"*) printf '%s\n' '{"state":"OPEN","headRefOid":"abc123"}' ;;
  *"pr comment"*) printf '%s\n' 'https://github.com/owner/repo/pull/42#issuecomment-1001' ;;
  *) printf '%s\n' '{"headRefOid":"abc123","comments":[{"url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z"}]}' ;;
esac
`)
	cmd := exec.Command("sh", filepath.Join(root, "review-request", "review-request-v1.sh"),
		"--repository", reviewRepository, "--pull-request", reviewPullRequest,
		"--head-sha", reviewHeadSHA, "--trigger-prefix", reviewPrefix)
	cmd.Env = append(environWithout("PATH", "HOME", "SANDMAN_SKILL_ROOT"), "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+emptyHome)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("project-only review request refused: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), `"state":"confirmed"`) {
		t.Fatalf("unexpected review request envelope: %s", output)
	}
}

// The review cycle locates its helpers in the repository's project-scoped
// installation before falling back to the user's shared copy.
func TestReviewCycleResolvesProjectOnlyHelperRoot(t *testing.T) {
	repo, root, emptyHome := installProjectOnlySkill(t)
	data, err := os.ReadFile(filepath.Join(root, "review-cycle", "SKILL.md"))
	if err != nil {
		t.Fatalf("read review-cycle skill: %v", err)
	}
	block := renderReviewBashBlock(t, string(data), "review_command='<resolved review command>'", "", "")
	block = strings.ReplaceAll(block, "<resolved review command>", reviewPrefix)
	block = strings.ReplaceAll(block, "<resolved review timeout in seconds>", "1800")
	cmd := exec.Command("sh", "-c", "set -eu\n"+block+"\nprintf '%s\\n' \"$skill_root\"")
	cmd.Dir = repo
	cmd.Env = append(environWithout("HOME", "SANDMAN_SKILL_ROOT"), "HOME="+emptyHome)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("resolve review context: %v\n%s", err, output)
	}
	want, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve installed root: %v", err)
	}
	got, err := filepath.EvalSymlinks(strings.TrimSpace(string(output)))
	if err != nil {
		t.Fatalf("resolved helper root %q: %v", output, err)
	}
	if got != want {
		t.Fatalf("helper root = %q, want the project installation %q", got, want)
	}
}

func TestReviewRequestFirstDeliveryAllowsMissingFutureEnvelope(t *testing.T) {
	home := t.TempDir()
	if err := Sync(SyncOptions{HomeDir: home}); err != nil {
		t.Fatalf("sync skill: %v", err)
	}
	root := filepath.Join(home, ".agents", "skills", embeddedSkillRoot)
	guard := filepath.Join(root, "pr-review", "review-trigger-guard-v1.sh")
	if err := os.WriteFile(guard, []byte("#!/bin/sh\nprintf '%s\\n' '{\"protocol\":\"review-trigger/v1\",\"decision\":\"allow\",\"reason\":\"no-prior-request\"}'\n"), 0o700); err != nil {
		t.Fatalf("write guard shim: %v", err)
	}
	bin := t.TempDir()
	gh := filepath.Join(bin, "gh")
	ghScript := `#!/bin/sh
case "$*" in
  *"--json state,headRefOid"*) printf '%s\n' '{"state":"OPEN","headRefOid":"abc123"}' ;;
  *"pr comment"*) printf '%s\n' 'https://github.com/owner/repo/pull/42#issuecomment-1001' ;;
  *) printf '%s\n' '{"headRefOid":"abc123","comments":[{"url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z"}]}' ;;
esac
`
	if err := os.WriteFile(gh, []byte(ghScript), 0o700); err != nil {
		t.Fatalf("write gh shim: %v", err)
	}
	requestFile := filepath.Join(t.TempDir(), "future-request.json")
	cmd := exec.Command("sh", filepath.Join(root, "review-request", "review-request-v1.sh"),
		"--repository", reviewRepository, "--pull-request", reviewPullRequest,
		"--head-sha", reviewHeadSHA, "--trigger-prefix", reviewPrefix,
		"--request-file", requestFile)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "SANDMAN_SKILL_ROOT="+root)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("first review request refused: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), `"protocol":"review-request/v1"`) || !strings.Contains(string(output), `"state":"confirmed"`) {
		t.Fatalf("unexpected first request envelope: %s", output)
	}
	if _, err := os.Stat(requestFile); !os.IsNotExist(err) {
		t.Fatalf("stateless request delivery created future envelope: %v", err)
	}
}

func TestSyncReviewPost_BlocksUnansweredTriggerBeforePost(t *testing.T) {
	root, skillText := installRenderedPRReviewSkill(t)
	workDir := t.TempDir()
	stateDir := filepath.Join(workDir, "cycle-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	requestFile := filepath.Join(stateDir, "42.review_request.json")
	headFile := filepath.Join(stateDir, "42.head_sha")
	bin := t.TempDir()
	postMarker := filepath.Join(t.TempDir(), "post-count")
	writeBlockedReviewGH(t, bin)

	script := reviewBlockedHarnessScript(
		root,
		reviewGuardBlock(t, skillText, requestFile, headFile),
	)
	runReviewHarness(t, script, workDir, bin, root, postMarker)

	if _, err := os.Stat(postMarker); !os.IsNotExist(err) {
		t.Fatalf("blocked rendered path posted a comment, stat error = %v", err)
	}
	record, err := os.ReadFile(postMarker + ".guard")
	if err != nil {
		t.Fatalf("blocked rendered path did not record the refusal: %v", err)
	}
	if !strings.Contains(string(record), "REVIEW_TRIGGER_GUARD_BLOCKED") {
		t.Fatalf("guard refusal record = %q", record)
	}
	if _, err := os.Stat(requestFile); !os.IsNotExist(err) {
		t.Fatalf("blocked rendered path created request envelope, stat error = %v", err)
	}
	if _, err := os.Stat(headFile); !os.IsNotExist(err) {
		t.Fatalf("blocked rendered path created head sidecar, stat error = %v", err)
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("read blocked state directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("blocked rendered path created state files: %v", entryNames(entries))
	}
}

func TestSyncReviewPost_UpdatesExistingEnvelopeForFollowUp(t *testing.T) {
	root, skillText := installRenderedPRReviewSkill(t)
	workDir := t.TempDir()
	stateDir := filepath.Join(workDir, "cycle-state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("create state directory: %v", err)
	}
	requestFile := filepath.Join(stateDir, "42.review_request.json")
	headFile := filepath.Join(stateDir, "42.head_sha")
	before := map[string]any{
		"protocol":                  "review-wait/v1",
		"repository":                reviewRepository,
		"pull_request":              42,
		"head_sha":                  reviewHeadSHA,
		"trigger_id":                initialTriggerURL,
		"trigger_prefix":            reviewPrefix,
		"trigger_created_at":        "2026-08-11T18:00:01Z",
		"confirmed_at":              "2026-08-11T18:00:02Z",
		"started_unix_seconds":      4102443000,
		"started_at":                "2100-01-01T00:10:00Z",
		"deadline_at":               "unix:4102444800",
		"deadline_unix_seconds":     4102444800,
		"effective_timeout_seconds": 1800,
		"poll_plan":                 []any{float64(120), float64(60), float64(60), float64(30)},
	}
	writeJSONFile(t, requestFile, before)
	var beforeOnDisk map[string]any
	readJSONFile(t, requestFile, &beforeOnDisk)
	if err := os.WriteFile(headFile, []byte(reviewHeadSHA+"\n"), 0o600); err != nil {
		t.Fatalf("write head sidecar: %v", err)
	}

	bin := t.TempDir()
	postMarker := filepath.Join(t.TempDir(), "post-count")
	writeFollowUpReviewGH(t, bin)

	const question = `Does "retain filters" include the user's date range?`
	script := reviewHarnessScript(
		root,
		reviewGuardBlock(t, skillText, requestFile, headFile),
		"clarification="+shellQuote(question)+"\n"+reviewFollowUpPostBlock(t, skillText, requestFile, headFile),
	)
	runReviewHarness(t, script, workDir, bin, root, postMarker)
	for flag, want := range map[string]string{"prefix": reviewPrefix, "context": question} {
		got, err := os.ReadFile(postMarker + "." + flag)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want+"\n" {
			t.Errorf("clarification %s = %q, want %q", flag, got, want)
		}
	}

	var after map[string]any
	readJSONFile(t, requestFile, &after)
	for key, value := range beforeOnDisk {
		switch key {
		case "trigger_id", "trigger_created_at", "confirmed_at", "started_unix_seconds", "started_at", "deadline_at", "deadline_unix_seconds":
			continue
		}
		if !reflect.DeepEqual(after[key], value) {
			t.Errorf("request field %q changed from %#v to %#v", key, value, after[key])
		}
	}
	if after["trigger_id"] != followUpTriggerURL || after["trigger_created_at"] != "2026-08-11T18:02:01Z" {
		t.Fatalf("follow-up trigger identity = %#v", after)
	}
	if after["confirmed_at"] != "2026-08-11T18:02:02Z" || after["effective_timeout_seconds"] != float64(1800) {
		t.Fatalf("follow-up deadline context = %#v", after)
	}
	if after["deadline_unix_seconds"] == beforeOnDisk["deadline_unix_seconds"] || after["started_unix_seconds"] == beforeOnDisk["started_unix_seconds"] {
		t.Fatalf("follow-up retained the previous deadline: before=%#v after=%#v", beforeOnDisk, after)
	}

	head, err := os.ReadFile(headFile)
	if err != nil {
		t.Fatalf("read head sidecar: %v", err)
	}
	if string(head) != reviewHeadSHA+"\n" {
		t.Fatalf("head sidecar = %q, want %q", head, reviewHeadSHA+"\\n")
	}
	assertReviewStateFiles(t, stateDir, requestFile, headFile)
	assertPostCount(t, postMarker, 1)
}

func installRenderedPRReviewSkill(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	if err := Sync(SyncOptions{HomeDir: home}); err != nil {
		t.Fatalf("sync skill: %v", err)
	}
	root := filepath.Join(home, ".agents", "skills", embeddedSkillRoot)
	data, err := os.ReadFile(filepath.Join(root, "review-cycle", "SKILL.md"))
	if err != nil {
		t.Fatalf("read synced review-cycle skill: %v", err)
	}
	return root, string(data)
}

func reviewGuardBlock(t *testing.T, skillText, requestFile, headFile string) string {
	t.Helper()
	return renderReviewBashBlock(t, skillText, "request_file=\"$cycle_request_file\"\n\ncheck_review_trigger_delivery()", requestFile, headFile)
}

func reviewPrimaryPostBlock(t *testing.T, skillText, requestFile, headFile string) string {
	t.Helper()
	return strings.Join([]string{
		renderReviewBashBlock(t, skillText, "request_result=$(sh \"$skill_root/review-request/review-request-v1.sh\"", requestFile, headFile),
		renderReviewBashBlock(t, skillText, "request_started_unix=$(date +%s) || record REVIEW_TIMEOUT_STATE_ERROR", requestFile, headFile),
	}, "\n")
}

func reviewFollowUpPostBlock(t *testing.T, skillText, requestFile, headFile string) string {
	t.Helper()
	return renderReviewBashBlock(t, skillText, "[ -f \"$request_file\" ] || record", requestFile, headFile)
}

// renderReviewBashBlock returns the whole bash block that contains needle.
func renderReviewBashBlock(t *testing.T, skillText, needle, requestFile, headFile string) string {
	t.Helper()
	at := strings.Index(skillText, needle)
	if at < 0 {
		t.Fatalf("skill bash block containing %q not found", needle)
	}
	fence := strings.LastIndex(skillText[:at], "```bash\n")
	if fence < 0 || strings.Contains(skillText[fence:at], "\n```\n") {
		t.Fatalf("%q is not inside a bash block", needle)
	}
	blockStart := fence + len("```bash\n")
	endRel := strings.Index(skillText[at:], "\n```")
	if endRel < 0 {
		t.Fatalf("skill bash block containing %q has no closing fence", needle)
	}
	block := skillText[blockStart : at+endRel]
	block = strings.ReplaceAll(block, ".sandman/state/<N>.review_request.json", requestFile)
	block = strings.ReplaceAll(block, ".sandman/state/<N>.head_sha", headFile)
	block = strings.ReplaceAll(block, "<owner/repo>", reviewRepository)
	block = strings.ReplaceAll(block, "<N>", reviewPullRequest)
	return block
}

// reviewContextScript stands in for the agent-resolved values from the
// skill's "Resolve the review context" step.
func reviewContextScript(root, reviewCommand string) []string {
	return []string{
		"repo=" + shellQuote(reviewRepository),
		"pr_number=" + shellQuote(reviewPullRequest),
		"review_command=" + shellQuote(reviewCommand),
		"review_timeout=1800",
		"skill_root=" + shellQuote(root),
	}
}

func reviewHarnessScript(root, firstBlock, secondBlock string) string {
	return reviewHarnessScriptFor(root, reviewPrefix, firstBlock, secondBlock)
}

func reviewHarnessScriptFor(root, reviewCommand, firstBlock, secondBlock string) string {
	lines := []string{
		"set -eu",
		"export SANDMAN_SKILL_ROOT=" + shellQuote(root),
		"cycle_request_file=\"$CYCLE_REQUEST_FILE\"",
		"cycle_head_file=\"$CYCLE_HEAD_FILE\"",
		"repo=" + shellQuote(reviewRepository),
		"pr_number=" + shellQuote(reviewPullRequest),
		"head_sha=" + reviewHeadSHA,
		"record() { printf '%s\\n' \"$*\" >&2; return 1; }",
	}
	lines = append(lines, reviewContextScript(root, reviewCommand)...)
	return strings.Join(append(lines, firstBlock, secondBlock, "printf '%s\\n' success"), "\n")
}

func reviewBlockedHarnessScript(root, guardBlock string) string {
	return strings.Join([]string{
		"set -eu",
		"export SANDMAN_SKILL_ROOT=" + shellQuote(root),
		"repo=" + shellQuote(reviewRepository),
		"pr_number=" + shellQuote(reviewPullRequest),
		"review_command=" + shellQuote(reviewPrefix),
		"review_timeout=1800",
		"skill_root=" + shellQuote(root),
		"cycle_request_file=\"$CYCLE_REQUEST_FILE\"",
		"cycle_head_file=\"$CYCLE_HEAD_FILE\"",
		"repo=" + shellQuote(reviewRepository),
		"pr_number=" + shellQuote(reviewPullRequest),
		"head_sha=" + reviewHeadSHA,
		"record() { printf '%s\\n' \"$*\" > \"$GUARD_RECORD_MARKER\"; exit 0; }",
		guardBlock,
		"printf '%s\\n' unexpected-post",
	}, "\n")
}

func runReviewHarness(t *testing.T, script, workDir, bin, root, postMarker string) {
	t.Helper()
	requester := filepath.Join(root, "review-request", "review-request-v1.sh")
	requesterScript := `#!/bin/sh
printf x >> "$POST_MARKER"
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--trigger-prefix" ]; then
    printf '%s\n' "$2" >> "$POST_MARKER.prefix"
  elif [ "$1" = "--context" ]; then
    printf '%s\n' "$2" >> "$POST_MARKER.context"
  fi
  shift
done
if [ -f "$CYCLE_REQUEST_FILE" ]; then
  printf '%s\n' '{"comment_url":"https://github.com/owner/repo/pull/42#issuecomment-1002","created_at":"2026-08-11T18:02:01Z","confirmed_at":"2026-08-11T18:02:02Z"}'
else
  printf '%s\n' '{"comment_url":"https://github.com/owner/repo/pull/42#issuecomment-1001","created_at":"2026-08-11T18:00:01Z","confirmed_at":"2026-08-11T18:00:02Z"}'
fi
`
	if err := os.WriteFile(requester, []byte(requesterScript), 0o700); err != nil {
		t.Fatalf("write review request shim: %v", err)
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"SANDMAN_SKILL_ROOT="+root,
		"CYCLE_REQUEST_FILE="+filepath.Join(workDir, "cycle-state", "42.review_request.json"),
		"CYCLE_HEAD_FILE="+filepath.Join(workDir, "cycle-state", "42.head_sha"),
		"POST_MARKER="+postMarker,
		"GUARD_RECORD_MARKER="+postMarker+".guard",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run rendered review path: %v\n%s\nscript:\n%s", err, output, script)
	}
}

func writePrimaryReviewGH(t *testing.T, bin string) {
	t.Helper()
	writeReviewGH(t, bin, `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  if [ -f "$POST_MARKER" ]; then
    printf '%s\n' '{"headRefOid":"abc123","comments":[{"id":"1001","url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z"}]}'
  else
    printf '%s\n' '{"headRefOid":"abc123"}'
  fi
  exit 0
fi
if [ "$1" = "api" ]; then
  case "$2" in
    */issues/*/comments|*/reviews|*/comments) printf '%s\n' '[]' ;;
    *) exit 2 ;;
  esac
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "comment" ]; then
  printf x >> "$POST_MARKER"
  printf '%s\n' 'https://github.com/owner/repo/pull/42#issuecomment-1001'
  exit 0
fi
exit 2
`)
}

func writeBlockedReviewGH(t *testing.T, bin string) {
	t.Helper()
	writeReviewGH(t, bin, `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  printf '%s\n' '{"headRefOid":"abc123"}'
  exit 0
fi
if [ "$1" = "api" ]; then
  case "$2" in
    */issues/*/comments) printf '%s\n' '[{"id":1001,"html_url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","created_at":"2026-08-11T18:00:01Z"}]' ;;
    */reviews|*/comments) printf '%s\n' '[]' ;;
    *) exit 2 ;;
  esac
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "comment" ]; then
  printf x >> "$POST_MARKER"
  printf '%s\n' 'https://github.com/owner/repo/pull/42#issuecomment-1002'
  exit 0
fi
exit 2
`)
}

func writeFollowUpReviewGH(t *testing.T, bin string) {
	t.Helper()
	writeReviewGH(t, bin, `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  if [ -f "$POST_MARKER" ]; then
    printf '%s\n' '{"headRefOid":"abc123","comments":[{"id":"1001","url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z"},{"id":"1003","url":"https://github.com/owner/repo/pull/42#issuecomment-1003","body":"review response","createdAt":"2026-08-11T18:01:01Z"},{"id":"1002","url":"https://github.com/owner/repo/pull/42#issuecomment-1002","body":"/sandman review - please clarify which finding is actionable","createdAt":"2026-08-11T18:02:01Z"}]}'
  else
    printf '%s\n' '{"headRefOid":"abc123","comments":[{"id":"1001","url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z"},{"id":"1003","url":"https://github.com/owner/repo/pull/42#issuecomment-1003","body":"review response","createdAt":"2026-08-11T18:01:01Z"}]}'
  fi
  exit 0
fi
if [ "$1" = "api" ]; then
  case "$2" in
    */issues/*/comments) printf '%s\n' '[{"id":1001,"html_url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","created_at":"2026-08-11T18:00:01Z"},{"id":1003,"html_url":"https://github.com/owner/repo/pull/42#issuecomment-1003","body":"review response","created_at":"2026-08-11T18:01:01Z"}]' ;;
    */reviews|*/comments) printf '%s\n' '[]' ;;
    *) exit 2 ;;
  esac
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "comment" ]; then
  printf x >> "$POST_MARKER"
  printf '%s\n' 'https://github.com/owner/repo/pull/42#issuecomment-1002'
  exit 0
fi
exit 2
`)
}

func writeReviewGH(t *testing.T, bin, script string) {
	t.Helper()
	path := filepath.Join(bin, "gh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatalf("write gh shim: %v", err)
	}
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func readJSONFile(t *testing.T, path string, target any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read JSON file %s: %v", path, err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("decode JSON file %s: %v", path, err)
	}
}

func writeJSONFile(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode JSON file %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write JSON file %s: %v", path, err)
	}
}

func assertReviewStateFiles(t *testing.T, stateDir, requestFile, headFile string) {
	t.Helper()
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatalf("read review state directory: %v", err)
	}
	want := map[string]bool{
		filepath.Base(requestFile): true,
		filepath.Base(headFile):    true,
	}
	if len(entries) != len(want) {
		t.Fatalf("review state files = %v, want only request envelope and head sidecar", entryNames(entries))
	}
	for _, entry := range entries {
		if !want[entry.Name()] {
			t.Fatalf("unexpected review state file %q", entry.Name())
		}
	}
	if _, err := os.Stat(requestFile + ".state"); !os.IsNotExist(err) {
		t.Fatalf("unexpected wait-state file, stat error = %v", err)
	}
}

func assertPostCount(t *testing.T, path string, want int) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read post marker: %v", err)
	}
	if len(data) != want {
		t.Fatalf("post count = %d, want %d", len(data), want)
	}
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
