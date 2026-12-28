package events

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// IncrementalLog decorates a JSONL logger. The logger's mutex and flock
// serialize cache updates with both local and cross-process appends.
type IncrementalLog struct {
	*JSONLLogger
	cache []Event
	last  unix.Stat_t
}

// NewIncrementalLog keeps Log and LogDurable on the supplied logger.
func NewIncrementalLog(logger *JSONLLogger) *IncrementalLog {
	return &IncrementalLog{JSONLLogger: logger}
}

func (l *IncrementalLog) Read() ([]Event, error) {
	if _, err := os.Stat(l.Path); err != nil {
		if os.IsNotExist(err) {
			return []Event{}, nil
		}
		return nil, fmt.Errorf("stat event log: %w", err)
	}
	var snapshot []Event
	err := l.withLock(func() error {
		f, err := l.ensureOpen()
		if err != nil {
			return err
		}
		var info unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &info); err != nil {
			return fmt.Errorf("stat event log: %w", err)
		}
		if info.Size != l.last.Size {
			raw, err := io.ReadAll(io.NewSectionReader(f, l.last.Size, info.Size-l.last.Size))
			if err != nil {
				return fmt.Errorf("read event log: %w", err)
			}
			next, _ := parseLogLines(string(raw))
			l.cache = append(l.cache, next...)
			l.last = info
		}
		snapshot = l.cache
		return nil
	})
	if err != nil {
		return nil, err
	}
	return cloneEvents(snapshot), nil
}

// Clone outside the file lock. Cached records are immutable, including
// the JSON containers and optional issue pointer reachable from each one.
func cloneEvents(src []Event) []Event {
	if src == nil {
		return nil
	}
	out := make([]Event, len(src))
	for i, e := range src {
		if e.IssueRef != nil {
			issue := *e.IssueRef
			e.IssueRef = &issue
		}
		if e.Payload != nil {
			e.Payload = cloneJSON(e.Payload).(map[string]any)
		}
		out[i] = e
	}
	return out
}

func cloneJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = cloneJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneJSON(item)
		}
		return out
	default:
		return v
	}
}
