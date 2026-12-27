package logging

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

type Entry struct {
	Timestamp time.Time `json:"timestamp"`
	Level     string    `json:"level"`
	Component string    `json:"component"`
	Message   string    `json:"message"`
}

// RingLogger writes structured log lines to stdout (for systemd/journald)
// and keeps the latest N entries in RAM for the Web Dashboard live log viewer.
type RingLogger struct {
	mu      sync.RWMutex
	entries []Entry
	max     int
	out     io.Writer
}

func NewRingLogger(max int, out io.Writer) *RingLogger {
	if max <= 0 {
		max = 500
	}
	if out == nil {
		out = os.Stdout
	}
	return &RingLogger{
		entries: make([]Entry, 0, max),
		max:     max,
		out:     out,
	}
}

func (l *RingLogger) Log(level, component, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	entry := Entry{
		Timestamp: time.Now().UTC(),
		Level:     level,
		Component: component,
		Message:   msg,
	}

	l.mu.Lock()
	if len(l.entries) >= l.max {
		copy(l.entries, l.entries[1:])
		l.entries[len(l.entries)-1] = entry
	} else {
		l.entries = append(l.entries, entry)
	}
	l.mu.Unlock()

	_, _ = fmt.Fprintf(l.out, "%s [%s] [%s] %s\n",
		entry.Timestamp.Format(time.RFC3339), level, component, msg)
}

func (l *RingLogger) Info(component, format string, args ...any) {
	l.Log("INFO", component, format, args...)
}

func (l *RingLogger) Warn(component, format string, args ...any) {
	l.Log("WARN", component, format, args...)
}

func (l *RingLogger) Error(component, format string, args ...any) {
	l.Log("ERROR", component, format, args...)
}

func (l *RingLogger) Recent(limit int) []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()

	total := len(l.entries)
	if limit <= 0 || limit > total {
		limit = total
	}
	start := total - limit
	out := make([]Entry, limit)
	copy(out, l.entries[start:])
	return out
}
