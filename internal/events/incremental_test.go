package events

import (
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

func TestIncrementalLogSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log := NewIncrementalLog(&JSONLLogger{Path: path})
	writer := &JSONLLogger{Path: path}
	if err := log.Log(Event{Type: TypeRunStarted, RunID: "one", Issue: 42, Payload: map[string]any{"items": []any{map[string]any{"branch": "main"}}}}); err != nil {
		t.Fatal(err)
	}
	got := checkFullRead(t, log, path)
	*got[0].IssueRef = 7
	got[0].Payload["items"].([]any)[0].(map[string]any)["branch"] = "changed"
	got[0].RunID = "changed"
	checkFullRead(t, log, path)
	if err := writer.Log(Event{Type: TypeRunStarted, RunID: "two", Issue: 43}); err != nil {
		t.Fatal(err)
	}
	checkFullRead(t, log, path)
	if err := log.LogDurable(Event{Type: TypeRunFinished, RunID: "one", Issue: 42, Payload: map[string]any{"status": "success"}}); err != nil {
		t.Fatal(err)
	}
	checkFullRead(t, log, path)
}

func checkFullRead(t *testing.T, log EventLog, path string) []Event {
	t.Helper()
	got, err := log.Read()
	if err != nil {
		t.Fatal(err)
	}
	want, err := (&JSONLLogger{Path: path}).Read()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(ProjectRunStates(got), ProjectRunStates(want)) {
		t.Fatalf("incremental events = %+v, full read = %+v", got, want)
	}
	return got
}

func TestIncrementalLogConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log := NewIncrementalLog(&JSONLLogger{Path: path})
	const count = 25
	var wg sync.WaitGroup
	start := make(chan struct{})
	for id, writer := range []EventLog{log, &JSONLLogger{Path: path}} {
		wg.Go(func() {
			<-start
			for i := range count {
				if err := writer.Log(Event{RunID: fmt.Sprintf("%d-%d", id, i), Type: TypeRunStarted}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for range 2 {
		wg.Go(func() {
			<-start
			var prev []Event
			for range count {
				got, err := log.Read()
				if err != nil {
					t.Error(err)
					return
				}
				if len(got) < len(prev) || (len(prev) > 0 && !reflect.DeepEqual(got[:len(prev)], prev)) {
					t.Errorf("lost or reordered events: %v after %v", got, prev)
					return
				}
				prev = got
			}
		})
	}
	close(start)
	wg.Wait()
	if got := checkFullRead(t, log, path); len(got) != count*2 {
		t.Fatalf("got %d events, want %d", len(got), count*2)
	}
}
