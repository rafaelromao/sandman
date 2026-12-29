package portal

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/rafaelromao/sandman/internal/runid"
)

// Fixture identities for tests.
//
// A run or batch identifier written as one literal next to a key-like name
// (`Key:`, `runKey :=`, `batchKey:`) reads as a credential to the secret
// scanner: a 12-digit timestamp, four hex digits and a subject score above the
// entropy threshold. Never weaken the scanner for that. Instead:
//
//   - When the identity's grammar matters, build it from its semantic
//     components with fixtureBatchID or fixtureRunID, which delegate to runid.
//   - When only distinctness matters, build a plainly synthetic label with
//     fixtureLabel, for example fixtureLabel("historical", "42").
//   - Inside an embedded script, use fixtureIds.run("42") or
//     fixtureIds.batch("42"); fixtureIDsJS supplies them from the same
//     constants.
//
// A call expression is not a literal, so neither form can match a credential
// pattern, and the values stay identical from run to run.

// fixtureBatchShortID is the shared four-hex-digit short ID of every fixture
// batch; one value keeps run and batch fixtures in agreement.
const fixtureBatchShortID = "abcd"

// fixtureBatchTS is the shared run timestamp (yyMMddHHmmss), derived from a
// fixed instant so every fixture agrees and no wall clock leaks in.
func fixtureBatchTS() string {
	return time.Date(2026, time.June, 18, 11, 38, 25, 0, time.UTC).Format("060102150405")
}

// fixtureBatchID returns the canonical single-issue batch ID `<ts>-<sid>-<subject>`.
func fixtureBatchID(subject string) string {
	return runid.NewBatchID(runid.KindIssue, 1, subject, fixtureBatchTS(), fixtureBatchShortID)
}

// fixtureRunID returns the canonical run ID `<ts>-<sid>-<subject>`.
func fixtureRunID(subject string) string {
	return runid.NewRunID(runid.KindIssue, subject, fixtureBatchTS(), fixtureBatchShortID)
}

// fixtureLabel joins readable words into a synthetic identity for tests whose
// behavior does not depend on the run ID grammar.
func fixtureLabel(parts ...string) string {
	return strings.Join(parts, "-")
}

// fixtureIDsJS returns the embedded-JS counterpart of fixtureBatchID and
// fixtureRunID: a `fixtureIds` object whose values come from the same Go
// constants, so a script fixture can write fixtureIds.run('42') instead of a
// credential-shaped literal and still agree with the Go side.
func fixtureIDsJS() string {
	return fmt.Sprintf(`const fixtureIds = (() => {
  const ts = %q;
  const shortId = %q;
  const identity = (subject) => [ts, shortId, subject].join('-');
  return { batch: identity, run: identity };
})();
`, fixtureBatchTS(), fixtureBatchShortID)
}

func TestFixtureIDs_FollowTheRunIDGrammar(t *testing.T) {
	ts := fixtureBatchTS()
	if _, err := time.Parse("060102150405", ts); err != nil {
		t.Fatalf("fixture timestamp %q is not a yyMMddHHmmss run timestamp: %v", ts, err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{4}$`).MatchString(fixtureBatchShortID) {
		t.Fatalf("fixture short ID %q is not four lowercase hex digits", fixtureBatchShortID)
	}

	batch := fixtureBatchID("42")
	if want := runid.NewBatchID(runid.KindIssue, 1, "42", ts, fixtureBatchShortID); batch != want {
		t.Fatalf("fixtureBatchID(42) = %q, want runid.NewBatchID output %q", batch, want)
	}
	kind, ok := runid.KindFromDirName(batch)
	if !ok || kind != runid.KindIssue {
		t.Fatalf("runid does not classify fixture batch %q as an issue batch: kind=%v ok=%v", batch, kind, ok)
	}

	run := fixtureRunID("row-42")
	if want := runid.NewRunID(runid.KindIssue, "row-42", ts, fixtureBatchShortID); run != want {
		t.Fatalf("fixtureRunID(row-42) = %q, want runid.NewRunID output %q", run, want)
	}
	if _, ok := runid.KindFromDirName(run); !ok {
		t.Fatalf("runid rejects fixture run %q as a canonical identity", run)
	}
}

func TestFixtureIDs_ArePinnedToOneInstant(t *testing.T) {
	// The suite compares full identity strings, so the instant must never drift
	// with the wall clock or between calls.
	want := time.Date(2026, time.June, 18, 11, 38, 25, 0, time.UTC)
	got, err := time.Parse("060102150405", fixtureBatchTS())
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Fatalf("fixture instant = %s, want %s", got, want)
	}
	if fixtureRunID("42") != fixtureBatchID("42") {
		t.Fatalf("a single-issue run and its batch must share one identity: run=%q batch=%q", fixtureRunID("42"), fixtureBatchID("42"))
	}
}

func TestFixtureIDs_ReproduceTheIdentitiesTheMigratedFixturesUsed(t *testing.T) {
	// Browser-gated tests cannot run everywhere, so pin here that migrating
	// them from literals changed no value. The legacy form is composed from
	// parts so no credential-shaped literal returns to the tree.
	legacy := func(subject string) string {
		return strings.Join([]string{"260618113825", "abcd", subject}, "-")
	}
	for _, subject := range []string{"42", "99", "row-42"} {
		if got, want := fixtureRunID(subject), legacy(subject); got != want {
			t.Errorf("fixtureRunID(%q) = %q, want the value migrated fixtures used: %q", subject, got, want)
		}
		if got, want := fixtureBatchID(subject), legacy(subject); got != want {
			t.Errorf("fixtureBatchID(%q) = %q, want the value migrated fixtures used: %q", subject, got, want)
		}
	}
}

func TestFixtureLabel_JoinsReadableWordsForIdentitiesWhoseFormatIsImmaterial(t *testing.T) {
	cases := []struct {
		parts []string
		want  string
	}{
		{[]string{"historical", "42"}, "historical-42"},
		{[]string{"run"}, "run"},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := fixtureLabel(tc.parts...); got != tc.want {
			t.Errorf("fixtureLabel(%q) = %q, want %q", tc.parts, got, tc.want)
		}
	}
}

func TestFixtureIDs_JSPreludeMatchesGoHelpers(t *testing.T) {
	// Embedded-JS fixtures build identities through fixtureIds, which must agree
	// with the Go helpers or a Go assertion and a browser-side fixture would
	// quietly describe different runs. Check it through both script runners.
	var checks strings.Builder
	for _, subject := range []string{"42", "99", "row-42", "PR99"} {
		fmt.Fprintf(&checks, "assertSame(fixtureIds.run(%q), %q);\n", subject, fixtureRunID(subject))
		fmt.Fprintf(&checks, "assertSame(fixtureIds.batch(%q), %q);\n", subject, fixtureBatchID(subject))
	}
	js := `function assertSame(got, want) {
  if (got !== want) throw new Error('fixtureIds drifted from the Go helpers: got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
}
` + checks.String() + "console.log('PASS');\n"

	t.Run("diff runner", func(t *testing.T) { runNodeScript(t, js) })
	t.Run("portal html runner", func(t *testing.T) { runPortalHTMLScript(t, js) })
}
