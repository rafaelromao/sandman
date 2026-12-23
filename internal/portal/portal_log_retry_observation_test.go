package portal

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestPortalContinuityFixtureRetainsBackoffEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pollAfter int
		want      bool
	}{
		{"before final close is not evidence", 2, false},
		{"during backoff remains visible after recovery", 3, true},
		{"after recovery is not evidence", 4, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &portalLogContinuityFixture{closeNext: 3, streamStatus: portalContinuityStreamStatus{Connections: 1}}
			stream := f.trackStream(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
			for attempt := 1; attempt <= 4; attempt++ {
				w := httptest.NewRecorder()
				stream.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/runs/stream?cursor=accepted", nil))
				wantStatus := http.StatusNoContent
				if attempt == 4 {
					wantStatus = http.StatusOK
				}
				if w.Code != wantStatus {
					t.Fatalf("attempt %d returned %d, want %d", attempt, w.Code, wantStatus)
				}
				if attempt == tc.pollAfter {
					f.recordNotModified()
				}
			}
			// Simulate the browser's first observation arriving only after
			// all retries. No intermediate counter value can be sampled now.
			status := f.status()
			if !slices.Equal(status.ForcedCloseConnections, []int{2, 3, 4}) ||
				status.Connections != 5 || status.ForcedCloses != 3 ||
				status.BackoffNotModified != tc.want || status.SummaryNotModified != 1 {
				t.Fatalf("unexpected recorded sequence: %+v", status)
			}
		})
	}
}
