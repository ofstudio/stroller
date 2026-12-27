package recorder

import (
	"regexp"
	"strings"
	"sync"
)

var link = regexp.MustCompile(`(?i)https?://[^\s]+`)

// logBuffer retains the most recent 64 KiB of concurrent media tool output.
type logBuffer struct {
	mu   sync.Mutex // Protects the shared log tail
	tail string     // Most recent bytes, potentially starting mid-line
}

// Write appends diagnostic output and discards older bytes beyond the limit.
func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tail += string(p)
	if len(l.tail) > 64<<10 {
		l.tail = l.tail[len(l.tail)-(64<<10):]
	}
	return len(p), nil
}

// String returns up to 200 lines with source URLs redacted.
func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines := strings.Split(strings.TrimSpace(l.tail), "\n")
	if len(lines) > 200 {
		lines = lines[len(lines)-200:]
	}
	return link.ReplaceAllString(strings.Join(lines, "\n"), "[URL]")
}
