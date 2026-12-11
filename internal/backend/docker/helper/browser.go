package helper

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"golang.org/x/sys/unix"
)

// Chromium is the browser the container's image has.
const Chromium = "/usr/bin/chromium"

// browserState is the display's managed browser: Chromium with its
// DevTools pipe and the CDP proxy serving it on 127.0.0.1. docker exec
// can't pass the pipe's file descriptors, so the helper, not the
// session, starts Chromium.
type browserState struct {
	mu    sync.Mutex
	cmd   *exec.Cmd
	proxy *cdp.Proxy
	l     net.Listener
	ep    *Endpoint
	// fresh is a throwaway profile to remove when the browser ends.
	fresh string
	// exited is closed when the browser process has been waited for.
	exited chan struct{}
}

// start starts the browser, or returns the running one's endpoint.
func (b *browserState) start(ctx context.Context, s *supervisor, r BrowserRequest) (*Endpoint, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ep != nil {
		select {
		case <-b.exited:
			b.cleanupLocked()
		default:
			return b.ep, nil
		}
	}
	if r.Port < 1 || r.Port > 65535 {
		return nil, fmt.Errorf("bad CDP port %d", r.Port)
	}
	profile := r.Profile
	fresh := ""
	if r.Fresh {
		d, err := os.MkdirTemp(s.dir, "profile-")
		if err != nil {
			return nil, err
		}
		profile, fresh = d, d
	} else {
		if !filepath.IsAbs(profile) {
			return nil, fmt.Errorf("browser profile %q is not absolute", profile)
		}
		if err := os.MkdirAll(profile, 0o700); err != nil {
			return nil, fmt.Errorf("the browser profile: %w", err)
		}
	}
	fail := func(err error) (*Endpoint, error) {
		if fresh != "" {
			os.RemoveAll(fresh)
		}
		return nil, err
	}
	env := append(append([]string(nil), r.Env...), EnvRunKey+"="+s.cfg.Key)
	br, err := cdp.NewBrowser(cdp.BrowserOptions{Path: Chromium, ProfileDir: profile, Flags: r.Flags, URL: r.URL, Env: env})
	if err != nil {
		return fail(err)
	}
	br.Cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	br.Cmd.Stdout, br.Cmd.Stderr = s.cmd.stderr, s.cmd.stderr
	br.Cmd.Dir = "/"
	l, err := cdp.ListenLoopback(r.Port)
	if err != nil {
		br.Close()
		return fail(fmt.Errorf("the CDP port: %w", err))
	}
	proxy, err := cdp.NewProxy(cdp.Options{Token: r.Token, Log: slog.New(slog.NewTextHandler(s.cmd.stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	if err != nil {
		l.Close()
		br.Close()
		return fail(err)
	}
	if err := br.Start(); err != nil {
		l.Close()
		return fail(fmt.Errorf("starting Chromium: %w", err))
	}
	exited := make(chan struct{})
	go func() {
		br.Cmd.Wait()
		close(exited)
	}()
	go proxy.Serve(l)
	rd, wr := br.Pipe()
	if _, err := proxy.Attach(ctx, rd, wr); err != nil {
		unix.Kill(-br.Cmd.Process.Pid, unix.SIGKILL)
		<-exited
		proxy.Close()
		l.Close()
		return fail(err)
	}
	info := cdp.NewInfo(proxy.Token(), l.Addr(), "")
	b.cmd, b.proxy, b.l, b.fresh, b.exited = br.Cmd, proxy, l, fresh, exited
	b.ep = &Endpoint{URL: info.URL, HTTP: info.HTTP, Port: info.Port}
	if !r.Fresh {
		// Links from the desktop open in this browser's profile, so they
		// reach it.
		if err := updateOpenProfile(s.cfg.Key, profile); err != nil {
			s.log.Warn("updating the link settings", "err", err)
		}
	}
	return b.ep, nil
}

// stop ends the browser and its proxy, if running.
func (b *browserState) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd == nil {
		return
	}
	unix.Kill(-b.cmd.Process.Pid, unix.SIGTERM)
	select {
	case <-b.exited:
	case <-afterGrace():
		unix.Kill(-b.cmd.Process.Pid, unix.SIGKILL)
		<-b.exited
	}
	b.cleanupLocked()
}

func (b *browserState) cleanupLocked() {
	if b.proxy != nil {
		b.proxy.Close()
	}
	if b.l != nil {
		b.l.Close()
	}
	if b.fresh != "" {
		os.RemoveAll(b.fresh)
	}
	b.cmd, b.proxy, b.l, b.ep, b.fresh = nil, nil, nil, nil, ""
}

// afterGrace is when a browser that got SIGTERM is killed.
func afterGrace() <-chan time.Time { return time.After(runGrace) }
