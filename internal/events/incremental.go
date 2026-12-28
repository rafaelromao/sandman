package events

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// IncrementalLog decorates a JSONL logger. The logger's mutex and flock
// serialize cache updates with both local and cross-process appends.
type IncrementalLog struct {
	*JSONLLogger
	cache    []Event
	last     unix.Stat_t
	digest   []byte
	complete bool
	stable   bool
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
		f, err := l.ensureOpen()
		if err != nil {
			return err
		}
		var info unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &info); err != nil {
			return fmt.Errorf("stat event log: %w", err)
		}
		if err := l.refresh(f, info); err != nil {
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

// A larger file might also be a truncate-and-rewrite. Validate the
// previous prefix before decoding just the tail. Unchanged polls need
// only metadata, including ctime for rewrites that restore mtime.
func (l *IncrementalLog) refresh(f *os.File, info unix.Stat_t) error {
	old := l.last
	same := info.Dev == old.Dev && info.Ino == old.Ino
	unchanged := same && info.Size == old.Size && info.Mtim == old.Mtim && info.Ctim == old.Ctim
	if unchanged && l.stable {
		return nil
	}
	// Two writes within a filesystem timestamp tick can share both times.
	// Trust metadata only after verifying the contents outside that tick,
	// allowing for filesystems with whole-second timestamp resolution.
	stable := time.Since(time.Unix(info.Ctim.Unix())) > time.Second
	h := sha256.New()
	var offset int64
	var prefix []Event
	if unchanged || (same && info.Size > old.Size && l.complete) {
		if _, err := io.CopyN(h, io.NewSectionReader(f, 0, old.Size), old.Size); err != nil {
			return fmt.Errorf("verify event log prefix: %w", err)
		}
		if bytes.Equal(h.Sum(nil), l.digest) {
			if unchanged {
				l.stable = stable
				return nil
			}
			offset = old.Size
			prefix = l.cache
		} else {
			h.Reset()
		}
	}
	raw := make([]byte, info.Size-offset)
	if _, err := f.ReadAt(raw, offset); err != nil {
		return fmt.Errorf("read event log: %w", err)
	}
	next, bad := parseLogLines(string(raw))
	if err := l.quarantine(bad); err != nil {
		return err
	}
	h.Write(raw)
	l.digest = h.Sum(nil)
	l.cache = append(prefix, next...)
	l.last = info
	l.stable = stable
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
