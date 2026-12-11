package dashboard

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// The log writer keeps to its budget and says when it dropped lines.
func TestCappedWriter(t *testing.T) {
	var buf bytes.Buffer
	now := time.Now()
	c := newCappedWriter(&buf)
	c.now = func() time.Time { return now }
	c.burst, c.perHour, c.lifetime = 1000, 1000, 5000
	c.tokens = 1000
	line := []byte(strings.Repeat("x", 99) + "\n")
	for range 100 {
		if n, err := c.Write(line); n != len(line) || err != nil {
			t.Fatalf("write: %d %v", n, err)
		}
	}
	if buf.Len() != 1000 {
		t.Errorf("wrote %d bytes in the burst, want 1000", buf.Len())
	}
	now = now.Add(30 * time.Minute)
	c.Write(line)
	if !strings.Contains(buf.String(), "90 lines dropped") {
		t.Errorf("no drop note: %q", buf.String()[1000:])
	}
	// The lifetime cap.
	for range 100 {
		now = now.Add(time.Hour)
		c.Write(line)
	}
	if buf.Len() > 5200 || !strings.Contains(buf.String(), "log limit reached") {
		t.Errorf("lifetime cap: %d bytes", buf.Len())
	}
}

// Warnings and errors are written past the general budget and its
// lifetime limit, within a budget of their own.
func TestCappedWriterUrgent(t *testing.T) {
	var buf bytes.Buffer
	now := time.Now()
	c := newCappedWriter(&buf)
	c.now = func() time.Time { return now }
	c.burst, c.perHour, c.lifetime, c.tokens = 1000, 1000, 1000, 1000
	c.urgentBurst, c.urgentPerHour, c.urgent = 500, 100, 500
	info := []byte("time=2026-01-01T00:00:00.000Z level=INFO msg=" + strings.Repeat("x", 53) + "\n")
	warn := []byte("time=2026-01-01T00:00:00.000Z level=WARN msg=" + strings.Repeat("y", 53) + "\n")
	errl := []byte("time=2026-01-01T00:00:00.000Z level=ERROR msg=" + strings.Repeat("z", 52) + "\n")
	for range 20 {
		c.Write(info)
	}
	if !strings.Contains(buf.String(), "log limit reached") {
		t.Fatal("lifetime limit not reached")
	}
	before := buf.Len()
	for range 3 {
		c.Write(warn)
		c.Write(errl)
	}
	// 500 bytes of budget: five lines of 99.
	if got := buf.Len() - before; got != 5*len(warn) {
		t.Errorf("wrote %d bytes of warnings and errors, want %d", got, 5*len(warn))
	}
	now = now.Add(time.Hour)
	before = buf.Len()
	c.Write(warn)
	c.Write(info)
	if got := buf.Len() - before; got != len(warn) {
		t.Errorf("after an hour wrote %d bytes, want the one warning", got)
	}
}
