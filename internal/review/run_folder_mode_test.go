package review

import (
	"context"
	"testing"

	"github.com/rafaelromao/sandman/internal/batch"
	"github.com/rafaelromao/sandman/internal/github"
	"github.com/rafaelromao/sandman/internal/testenv"
)

func TestPrepareReviewRunCreatesOwnerOnlyRunFolder(t *testing.T) {
	testenv.ClearUmask(t)
	gh := &fakeGH{prFetch: map[int]*github.PR{42: {Number: 42, Title: "T", Body: "B"}}}
	runner := batchFunc(func(context.Context, batch.Request) (*batch.Result, error) {
		return &batch.Result{}, nil
	})
	d, _, _ := newReviewLaunchTestDaemon(t, gh, runner, newReviewLaunchTestConfig())

	runFolder, _, session, _, err := d.prepareReviewRun(context.Background(), 42, "c1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	testenv.RequireMode(t, runFolder, 0o700)
}
