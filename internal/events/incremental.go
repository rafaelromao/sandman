package events

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
)

// IncrementalLog decorates a JSONL logger. The logger's mutex and flock
// serialize cache updates with both local and cross-process appends.
type IncrementalLog struct {
	*JSONLLogger
	cache    []Event
	offset   int64
	digest   []byte
	complete bool
}

// NewIncrementalLog keeps Log and LogDurable on the supplied logger.
func NewIncrementalLog(logger *JSONLLogger) *IncrementalLog {
	return &IncrementalLog{JSONLLogger: logger}
}

func (l *IncrementalLog) Read() ([]Event, error) {
	list, _, err := l.ReadSince("")
	return list, err
}

// ReadSince returns a complete snapshot and its opaque version. Passing a
// previous nonempty version skips copying an unchanged snapshot. The
// version is sampled under the same lock as the events it identifies.
func (l *IncrementalLog) ReadSince(previous string) ([]Event, string, error) {
	if _, err := os.Stat(l.Path); err != nil {
		if os.IsNotExist(err) {
			return []Event{}, "missing", nil
		}
		return nil, "", fmt.Errorf("stat event log: %w", err)
	}
	var snapshot []Event
	var version string
	err := l.withLock(func() error {
		// Recheck access even when the bytes are unchanged. A retained
		// writer can outlive permission changes. Match a fresh JSONL
		// read's access flags and leave creation to the logger.
		f, err := os.OpenFile(l.Path, os.O_APPEND|os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("open event log: %w", err)
		}
		defer f.Close()
		if err := l.refresh(f); err != nil {
			return err
		}
		version = string(l.digest)
		if version != previous {
			snapshot = l.cache
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return cloneEvents(snapshot), version, nil
}

// refresh runs under the logger lock. Size and timestamps cannot prove
// the prefix is intact: even an old, unchanged inode can be rewritten via
// a shared mapping. Stream the prefix without retaining or decoding it
// again. Only a verified, newline-terminated prefix can precede a new tail.
func (l *IncrementalLog) refresh(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat event log: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("read event log: expected a regular file, got %s", info.Mode().Type())
	}
	h := sha256.New()
	var offset int64
	var prefix []Event
	if l.offset > 0 && info.Size() >= l.offset {
		if _, err := io.CopyN(h, io.NewSectionReader(f, 0, l.offset), l.offset); err != nil {
			return fmt.Errorf("verify event log prefix: %w", err)
		}
		if bytes.Equal(h.Sum(nil), l.digest) {
			if info.Size() == l.offset {
				return nil
			}
			if l.complete {
				offset = l.offset
				prefix = l.cache
			}
		}
		if offset == 0 {
			h.Reset()
		}
	}
	raw, err := io.ReadAll(io.NewSectionReader(f, offset, info.Size()-offset))
	if err != nil {
		return fmt.Errorf("read event log: %w", err)
	}
	if int64(len(raw)) != info.Size()-offset {
		return fmt.Errorf("read event log: %w", io.ErrUnexpectedEOF)
	}
	next, bad := parseLogLines(string(raw))
	if err := l.quarantine(bad); err != nil {
		return err
	}
	h.Write(raw)
	l.digest = h.Sum(nil)
	l.cache = append(prefix, next...)
	l.offset = info.Size()
	l.complete = len(raw) > 0 && raw[len(raw)-1] == '\n'
	return nil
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
