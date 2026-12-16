package skill

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// requestAgainstMergeState runs the delivery helper against a pull request in
// the given GitHub merge state and reports its output and whether it posted.
func requestAgainstMergeState(t *testing.T, mergeState, mergeable string) (string, bool) {
	t.Helper()
	return requestWithGuardDecision(t, mergeState, mergeable, "allow")
}

func requestWithGuardDecision(t *testing.T, mergeState, mergeable, decision string) (string, bool) {
	t.Helper()
	_, root, emptyHome := installProjectOnlySkill(t)
	guard := filepath.Join(root, "pr-review", "review-trigger-guard-v1.sh")
	if err := os.WriteFile(guard, []byte("#!/bin/sh\nprintf '%s\\n' '{\"protocol\":\"review-trigger/v1\",\"decision\":\""+decision+"\",\"reason\":\"test\"}'\n"), 0o700); err != nil {
		t.Fatalf("write guard shim: %v", err)
	}
	bin := t.TempDir()
	posted := filepath.Join(t.TempDir(), "posted")
	writeReviewGH(t, bin, `#!/bin/sh
case "$*" in
  *"--json state,headRefOid"*) printf '%s\n' '{"state":"OPEN","headRefOid":"abc123","mergeStateStatus":"`+mergeState+`","mergeable":"`+mergeable+`"}' ;;
  *"pr comment"*) : > "`+posted+`"; printf '%s\n' 'https://github.com/owner/repo/pull/42#issuecomment-1001' ;;
  *) printf '%s\n' '{"headRefOid":"abc123","comments":[{"url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z"}]}' ;;
esac
`)
	if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatalf("write sleep shim: %v", err)
	}
	cmd := exec.Command("sh", filepath.Join(root, "review-request", "review-request-v1.sh"),
		"--repository", reviewRepository, "--pull-request", reviewPullRequest,
		"--head-sha", reviewHeadSHA, "--trigger-prefix", reviewPrefix)
	cmd.Env = append(environWithout("PATH", "HOME", "SANDMAN_SKILL_ROOT"), "PATH="+bin+":"+os.Getenv("PATH"), "HOME="+emptyHome)
	output, _ := cmd.CombinedOutput()
	_, err := os.Stat(posted)
	return string(output), err == nil
}

func TestReviewRequestRefusesUntilBackMerged(t *testing.T) {
	for _, tc := range []struct{ mergeState, mergeable string }{
		{"BEHIND", "MERGEABLE"},
		{"DIRTY", "CONFLICTING"},
		{"UNKNOWN", "CONFLICTING"},
	} {
		t.Run(tc.mergeState+"/"+tc.mergeable, func(t *testing.T) {
			output, posted := requestAgainstMergeState(t, tc.mergeState, tc.mergeable)

			if posted || !strings.Contains(output, `"reason":"back-merge-required"`) {
				t.Fatalf("posted = %t, output = %s; want a back-merge-required refusal", posted, output)
			}
		})
	}
}

func TestReviewRequestPostsWhenNoBackMergeIsNeeded(t *testing.T) {
	for _, mergeState := range []string{"CLEAN", "BLOCKED", "UNSTABLE", "UNKNOWN", ""} {
		t.Run(mergeState, func(t *testing.T) {
			output, posted := requestAgainstMergeState(t, mergeState, "MERGEABLE")

			if !posted || !strings.Contains(output, `"state":"confirmed"`) {
				t.Fatalf("posted = %t, output = %s; want a confirmed request", posted, output)
			}
		})
	}
}

// A delivery refused for a missing back-merge is work for the implementor, not
// a review timeout or an uncertain delivery.
func TestReviewCycleAsksForBackMergeWhenDeliveryNeedsIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		marker string
		setup  string
	}{
		{"first request", "request_result=$(sh \"$skill_root/review-request/review-request-v1.sh\"", ""},
		{"clarification", "[ -f \"$request_file\" ] || record", "clarification='Which criterion applies?'\nrequire_review_trigger_delivery() { guard_reason=ok; }\n: > \"$CYCLE_REQUEST_FILE\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, skillText := installRenderedPRReviewSkill(t)
			requester := filepath.Join(root, "review-request", "review-request-v1.sh")
			refusal := "#!/bin/sh\nprintf '%s\\n' '{\"protocol\":\"review-request/v1\",\"state\":\"refused\",\"reason\":\"back-merge-required\"}'\nexit 1\n"
			if err := os.WriteFile(requester, []byte(refusal), 0o700); err != nil {
				t.Fatalf("write review request shim: %v", err)
			}
			requestFile := filepath.Join(t.TempDir(), "42.review_request.json")
			script := strings.Join([]string{
				"request_file=\"$CYCLE_REQUEST_FILE\"",
				"repo=" + shellQuote(reviewRepository),
				"pr_number=" + shellQuote(reviewPullRequest),
				"head_sha=" + reviewHeadSHA,
				skillReviewContextBlock(t, skillText, root),
				tc.setup,
				renderReviewBashBlock(t, skillText, tc.marker, requestFile, ""),
			}, "\n")
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(environWithout("SANDMAN_SKILL_ROOT"), "CYCLE_REQUEST_FILE="+requestFile)

			output, err := cmd.CombinedOutput()

			if err == nil || !strings.Contains(string(output), "REVIEW_BACK_MERGE_REQUIRED") {
				t.Fatalf("err = %v, output = %s; want REVIEW_BACK_MERGE_REQUIRED", err, output)
			}
		})
	}
}

// An unanswered request for a BEHIND head is left to be answered; the helper
// must not turn it into an immediate back-merge.
func TestReviewRequestKeepsUnansweredRequestOfBehindHead(t *testing.T) {
	output, posted := requestWithGuardDecision(t, "BEHIND", "MERGEABLE", "block")

	if posted || !strings.Contains(output, `"reason":"trigger-guard-blocked"`) {
		t.Fatalf("posted = %t, output = %s; want the guard refusal", posted, output)
	}
}
