package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// browserWait bounds how long browser waits for a start the session
// reports as still starting.
var browserWait = 90 * time.Second

// cmdBrowser is `browser [--fresh] [--json] [--stop] [-s NAME] [-- FLAGS...] [URL]`.
//
// It asks the session for its managed Chromium (op browser), which the
// session starts with its DevTools protocol behind a tokenized CDP
// endpoint, or reuses, and prints the endpoint's ws:// URL (with
// --json, everything in proto.BrowserReply). A reused browser opens URL
// in a new tab; --fresh and FLAGS only apply to a new browser. --stop
// ends the managed browser (op browser_stop).
func cmdBrowser(a *app, args []string) error {
	f := a.flags("browser", "[--fresh] [--json] [--stop] [-s NAME] [-- FLAGS...] [URL]")
	f.note = "FLAGS are Chromium switches; switches that open a debugging port or change the profile are refused."
	var name string
	var fresh, asJSON, stop bool
	f.session(&name)
	f.BoolVar(&fresh, "fresh", false, "use a throwaway profile, removed when the browser exits, instead of the session name's kept one")
	f.BoolVar(&asJSON, "json", false, "print the endpoint's url, http, port, token, socket and more as JSON")
	f.BoolVar(&stop, "stop", false, "stop the session's managed browser")
	head, tail := args, []string(nil)
	if i := slices.Index(args, "--"); i >= 0 {
		head, tail = args[:i], args[i+1:]
	}
	pos, err := f.parse(head)
	if err != nil {
		return err
	}
	var flags []string
	for _, t := range tail {
		if strings.HasPrefix(t, "-") {
			flags = append(flags, t)
		} else {
			pos = append(pos, t)
		}
	}
	if len(pos) > 1 {
		return usageErrorf("browser: give at most one URL (usage: agent-display browser %s)", f.usage)
	}
	url := ""
	if len(pos) == 1 {
		url = pos[0]
	}
	if stop && (fresh || url != "" || len(flags) > 0) {
		return usageErrorf("browser: --stop takes no URL, flags or --fresh")
	}
	if err := cdp.CheckFlags(flags); err != nil {
		return usageErrorf("browser: %v", err)
	}
	if strings.ContainsAny(url, "\x00\n\r") {
		return usageErrorf("browser: the URL holds control characters")
	}

	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	c, err := a.config()
	if err != nil {
		return err
	}
	sock := p.ControlSock(s.Name)
	if stop {
		var r proto.BrowserStopReply
		if err := proto.Call(a.ctx, sock, proto.Request{Op: proto.OpBrowserStop}, &r); err != nil {
			return fmt.Errorf("browser: session %q: %w", s.Name, err)
		}
		if !r.Stopped {
			fmt.Fprintf(a.stderr, "agent-display: no managed browser was running on session %s\n", s.Name)
		}
		return nil
	}

	req := proto.Request{Op: proto.OpBrowser, Env: callerEnv(s, c.Session.ForwardEnv, a.environ, nil), URL: url, Flags: flags, Fresh: fresh}
	deadline := time.Now().Add(browserWait)
	var r proto.BrowserReply
	for {
		r = proto.BrowserReply{}
		if err := proto.Call(a.ctx, sock, req, &r); err != nil {
			return fmt.Errorf("browser: session %q: %w", s.Name, err)
		}
		if !r.Starting {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("browser: the browser on session %q is still starting after %v; its output is in the session's run logs (agent-display list)", s.Name, browserWait)
		}
	}
	if r.Reused {
		if fresh || len(flags) > 0 {
			fmt.Fprintf(a.stderr, "agent-display: the managed browser on session %s was already running, so --fresh and flags were not applied; run agent-display browser --stop first to start a new one\n", s.Name)
		}
		if url != "" {
			ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
			err := cdp.OpenTab(ctx, cdp.Info{Port: r.Port, Token: r.Token, URL: r.URL, HTTP: r.HTTP, Socket: r.Socket}, url)
			cancel()
			if err != nil {
				return fmt.Errorf("browser: opening %s in the running browser: %w", url, err)
			}
		}
	} else {
		how := "profile " + r.Profile
		if r.Fresh {
			how = "fresh profile"
		}
		pid := ""
		if r.PID != 0 {
			pid = fmt.Sprintf("pid %d, ", r.PID)
		}
		fmt.Fprintf(a.stderr, "agent-display: started %s on session %s (%s%s)\n", browserName(r.Browser), s.Name, pid, how)
	}
	if asJSON {
		return json.NewEncoder(a.stdout).Encode(r)
	}
	_, err = fmt.Fprintln(a.stdout, r.URL)
	return err
}

// browserName is the product name without its version, or "Chromium".
func browserName(product string) string {
	if n, _, _ := strings.Cut(product, "/"); n != "" {
		return n
	}
	return "Chromium"
}
