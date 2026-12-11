// This file is the managed browser: the Chromium `agent-display browser`
// starts on the desktop with its DevTools protocol behind a tokenized
// CDP proxy, which the session owns and ends at teardown.

package session

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"golang.org/x/sys/unix"
)

const (
	// cdpPorts is how many ports from session.cdp_base plus the display
	// number the browser op tries before it gives up.
	cdpPorts = 100
	// browserAttachTimeout bounds the browser's answer on its pipe.
	browserAttachTimeout = 30 * time.Second
	// browserReplyMargin is kept from the request's deadline for the
	// reply when the start is still running.
	browserReplyMargin = time.Second
	// browserStopGrace is how long the browser gets after SIGTERM.
	browserStopGrace = 5 * time.Second
	// freeProfilePrefix names `browser --fresh` profiles in the session
	// directory.
	freeProfilePrefix = "browser-fresh-"
)

// browserState is the managed browser's slot in the server, guarded by
// s.mu. cur is the start in flight or done; it is cleared when the start
// fails, the browser exits or it is stopped.
type browserState struct {
	cur *browserStart
	// exited is the last browser's managedBrowser.exited. A new start
	// waits for it, so the last one's cleanup can't remove the new one's
	// cdp.json and cdp.sock.
	exited chan struct{}
}

// browserStart is one start of the managed browser.
type browserStart struct {
	// req holds the URL, Flags and Fresh the start was asked for.
	req  proto.Request
	done chan struct{}
	// b and err are set before done closes.
	b   *managedBrowser
	err error
}

// finished reports whether the start is over.
func (st *browserStart) finished() bool {
	select {
	case <-st.done:
		return true
	default:
		return false
	}
}

// sameAsks reports whether req asks for what the start was asked for, so
// a retry by the caller that started it doesn't count as reused.
func (st *browserStart) sameAsks(req proto.Request) bool {
	return st.req.URL == req.URL && st.req.Fresh == req.Fresh && slices.Equal(st.req.Flags, req.Flags)
}

// managedBrowser is a running managed browser.
type managedBrowser struct {
	reply proto.BrowserReply
	// host is set when the display runs the browser (backend.BrowserHost);
	// the rest is unset then.
	host bool
	// proxy serves the browser's pipe; cmd is the browser process.
	proxy *cdp.Proxy
	cmd   *exec.Cmd
	entry *runEntry
	// exited closes once the browser has exited and its files are gone.
	exited chan struct{}
}

// browserOp is the browser op: it starts the managed browser, or joins
// the start in flight, or returns the running one, and replies with its
// endpoint. A start takes a few seconds; when it takes longer than the
// request allows, the reply says Starting and the start goes on.
func (s *server) browserOp(ctx context.Context, req proto.Request) (any, error) {
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		return nil, errStopping
	}
	st := s.br.cur
	if st != nil && st.finished() && st.err == nil && st.b.host {
		// The display knows whether its browser still runs: ask it again.
		st = nil
	}
	created := st == nil
	if created {
		st = &browserStart{req: req, done: make(chan struct{})}
		s.br.cur = st
	}
	s.mu.Unlock()
	if created {
		go s.runBrowserStart(st)
	}
	wait := 2 * browserAttachTimeout
	if d, ok := ctx.Deadline(); ok {
		wait = time.Until(d) - browserReplyMargin
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-st.done:
	case <-t.C:
		return proto.BrowserReply{Starting: true}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if st.err != nil {
		return nil, st.err
	}
	r := st.b.reply
	r.Reused = !created && !st.sameAsks(req) || st.b.reply.Reused
	return r, nil
}

// runBrowserStart runs st and records the result.
func (s *server) runBrowserStart(st *browserStart) {
	b, err := s.startBrowser(st)
	s.mu.Lock()
	st.b, st.err = b, err
	if err != nil && s.br.cur == st {
		s.br.cur = nil
	}
	s.mu.Unlock()
	close(st.done)
	if err != nil {
		s.log.Warn("the managed browser did not start", "err", err)
	}
}

// browserURL returns the running managed browser's WebSocket endpoint,
// or "".
func (s *server) browserURL() string {
	s.mu.Lock()
	st := s.br.cur
	s.mu.Unlock()
	if st == nil || !st.finished() || st.err != nil {
		return ""
	}
	return st.b.reply.URL
}

// startBrowser starts the managed browser for st.req: through the
// display when it is a backend.BrowserHost, else as a program of the
// session with the CDP proxy served from this process.
func (s *server) startBrowser(st *browserStart) (*managedBrowser, error) {
	req := st.req
	if err := cdp.CheckFlags(req.Flags); err != nil {
		return nil, &proto.RemoteError{Code: proto.CodeBadRequest, Message: err.Error()}
	}
	p := s.o.Paths
	env := s.runEnv(req.Env)
	base := s.o.Config.Session.CDPBase + s.disp.Info().Number
	profile := p.ManagedProfile(s.name)
	if bh, ok := s.disp.(backend.BrowserHost); ok {
		return s.startHostBrowser(bh, req, env, base, profile)
	}

	bin, err := findBrowser(s.o.Config.Session.CDPBrowser, env)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	last := s.br.exited
	s.mu.Unlock()
	if last != nil {
		select {
		case <-last:
		case <-time.After(browserStopGrace + 2*time.Second):
			return nil, errors.New("the last managed browser is still exiting; try again in a moment")
		}
	}
	if req.Fresh {
		if profile, err = os.MkdirTemp(p.SessionDir(s.name), freeProfilePrefix); err != nil {
			return nil, fmt.Errorf("creating a fresh browser profile: %w", err)
		}
	} else if err := privateDir(profile); err != nil {
		return nil, fmt.Errorf("browser profile %s: %w", profile, err)
	}
	removeFresh := func() {
		if req.Fresh {
			os.RemoveAll(profile)
		}
	}
	b, err := cdp.NewBrowser(cdp.BrowserOptions{Path: bin, ProfileDir: profile, Flags: req.Flags, URL: req.URL, Env: env})
	if err != nil {
		removeFresh()
		return nil, &proto.RemoteError{Code: proto.CodeBadRequest, Message: err.Error()}
	}
	b.Cmd.Dir = profile
	proxy, err := cdp.NewProxy(cdp.Options{Log: s.log})
	if err != nil {
		b.Close()
		removeFresh()
		return nil, err
	}
	tcp, err := cdp.ListenFirstFree(base, cdpPorts)
	if err != nil {
		b.Close()
		removeFresh()
		return nil, fmt.Errorf("the browser's CDP port: %w", err)
	}
	if ul, err := cdp.UIDListener(tcp, os.Getuid(), s.log); err == nil {
		tcp = ul
	}
	sockPath := p.CDPSock(s.name)
	var sock net.Listener
	if err := paths.CheckSocketPath(sockPath); err == nil {
		if sock, err = cdp.ListenUnix(sockPath); err != nil {
			s.log.Warn("the browser's CDP socket", "err", err)
			sockPath = ""
		}
	} else {
		s.log.Warn("the browser's CDP socket", "err", err)
		sockPath = ""
	}
	closeListeners := func() {
		tcp.Close()
		if sock != nil {
			sock.Close()
			os.Remove(sockPath)
		}
	}

	m := &managedBrowser{proxy: proxy, exited: make(chan struct{})}
	s.mu.Lock()
	s.br.exited = m.exited
	s.mu.Unlock()
	onExit := func() {
		proxy.Close()
		closeListeners()
		os.Remove(p.CDPInfo(s.name))
		removeFresh()
		s.mu.Lock()
		if s.br.cur == st {
			s.br.cur = nil
		}
		s.mu.Unlock()
		s.log.Info("the managed browser exited")
		close(m.exited)
	}
	started := false
	start := func(*exec.Cmd) error {
		started = true
		return b.StartWith(proc.StartLocked)
	}
	shown := append([]string{filepath.Base(bin)}, b.Cmd.Args[1:]...)
	e, err := s.startDetached(shown, profile, b.Cmd, nil, start, onExit)
	if err != nil {
		if !started {
			b.Close()
		}
		proxy.Close()
		closeListeners()
		removeFresh()
		close(m.exited)
		return nil, err
	}
	m.cmd, m.entry = b.Cmd, e
	r, w := b.Pipe()
	actx, cancel := context.WithTimeout(s.life, browserAttachTimeout)
	a, err := proxy.Attach(actx, r, w)
	cancel()
	if err != nil {
		b.Cmd.Process.Kill()
		return nil, fmt.Errorf("%w; the browser's output is in %s", err, e.info.Log)
	}
	go proxy.Serve(tcp)
	if sock != nil {
		go proxy.Serve(sock)
	}
	info := proxy.Info(tcp.Addr(), sockPath)
	if err := cdp.WriteInfo(p.CDPInfo(s.name), info); err != nil {
		b.Cmd.Process.Kill()
		return nil, fmt.Errorf("writing %s: %w", p.CDPInfo(s.name), err)
	}
	m.reply = proto.BrowserReply{URL: info.URL, HTTP: info.HTTP, Port: info.Port, Token: info.Token, Socket: info.Socket,
		Browser: a.Browser(), PID: e.info.PID, Profile: profile, Fresh: req.Fresh, Log: e.info.Log}
	s.log.Info("the managed browser is ready", "pid", e.info.PID, "browser", a.Browser(), "port", info.Port, "profile", profile)
	return m, nil
}

// startHostBrowser starts the browser through the display. Its port is
// the first free one on this machine from base; the display's programs
// share this machine's loopback.
func (s *server) startHostBrowser(bh backend.BrowserHost, req proto.Request, env []string, base int, profile string) (*managedBrowser, error) {
	l, err := cdp.ListenFirstFree(base, cdpPorts)
	if err != nil {
		return nil, fmt.Errorf("the browser's CDP port: %w", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	token := cdp.NewToken()
	ctx, cancel := context.WithTimeout(s.life, browserAttachTimeout)
	defer cancel()
	ep, err := bh.StartBrowser(ctx, backend.BrowserOptions{Profile: profile, Fresh: req.Fresh, URL: req.URL, Flags: req.Flags,
		Port: port, Token: token, Env: env})
	if err != nil {
		return nil, err
	}
	reused := !strings.Contains(ep.URL, "/"+token+"/")
	if reused {
		token = urlToken(ep.HTTP)
	}
	info := cdp.Info{Port: ep.Port, Token: token, URL: ep.URL, HTTP: ep.HTTP}
	if err := cdp.WriteInfo(s.o.Paths.CDPInfo(s.name), info); err != nil {
		return nil, fmt.Errorf("writing %s: %w", s.o.Paths.CDPInfo(s.name), err)
	}
	exited := make(chan struct{})
	close(exited)
	return &managedBrowser{host: true, exited: exited, reply: proto.BrowserReply{URL: ep.URL, HTTP: ep.HTTP, Port: ep.Port, Token: token,
		Profile: profile, Fresh: req.Fresh, Reused: reused}}, nil
}

// urlToken returns the first path element of an http://host:port/<token>
// URL.
func urlToken(u string) string {
	_, rest, _ := strings.Cut(strings.TrimPrefix(u, "http://"), "/")
	tok, _, _ := strings.Cut(rest, "/")
	return tok
}

// browserStopOp is the browser_stop op: it ends the managed browser and
// replies once it has exited.
func (s *server) browserStopOp(ctx context.Context) (any, error) {
	s.mu.Lock()
	st := s.br.cur
	s.mu.Unlock()
	if st == nil {
		return proto.BrowserStopReply{}, nil
	}
	select {
	case <-st.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if st.err != nil {
		return proto.BrowserStopReply{}, nil
	}
	if err := s.stopBrowser(ctx, st); err != nil {
		return nil, err
	}
	return proto.BrowserStopReply{Stopped: true}, nil
}

// stopBrowser ends st's browser: SIGTERM, then SIGKILL to its process
// group after browserStopGrace.
func (s *server) stopBrowser(ctx context.Context, st *browserStart) error {
	b := st.b
	if b.host {
		err := s.disp.(backend.BrowserHost).StopBrowser(ctx)
		os.Remove(s.o.Paths.CDPInfo(s.name))
		s.mu.Lock()
		if s.br.cur == st {
			s.br.cur = nil
		}
		s.mu.Unlock()
		return err
	}
	b.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-b.exited:
		return nil
	case <-time.After(browserStopGrace):
	case <-ctx.Done():
	}
	s.mu.Lock()
	if !b.entry.ended() {
		unix.Kill(-b.entry.id.PID, syscall.SIGKILL)
	}
	s.mu.Unlock()
	select {
	case <-b.exited:
		return nil
	case <-time.After(2 * time.Second):
		return errors.New("the browser did not exit after SIGKILL")
	}
}

// stopHostBrowser ends a browser the display runs, at teardown. One the
// session runs itself is ended with the other programs.
func (s *server) stopHostBrowser() {
	s.mu.Lock()
	st := s.br.cur
	s.mu.Unlock()
	if st == nil || !st.finished() || st.err != nil || !st.b.host {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), browserStopGrace)
	defer cancel()
	if err := s.stopBrowser(ctx, st); err != nil {
		s.log.Warn("stopping the managed browser", "err", err)
	}
}

// findBrowser returns the managed browser's executable: configured (a
// path, or a name looked up in env's PATH), else the first of
// config.CDPBrowsers on env's PATH, else the newest Chromium Playwright
// installed under $HOME/.cache/ms-playwright.
func findBrowser(configured string, env []string) (string, error) {
	path, _ := sessenv.Get(env, "PATH")
	if configured != "" {
		bin, err := sessenv.LookPath(configured, env, "/")
		if err != nil {
			return "", fmt.Errorf("session.cdp_browser: %w", err)
		}
		return bin, nil
	}
	for _, name := range config.CDPBrowsers {
		if bin, err := sessenv.LookPath(name, env, "/"); err == nil {
			return bin, nil
		}
	}
	if home, _ := sessenv.Get(env, "HOME"); home != "" {
		if bin := playwrightChromium(filepath.Join(home, ".cache", "ms-playwright")); bin != "" {
			return bin, nil
		}
	}
	return "", fmt.Errorf("no Chromium found: looked for %s in PATH (%s) and for Playwright's chromium in ~/.cache/ms-playwright; install Chromium or set session.cdp_browser",
		strings.Join(config.CDPBrowsers, ", "), path)
}

// playwrightChromium returns the chrome binary of the newest
// chromium-<revision> Playwright installed in dir, or "".
func playwrightChromium(dir string) string {
	var found []string
	for _, pat := range []string{"chromium-*/chrome-linux/chrome", "chromium-*/chrome-linux64/chrome"} {
		m, _ := filepath.Glob(filepath.Join(dir, pat))
		found = append(found, m...)
	}
	sort.Slice(found, func(i, j int) bool { return revision(found[i]) > revision(found[j]) })
	for _, f := range found {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return f
		}
	}
	return ""
}

// revision is the number in a .../chromium-<n>/... path, or -1.
func revision(p string) int {
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		if v, ok := strings.CutPrefix(part, "chromium-"); ok {
			n := 0
			for _, c := range v {
				if c < '0' || c > '9' {
					return -1
				}
				n = n*10 + int(c-'0')
			}
			return n
		}
	}
	return -1
}

// privateDir creates dir and its parents 0700 if missing and checks it is
// a directory, not a link to one.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return &fs.PathError{Op: "open", Path: dir, Err: errors.New("not a directory")}
	}
	return nil
}
