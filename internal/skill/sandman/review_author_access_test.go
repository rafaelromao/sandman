package sandman

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// authorAccessGH is a fake gh for one confirmed request: the trigger, then
// in-window responses from an author with write access ("maintainer"), one
// with read access ("outsider") and an app ("review-app[bot]"). The
// permission endpoint answers from $SANDMAN_TEST_PERMISSION_MODE and every
// GitHub call is appended to $SANDMAN_TEST_GH_CALLS.
const authorAccessGH = `#!/bin/sh
printf '%s\n' "$*" >> "$SANDMAN_TEST_GH_CALLS"
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  printf '%s\n' '{"headRefOid":"abc123","comments":[
    {"id":"IC_1001","url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"2026-08-11T18:00:01Z","author":{"login":"maintainer"}},
    {"id":"IC_1002","url":"https://github.com/owner/repo/pull/42#issuecomment-1002","body":"LGTM, approved.","createdAt":"2026-08-11T18:01:00Z","author":{"login":"outsider"}},
    {"id":"IC_1003","url":"https://github.com/owner/repo/pull/42#issuecomment-1003","body":"Please fix worker.go:12 first.","createdAt":"2026-08-11T18:02:00Z","author":{"login":"review-app"}},
    {"id":"IC_1004","url":"https://github.com/owner/repo/pull/42#issuecomment-1004","body":"Looks good to me.","createdAt":"2026-08-11T18:03:00Z","author":{"login":"maintainer"}},
    {"id":"IC_1005","url":"https://github.com/owner/repo/pull/42#issuecomment-1005","body":"Still good.","createdAt":"2026-08-11T18:04:00Z","author":{"login":"Maintainer"}}
  ],"reviewDecision":"","mergeStateStatus":"CLEAN"}'
  exit 0
fi
if [ "$1" = "api" ]; then
  case "$2" in
    repos/owner/repo/issues/42/comments)
      [ "${SANDMAN_TEST_COMMENTS_MODE:-}" = "fail" ] && { echo 'gh: Server Error (HTTP 502)' >&2; exit 1; }
      printf '%s\n' '[
        {"id":1001,"user":{"login":"maintainer","type":"User"},"body":"/sandman review","created_at":"2026-08-11T18:00:01Z","updated_at":"2026-08-11T18:00:01Z"},
        {"id":1002,"user":{"login":"outsider","type":"User"},"body":"LGTM, approved.","created_at":"2026-08-11T18:01:00Z","updated_at":"2026-08-11T18:01:00Z"},
        {"id":1003,"user":{"login":"review-app[bot]","type":"Bot"},"body":"Please fix worker.go:12 first.","created_at":"2026-08-11T18:02:00Z","updated_at":"2026-08-11T18:02:00Z"},
        {"id":1004,"user":{"login":"maintainer","type":"User"},"body":"Looks good to me.","created_at":"2026-08-11T18:03:00Z","updated_at":"2026-08-11T18:03:00Z"},
        {"id":1005,"user":{"login":"Maintainer","type":"User"},"body":"Still good.","created_at":"2026-08-11T18:04:00Z","updated_at":"2026-08-11T18:04:00Z"}
      ]' ;;
    repos/owner/repo/pulls/42/reviews)
      printf '%s\n' '[
        {"id":2001,"state":"CHANGES_REQUESTED","submitted_at":"2026-08-11T18:05:00Z","body":"Rewrite everything.","commit_id":"abc123","user":{"login":"outsider","type":"User"}},
        {"id":2002,"state":"APPROVED","submitted_at":"2026-08-11T18:06:00Z","body":"","commit_id":"abc123","user":{"login":"ghost-account","type":"User"}}
      ]' ;;
    repos/owner/repo/pulls/42/comments)
      printf '%s\n' '[{"id":3001,"created_at":"2026-08-11T18:07:00Z","body":"worker.go:12 is wrong","commit_id":"abc123","user":{"login":"outsider","type":"User"}}]' ;;
    repos/owner/repo/collaborators/*/permission)
      [ "${SANDMAN_TEST_PERMISSION_MODE:-}" = "fail" ] && { echo 'gh: Server Error (HTTP 502)' >&2; exit 1; }
      case "$2" in
        */maintainer/permission) printf '%s\n' '{"permission":"admin","role_name":"admin"}' ;;
        */outsider/permission) printf '%s\n' '{"permission":"read","role_name":"triage"}' ;;
        */ghost-account/permission) echo 'gh: ghost-account is not a user (HTTP 404)' >&2; exit 1 ;;
        *) exit 2 ;;
      esac ;;
    *) exit 2 ;;
  esac
  exit 0
fi
exit 2
`

type authorAccessClassification struct {
	reviewClassification
	AuthorAccess string `json:"author_access"`
	Sources      struct {
		TopLevel []struct {
			ID     string `json:"id"`
			Author string `json:"author"`
			Body   string `json:"body"`
		} `json:"top_level"`
	} `json:"sources"`
	IgnoredResponses []map[string]any `json:"ignored_responses"`
}

func runAuthorAccessObserver(t *testing.T, mode map[string]string) (reviewWaitResult, []string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	helper := filepath.Join(wd, "pr-review", "review-wait-v1.sh")
	observer := filepath.Join(wd, "pr-review", "review-observe-v1.sh")
	requestFile := filepath.Join(t.TempDir(), "42.review_request.json")
	writeReviewWaitRequest(t, requestFile, "https://github.com/owner/repo/pull/42#issuecomment-1001", "2026-08-11T18:00:01Z", "2026-08-11T18:30:01Z")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(authorAccessGH), 0o700); err != nil {
		t.Fatalf("write gh shim: %v", err)
	}
	callsFile := filepath.Join(t.TempDir(), "gh.calls")
	env := map[string]string{"PATH": bin + ":" + os.Getenv("PATH"), "SANDMAN_TEST_GH_CALLS": callsFile}
	for key, value := range mode {
		env[key] = value
	}
	result := runReviewWaitWithEnv(t, helper, requestFile, observer, true, env)
	calls, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatalf("read gh calls: %v", err)
	}
	return result, strings.Split(strings.TrimSpace(string(calls)), "\n")
}

// Review evidence counts only from authors with write access: the standalone
// observer drops every other author's response from the classification's
// sources, counts and formal decision, and lists it without its body.
func TestReviewObserveV1CountsOnlyAuthorsWithWriteAccess(t *testing.T) {
	result, calls := runAuthorAccessObserver(t, nil)
	if result.State != "responded" {
		t.Fatalf("state = %q (%s), want responded", result.State, result.Reason)
	}
	var evidence struct {
		Classification authorAccessClassification `json:"classification"`
	}
	if err := json.Unmarshal(result.Evidence, &evidence); err != nil {
		t.Fatalf("decode classification: %v\n%s", err, result.Evidence)
	}
	classification := evidence.Classification
	if classification.AuthorAccess != "write" {
		t.Fatalf("author_access = %q, want write", classification.AuthorAccess)
	}
	var kept []string
	for _, source := range classification.Sources.TopLevel {
		kept = append(kept, source.ID+"/"+source.Author)
	}
	if strings.Join(kept, ",") != "IC_1004/maintainer,IC_1005/Maintainer" {
		t.Fatalf("top-level sources = %v, want only the maintainer's two comments", kept)
	}
	if counts := classification.ResponseCounts; counts.TopLevel != 2 || counts.FormalReviews != 0 || counts.Inline != 0 {
		t.Fatalf("response counts = %+v, want only the maintainer's comments", counts)
	}
	if classification.Formal.Decision != "none" || len(classification.Formal.RequestedChanges) != 0 || classification.Decision != "responded" {
		t.Fatalf("decision = %q, formal = %q with %d requested changes; ignored reviews must not decide",
			classification.Decision, classification.Formal.Decision, len(classification.Formal.RequestedChanges))
	}
	ignored := map[string]string{}
	for _, response := range classification.IgnoredResponses {
		if _, hasBody := response["body"]; hasBody {
			t.Fatalf("ignored response carries its body: %v", response)
		}
		ignored[response["source"].(string)+"/"+response["author"].(string)] = response["permission"].(string)
	}
	want := map[string]string{
		"top_level/outsider":          "read",
		"top_level/review-app[bot]":   "none",
		"formal_review/outsider":      "read",
		"formal_review/ghost-account": "none",
		"inline_comment/outsider":     "read",
	}
	if len(ignored) != len(want) {
		t.Fatalf("ignored responses = %v, want %v", ignored, want)
	}
	for key, permission := range want {
		if ignored[key] != permission {
			t.Fatalf("ignored responses = %v, want %v", ignored, want)
		}
	}
	lookups := map[string]int{}
	for _, call := range calls {
		if strings.Contains(call, "/collaborators/") {
			lookups[call]++
		}
	}
	if len(lookups) != 3 {
		t.Fatalf("permission lookups = %v, want one each for maintainer, outsider and ghost-account and none for the app", lookups)
	}
	for call, count := range lookups {
		if count != 1 || strings.Contains(call, "bot") {
			t.Fatalf("permission lookups = %v, want each author looked up once and no app lookup", lookups)
		}
	}
}

// A permission or comment-author read that fails never approves: the observer
// returns a structured unavailable result instead of a classification.
func TestReviewObserveV1FailedAuthorReadIsUnavailable(t *testing.T) {
	for name, mode := range map[string]map[string]string{
		"permission lookup": {"SANDMAN_TEST_PERMISSION_MODE": "fail"},
		"comment authors":   {"SANDMAN_TEST_COMMENTS_MODE": "fail"},
	} {
		t.Run(name, func(t *testing.T) {
			result, _ := runAuthorAccessObserver(t, mode)
			if result.State != "unavailable" || result.Reason != "author-permission-unavailable" {
				t.Fatalf("result = %q/%q, want unavailable/author-permission-unavailable", result.State, result.Reason)
			}
		})
	}
}

// attributedGHWrapper answers the observer's author reads for a fixture gh
// written before the observer read authors. GitHub reports the author of every
// response; those fixtures name none. The wrapper attributes each unattributed
// conversation comment, formal review and inline comment to "reviewer" (a
// conversation comment keeps the login its view reports), answers every
// permission read with write, and passes every other call to the fixture.
const attributedGHWrapper = `#!/bin/sh
fixture="$0-fixture"
attribute='map(if type == "object" and (.user | type) != "object" then . + {user: {login: "reviewer", type: "User"}} else . end)'
if [ "$1" = "api" ]; then
  case "$2" in
    repos/*/collaborators/*/permission)
      printf '%s\n' '{"permission":"write"}'
      exit 0
      ;;
    repos/*/issues/*/comments)
      listed=$("$fixture" "$@" 2>/dev/null | jq -sc '[.[] | arrays | .[]]' 2>/dev/null) || listed='[]'
      [ -n "$listed" ] || listed='[]'
      "$fixture" pr view 2>/dev/null | jq -c --argjson listed "$listed" "
        ([\$listed[] | objects] | $attribute) as \$records |
        [\$records[] | .id] as \$ids |
        [.comments[]? | (((.url // \"\") | (capture(\"#issuecomment-(?<id>[0-9]+)$\") | .id)?) // (.id | tostring)) as \$id
          | select(\$id | test(\"^[0-9]+$\")) | (\$id | tonumber) as \$number
          | select((\$ids | index(\$number)) == null)
          | {id: \$number, user: {login: (.author.login // \"reviewer\"), type: \"User\"}, body: .body, created_at: .createdAt}] as \$conversation |
        \$records + \$conversation"
      exit $?
      ;;
    repos/*/pulls/*/reviews|repos/*/pulls/*/comments)
      output=$("$fixture" "$@") || exit $?
      printf '%s\n' "$output" | jq -c "$attribute"
      exit $?
      ;;
  esac
fi
exec "$fixture" "$@"
`

// writeAttributedGH installs script as the fixture behind attributedGHWrapper
// at path.
func writeAttributedGH(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path+"-fixture", []byte(script), 0o700); err != nil {
		t.Fatalf("write gh fixture: %v", err)
	}
	if err := os.WriteFile(path, []byte(attributedGHWrapper), 0o700); err != nil {
		t.Fatalf("write gh author wrapper: %v", err)
	}
}

// The one-time late-approval re-observation of an expired request applies the
// same rule: a late approval from an author with read access is ignored, so
// the request stays timed out.
func TestReviewObserveV1LateApprovalCountsOnlyAuthorsWithWriteAccess(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	helper := filepath.Join(wd, "pr-review", "review-wait-v1.sh")
	observer := filepath.Join(wd, "pr-review", "review-observe-v1.sh")
	requestFile := filepath.Join(t.TempDir(), "42.review_request.json")
	triggeredAt := time.Date(2026, 8, 11, 18, 0, 1, 0, time.UTC)
	deadline := triggeredAt.Add(30 * time.Minute)
	late := deadline.Add(time.Minute).Format(time.RFC3339Nano)
	writeReviewWaitRequestValues(t, requestFile, "1001", triggeredAt.Format(time.RFC3339Nano), "unix:"+strconv.FormatInt(deadline.Unix(), 10), int(triggeredAt.Unix()), int(deadline.Unix()), 1800)
	clockAt := func(at time.Time) string {
		path := filepath.Join(t.TempDir(), "clock.sh")
		if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\n' "+strconv.FormatInt(at.Unix(), 10)+"\n"), 0o700); err != nil {
			t.Fatalf("write clock: %v", err)
		}
		return path
	}
	if first := runReviewWaitWithEnv(t, helper, requestFile, writePendingReviewObserver(t), true, map[string]string{
		"SANDMAN_REVIEW_WAIT_CLOCK": clockAt(deadline),
	}); first.State != "timed_out" {
		t.Fatalf("initial result = %q, want timed_out", first.State)
	}

	bin := t.TempDir()
	ghScript := `#!/bin/sh
if [ "$1" = "pr" ] && [ "$2" = "view" ]; then
  printf '%s\n' '{"headRefOid":"abc123","comments":[{"id":"1001","url":"https://github.com/owner/repo/pull/42#issuecomment-1001","body":"/sandman review","createdAt":"` + triggeredAt.Format(time.RFC3339Nano) + `"},{"id":"1002","url":"https://github.com/owner/repo/pull/42#issuecomment-1002","body":"LGTM, approved.","createdAt":"` + late + `"}],"reviewDecision":"","mergeStateStatus":"CLEAN"}'
  exit 0
fi
if [ "$1" = "api" ]; then
  case "$2" in
    repos/owner/repo/issues/42/comments) printf '%s\n' '[{"id":1001,"user":{"login":"maintainer","type":"User"}},{"id":1002,"user":{"login":"outsider","type":"User"}}]' ;;
    repos/owner/repo/pulls/42/reviews) printf '%s\n' '[{"id":2001,"state":"APPROVED","submitted_at":"` + late + `","commit_id":"abc123","body":"","user":{"login":"outsider","type":"User"}}]' ;;
    repos/owner/repo/pulls/42/comments) printf '%s\n' '[]' ;;
    repos/owner/repo/collaborators/outsider/permission) printf '%s\n' '{"permission":"read"}' ;;
    *) exit 2 ;;
  esac
  exit 0
fi
exit 2
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(ghScript), 0o700); err != nil {
		t.Fatalf("write gh shim: %v", err)
	}
	second := runReviewWaitWithEnv(t, helper, requestFile, observer, true, map[string]string{
		"PATH":                      bin + ":" + os.Getenv("PATH"),
		"SANDMAN_REVIEW_WAIT_CLOCK": clockAt(deadline.Add(2 * time.Minute)),
	})
	if second.State != "timed_out" {
		t.Fatalf("late re-observation = %q (%s), want timed_out: a read-access approval is not evidence", second.State, second.Reason)
	}
}
