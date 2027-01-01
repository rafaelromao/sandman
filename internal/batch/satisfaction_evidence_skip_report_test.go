package batch

import (
	"bytes"
	"context"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/github/githubtest"
)

// TestSkipImplementedPromotedChange pins #3250 at the external public
// boundary: when the implementing PR was merged into a branch other than the
// Base being checked, the skip report names both the merge target and the
// checked Base.
func TestSkipImplementedPromotedChange(t *testing.T) {
	finder := githubtest.ImplementedPRFinder(func(_ context.Context, _ string, _ []int) (map[int]github.ImplementingPR, error) {
		return map[int]github.ImplementingPR{
			17: {Number: 40, BaseRefName: "feature/x"},
		}, nil
	})
	live := struct {
		githubtest.Client
		githubtest.ImplementedPRFinder
	}{
		ImplementedPRFinder: finder,
	}
	evidence := NewSatisfactionEvidence(&live, nil)
	var warnings bytes.Buffer
	kept, skipped, err := evidence.SkipImplemented(context.Background(), "main", []int{17}, &warnings)
	if err != nil {
		t.Fatalf("SkipImplemented: %v", err)
	}
	if len(kept) != 0 || skipped != 1 {
		t.Fatalf("kept = %v, skipped = %d, want no kept and 1 skipped", kept, skipped)
	}
	want := "Issue #17 is implemented (PR #40 merged into feature/x; change present on main), skipping\n"
	if got := warnings.String(); got != want {
		t.Fatalf("warnings = %q, want %q", got, want)
	}
}
