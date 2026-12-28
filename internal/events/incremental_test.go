package events

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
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

func TestIncrementalLogRewrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log := NewIncrementalLog(&JSONLLogger{Path: path})
	checkFullRead(t, log, path)
	write := func(file, contents string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const a = "{\"run_id\":\"a\"}\n"
	const b = "{\"run_id\":\"b\"}\n"
	write(path, a+b)
	checkFullRead(t, log, path)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	write(path, b+a)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	checkFullRead(t, log, path)
	write(path, a+a+b)
	checkFullRead(t, log, path)
	write(path, b)
	checkFullRead(t, log, path)
	write(path+".new", a)
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	checkFullRead(t, log, path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkFullRead(t, log, path)
	if err := log.Log(Event{RunID: "recreated"}); err != nil {
		t.Fatal(err)
	}
	if got := checkFullRead(t, log, path); len(got) != 1 || got[0].RunID != "recreated" {
		t.Fatalf("after removal: %v", got)
	}
}

func TestIncrementalLogQuarantineRetryAndPartialTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log := NewIncrementalLog(&JSONLLogger{Path: path})
	if err := log.Log(Event{RunID: "one"}); err != nil {
		t.Fatal(err)
	}
	checkFullRead(t, log, path)
	appendRaw := func(data string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(data); err != nil {
			t.Fatal(err)
		}
	}
	side := path + ".malformed"
	if err := os.Mkdir(side, 0700); err != nil {
		t.Fatal(err)
	}
	appendRaw("broken\n{\"run_id\":")
	if _, err := log.Read(); err == nil {
		t.Fatal("missing quarantine error")
	}
	if err := os.Remove(side); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got, err := log.Read(); err != nil || len(got) != 1 {
			t.Fatalf("read after retry: %v, %v", got, err)
		}
	}
	appendRaw("\"two\"}\n")
	got, err := log.Read()
	if err != nil || len(got) != 2 || got[1].RunID != "two" {
		t.Fatalf("completed tail: %v, %v", got, err)
	}
	bad, err := os.ReadFile(side)
	if err != nil || string(bad) != "broken\n{\"run_id\":\n" {
		t.Fatalf("quarantine: %q, %v", bad, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := log.Read(); err == nil || got != nil {
		t.Fatalf("unreadable log returned %v, %v", got, err)
	}
}

// Simulate a filesystem where two writes fall in the same timestamp tick.
func TestIncrementalLogSameTickRewrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	log := NewIncrementalLog(&JSONLLogger{Path: path})
	if err := log.Log(Event{RunID: "old"}); err != nil {
		t.Fatal(err)
	}
	_, version, err := log.ReadSince("")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(data, []byte("old"), []byte("new"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(path, &log.last); err != nil {
		t.Fatal(err)
	}
	got, updated, err := log.ReadSince(version)
	if err != nil || updated == version || len(got) != 1 || got[0].RunID != "new" {
		t.Fatalf("same-tick replacement returned %v, %v", got, err)
	}
}
