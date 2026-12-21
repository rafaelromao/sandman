package batch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/rafaelromao/sandman/internal/github"
)

type countingPermissionClient struct {
	github.Client
	mu      sync.Mutex
	lookups map[string]int
	fail    bool
}

func (c *countingPermissionClient) CollaboratorPermission(_ context.Context, login string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lookups == nil {
		c.lookups = map[string]int{}
	}
	c.lookups[login]++
	if c.fail {
		return "", errors.New("GitHub unavailable")
	}
	return "write", nil
}

func (c *countingPermissionClient) count(login string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lookups[login]
}

// A Run asks GitHub for each review author's permission once, whatever the
// login's case and however many polls need it. Another Run asks again, a
// failed lookup is not remembered, and Runs observed in parallel share the
// store safely.
func TestReviewAuthorAccessLooksUpEachAuthorOncePerRun(t *testing.T) {
	client := &countingPermissionClient{}
	access := newReviewAuthorAccess()
	for _, login := range []string{"Maintainer", "maintainer", " MAINTAINER "} {
		if allowed, permission, err := access.canWrite(t.Context(), client, "run-1", login); err != nil || !allowed || permission != "write" {
			t.Fatalf("canWrite(%q) = %t/%s/%v, want write access", login, allowed, permission, err)
		}
	}
	if got := client.count("Maintainer"); got != 1 || client.count("maintainer")+client.count("MAINTAINER") != 0 {
		t.Fatalf("lookups = %v, want one for the Run", client.lookups)
	}
	if _, _, err := access.canWrite(t.Context(), client, "run-2", "maintainer"); err != nil || client.count("maintainer") != 1 {
		t.Fatalf("another Run: err=%v lookups=%v, want its own lookup", err, client.lookups)
	}

	client.fail = true
	if _, _, err := access.canWrite(t.Context(), client, "run-1", "newcomer"); !errors.Is(err, errReviewAuthorLookup) {
		t.Fatalf("failed lookup err = %v, want errReviewAuthorLookup", err)
	}
	client.fail = false
	if allowed, _, err := access.canWrite(t.Context(), client, "run-1", "newcomer"); err != nil || !allowed || client.count("newcomer") != 2 {
		t.Fatalf("after a failed lookup: allowed=%t err=%v lookups=%d, want a fresh lookup", allowed, err, client.count("newcomer"))
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(runID string) {
			defer wg.Done()
			if allowed, _, err := access.canWrite(context.Background(), client, runID, "reviewer"); err != nil || !allowed {
				t.Errorf("parallel Run %s: allowed=%t err=%v", runID, allowed, err)
			}
		}(fmt.Sprintf("parallel-%d", i))
	}
	wg.Wait()
	if got := client.count("reviewer"); got != 16 {
		t.Fatalf("parallel Runs looked the author up %d times, want once each (16)", got)
	}
}
