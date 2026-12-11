package proto

import (
	"errors"
	"fmt"
	"strings"
)

// The managed browser's control ops.
//
//	browser       Env, URL, Flags, Fresh  reply BrowserReply
//	browser_stop  (none)                  reply BrowserStopReply
const (
	OpBrowser     = "browser"
	OpBrowserStop = "browser_stop"
)

// MaxBrowserFlags bounds a browser request's Flags.
const MaxBrowserFlags = 64

// BrowserReply is the reply to browser: the managed browser's CDP
// endpoint (cdp.Info's fields) and how it runs. It carries the token.
type BrowserReply struct {
	// Starting is set when the browser was still starting as the request
	// ran out of time; the rest is empty, and asking again waits for the
	// same start.
	Starting bool `json:"starting,omitempty"`
	// URL is the browser WebSocket endpoint with the token, HTTP the base
	// of the HTTP endpoints, Port the loopback TCP port and Socket the
	// Unix socket ("" when the browser runs where the session can't
	// serve one).
	URL    string `json:"url,omitempty"`
	HTTP   string `json:"http,omitempty"`
	Port   int    `json:"port,omitempty"`
	Token  string `json:"token,omitempty"`
	Socket string `json:"socket,omitempty"`
	// Browser is the product, such as "Chrome/131.0.6778.85".
	Browser string `json:"browser,omitempty"`
	// PID is the browser process on this machine, 0 when the display runs
	// it (Docker).
	PID int `json:"pid,omitempty"`
	// Profile is the user data directory; Fresh says it is a throwaway
	// one, removed when the browser exits.
	Profile string `json:"profile,omitempty"`
	Fresh   bool   `json:"fresh,omitempty"`
	// Log is the file the browser's output goes to.
	Log string `json:"log,omitempty"`
	// Reused is set when the browser was already running (or starting)
	// for an earlier request; this request's URL, Flags and Fresh were
	// not applied.
	Reused bool `json:"reused,omitempty"`
}

// BrowserStopReply is the reply to browser_stop.
type BrowserStopReply struct {
	// Stopped is false when no managed browser was running.
	Stopped bool `json:"stopped"`
}

// validateBrowser checks a browser request.
func (r Request) validateBrowser() error {
	if strings.HasPrefix(r.URL, "-") || strings.ContainsAny(r.URL, "\x00\n\r") {
		return errors.New("url must not start with - or hold control characters")
	}
	if len(r.Flags) > MaxBrowserFlags {
		return fmt.Errorf("at most %d browser flags", MaxBrowserFlags)
	}
	for _, f := range r.Flags {
		if !strings.HasPrefix(f, "-") || strings.ContainsRune(f, 0) {
			return fmt.Errorf("browser flag %q does not start with -", f)
		}
	}
	for _, e := range r.Env {
		if k, _, ok := strings.Cut(e, "="); !ok || k == "" {
			return fmt.Errorf("env entry %q is not KEY=value", e)
		}
	}
	return nil
}
