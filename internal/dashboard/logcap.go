package dashboard

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// The dashboard's log goes to dashboard.log, which only grows. Anything
// a web page can trigger without the token (a refused /api/open link, a
// wrong Host, Origin or token) is logged at debug level and at most
// refusalBurst times per refusalWindow, and everything the dashboard
// writes passes through a cappedWriter, so neither a page nor a bug can
// fill the disk.

const (
	refusalBurst  = 10
	refusalWindow = time.Minute
)

// Log budget: logBurst bytes at once, refilled at logRefill bytes per
// hour, and never more than logLifetime bytes from one process.
const (
	logBurst    = 1 << 20
	logRefill   = 1 << 20
	logLifetime = 16 << 20
)

// Warnings and errors have a budget of their own, outside the one above
// and its lifetime limit, so they are still written after a flood of
// other lines: urgentBurst bytes at once, refilled at urgentRefill bytes
// per hour.
const (
	urgentBurst  = 256 << 10
	urgentRefill = 64 << 10
)

// refusalLimiter counts refusals per window.
type refusalLimiter struct {
	mu         sync.Mutex
	start      time.Time
	n          int
	suppressed int
}

// allow reports whether a refusal may be logged now, and how many were
// dropped in the window before (to log once when a new window starts).
func (l *refusalLimiter) allow(now time.Time) (ok bool, dropped int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.start) >= refusalWindow {
		dropped = l.suppressed
		l.start, l.n, l.suppressed = now, 0, 0
	}
	if l.n >= refusalBurst {
		l.suppressed++
		return false, 0
	}
	l.n++
	return true, dropped
}

// refused logs a request refused before it was authenticated, at debug
// level and rate limited.
func (s *server) refused(r *http.Request, why string) {
	ok, dropped := s.refusals.allow(time.Now())
	if dropped > 0 {
		s.log.Debug("refused requests not logged", "count", dropped)
	}
	if !ok {
		return
	}
	peer, _, _ := net.SplitHostPort(r.RemoteAddr)
	s.log.Debug("request refused", "why", why, "method", r.Method, "path", r.URL.Path, "peer", peer)
}

// cappedWriter passes writes on while the budget lasts and drops them
// after, noting once how many it dropped when writing resumes.
type cappedWriter struct {
	mu       sync.Mutex
	w        io.Writer
	tokens   float64
	last     time.Time
	total    int64
	dropped  int64
	now      func() time.Time
	stopped  bool
	burst    float64
	perHour  float64
	lifetime int64

	// The budget of warnings and errors.
	urgent        float64
	urgentBurst   float64
	urgentPerHour float64
}

func newCappedWriter(w io.Writer) *cappedWriter {
	return &cappedWriter{w: w, tokens: logBurst, now: time.Now, burst: logBurst, perHour: logRefill, lifetime: logLifetime,
		urgent: urgentBurst, urgentBurst: urgentBurst, urgentPerHour: urgentRefill}
}

// isUrgent reports whether p is a warning or error line of slog's text
// handler ("time=... level=WARN msg=...").
func isUrgent(p []byte) bool {
	head := p[:min(len(p), 80)]
	return bytes.Contains(head, []byte(" level=WARN ")) || bytes.Contains(head, []byte(" level=ERROR "))
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if !c.last.IsZero() {
		h := now.Sub(c.last).Hours()
		c.tokens = min(c.tokens+h*c.perHour, c.burst)
		c.urgent = min(c.urgent+h*c.urgentPerHour, c.urgentBurst)
	}
	c.last = now
	n := int64(len(p))
	if isUrgent(p) {
		if float64(n) > c.urgent {
			c.dropped++
			return len(p), nil
		}
		c.urgent -= float64(n)
		return c.w.Write(p)
	}
	if c.stopped || c.total+n > c.lifetime || float64(n) > c.tokens {
		if !c.stopped && c.total+n > c.lifetime {
			c.stopped = true
			note := []byte("dashboard log limit reached; nothing more is logged by this process\n")
			if _, err := c.w.Write(note); err == nil {
				c.total += int64(len(note))
			}
		}
		c.dropped++
		// Report success: a log line that isn't written must not fail
		// the caller.
		return len(p), nil
	}
	if c.dropped > 0 {
		note := []byte(fmt.Sprintf("dashboard log: %d lines dropped by the rate limit\n", c.dropped))
		c.dropped = 0
		if _, err := c.w.Write(note); err == nil {
			c.total += int64(len(note))
			c.tokens -= float64(len(note))
		}
	}
	c.tokens -= float64(n)
	c.total += n
	return c.w.Write(p)
}
