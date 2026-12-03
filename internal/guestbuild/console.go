package guestbuild

import (
	"bytes"
	"strings"
	"sync"
	"time"
)

const (
	// maxConsoleBytes bounds the retained guest console: only diagnostics, never
	// a build artifact or app data.
	maxConsoleBytes = 32 << 10
	// errorConsoleBytes bounds the console excerpt added to a failed build.
	errorConsoleBytes = 2 << 10
	// The pinned image prints exactly these markers on its console.
	consolePrefix  = "YESI_BUILDER "
	markGuestReady = "guest-ready"
	markCheckStart = "check-start"
	markCheckDone  = "check-done"
)

// markers is the fixed allowlist of console markers. Guest output is untrusted,
// so no other name is recorded.
var markers = map[string]struct{}{markGuestReady: {}, markCheckStart: {}, markCheckDone: {}}

// console keeps a bounded, sanitized tail of the guest console and the arrival
// time of each recognised phase marker. Everything else the guest or app prints
// is ignored for timings.
type console struct {
	mu      sync.Mutex
	limit   int
	tailBuf []byte
	partial []byte
	marks   map[string]time.Time
}

func newConsole(limit int) *console {
	return &console{limit: limit, marks: map[string]time.Time{}}
}

func (c *console) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tailBuf = append(c.tailBuf, p...)
	if len(c.tailBuf) > c.limit {
		c.tailBuf = append(c.tailBuf[:0], c.tailBuf[len(c.tailBuf)-c.limit:]...)
	}
	c.partial = append(c.partial, p...)
	for {
		index := bytes.IndexByte(c.partial, '\n')
		if index < 0 {
			break
		}
		c.mark(string(c.partial[:index]))
		c.partial = c.partial[index+1:]
	}
	if len(c.partial) > 256 {
		c.partial = c.partial[len(c.partial)-256:]
	}
	return len(p), nil
}

func (c *console) mark(line string) {
	name, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), consolePrefix)
	if !ok {
		return
	}
	if _, allowed := markers[name]; !allowed {
		return
	}
	if _, seen := c.marks[name]; !seen {
		c.marks[name] = time.Now()
	}
}

func (c *console) snapshot() map[string]time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	marks := make(map[string]time.Time, len(c.marks))
	for name, at := range c.marks {
		marks[name] = at
	}
	return marks
}

func (c *console) available() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tailBuf) > 0
}

// tail returns the last n bytes of the guest console with control characters
// replaced, so a failure reason cannot inject escape sequences or terminal
// control into the daemon log.
func (c *console) tail(n int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.tailBuf
	if len(b) > n {
		b = b[len(b)-n:]
	}
	clean := make([]byte, 0, len(b))
	for _, ch := range b {
		switch {
		case ch == '\n' || ch == '\t':
			clean = append(clean, ch)
		case ch < 0x20 || ch == 0x7f:
			clean = append(clean, '.')
		default:
			clean = append(clean, ch)
		}
	}
	return strings.TrimSpace(string(clean))
}
