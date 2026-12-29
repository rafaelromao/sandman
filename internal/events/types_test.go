package events

import (
	"slices"
	"testing"
)

func TestEventTypeChecks(t *testing.T) {
	t.Parallel()
	starts := []string{"run.started", "run.continued"}
	ends := []string{"run.finished", "run.aborted", "run.cancelled"}
	shortage := []string{
		"ci.shortage_recovery.window_opened", "ci.shortage_recovery.status_check", "ci.shortage_recovery.rerun_intent",
		"ci.shortage_recovery.rerun_outcome", "ci.shortage_recovery.binding_retired", "ci.shortage_recovery.later_addition",
	}
	types := []string{"", "run.later_addition", "ci.shortage_recovery.later_addition"}
	for _, eventType := range declaredEventTypes(t) {
		types = append(types, eventType)
	}
	for _, eventType := range types {
		event := Event{Type: eventType}
		if got, want := event.StartsExecution(), slices.Contains(starts, eventType); got != want {
			t.Errorf("%q StartsExecution = %t, want %t", eventType, got, want)
		}
		if got, want := event.EndsExecution(), slices.Contains(ends, eventType); got != want {
			t.Errorf("%q EndsExecution = %t, want %t", eventType, got, want)
		}
		if got, want := event.IsCIShortageRecovery(), slices.Contains(shortage, eventType); got != want {
			t.Errorf("%q IsCIShortageRecovery = %t, want %t", eventType, got, want)
		}
	}
}
