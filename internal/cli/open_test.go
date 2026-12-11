package cli

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

func TestOpen(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	var opened []string
	swap(t, &openBrowser, func(_ context.Context, env []string, url string) error {
		opened = append(opened, url)
		return nil
	})
	a, out, errb := e.app()
	if code := a.main([]string{"open"}); code != 0 || out.String() != "http://127.0.0.1:7390/#/s/demo\n" {
		t.Errorf("%d %q %s", code, out, errb)
	}
	if len(opened) != 0 {
		t.Error("browser opened without --browser")
	}
	e.vars["AGENT_DISPLAY_LISTEN"] = "127.0.0.1:7999"
	a, out, _ = e.app()
	if code := a.main([]string{"open", "demo", "--browser"}); code != 0 || out.String() != "http://127.0.0.1:7999/#/s/demo\n" {
		t.Errorf("%d %q", code, out)
	}
	if len(opened) != 1 || opened[0] != "http://127.0.0.1:7999/#/s/demo" {
		t.Errorf("opened %q", opened)
	}
	swap(t, &openBrowser, func(context.Context, []string, string) error { return errors.New("no xdg-open") })
	a, _, _ = e.app()
	if code := a.main([]string{"open", "--browser"}); code != proto.ExitFailure {
		t.Errorf("xdg-open failure: %d", code)
	}
}

func TestOpenToken(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	cfgDir := filepath.Join(e.vars["HOME"], ".config", "agent-display")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[dashboard]\ntoken = true\n"), 0o600)
	a, _, errb := e.app()
	if code := a.main([]string{"open"}); code != proto.ExitFailure || !strings.Contains(errb.String(), "doesn't exist yet") {
		t.Errorf("no token: %d %s", code, errb)
	}
	tok := "abcdefghijklmnopqrstuvwxyz012345"
	os.WriteFile(filepath.Join(cfgDir, "token"), []byte(tok+"\n"), 0o600)
	a, out, errb := e.app()
	if code := a.main([]string{"open"}); code != 0 || out.String() != "http://127.0.0.1:7390/#/s/demo?token="+tok+"\n" {
		t.Errorf("%d %q %s", code, out, errb)
	}
}

func TestOpenBrowserKeepsTokenOutOfArgv(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	cfgDir := filepath.Join(e.vars["HOME"], ".config", "agent-display")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[dashboard]\ntoken = true\n"), 0o600)
	tok := "abcdefghijklmnopqrstuvwxyz012345"
	os.WriteFile(filepath.Join(cfgDir, "token"), []byte(tok+"\n"), 0o600)
	var opened string
	swap(t, &openBrowser, func(_ context.Context, _ []string, url string) error { opened = url; return nil })
	a, out, errb := e.app()
	if code := a.main([]string{"open", "--browser"}); code != 0 || !strings.Contains(out.String(), tok) {
		t.Fatalf("%d %q %q", code, out, errb)
	}
	// xdg-open gets a one-time nonce URL; the nonce is an empty
	// private file the dashboard removes when it sets the cookie.
	u, err := url.Parse(opened)
	if err != nil || strings.Contains(opened, tok) || u.Scheme != "http" || u.Host != "127.0.0.1:7390" || u.Path != "/api/open" || u.Query().Get("to") != "/#/s/demo" {
		t.Fatalf("xdg-open got %q", opened)
	}
	n := u.Query().Get("n")
	fi, err := os.Lstat(filepath.Join(config.NonceDir(e.p.Runtime), n))
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != 0 || !config.ValidNonce(n) {
		t.Fatalf("nonce file: %v %v", fi, err)
	}

	// Without a token the plain URL goes to xdg-open.
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), nil, 0o600)
	a, _, _ = e.app()
	if code := a.main([]string{"open", "--browser"}); code != 0 || opened != "http://127.0.0.1:7390/#/s/demo" {
		t.Errorf("no token: %d %q", code, opened)
	}
}

func TestOpenURL(t *testing.T) {
	e := newTestEnv(t)
	asked := useSession(t, e.session("demo"), nil)
	swap(t, &liveSessions, func(paths.Paths) ([]proto.SessionInfo, error) { return []proto.SessionInfo{e.session("demo")}, nil })
	swap(t, &openBrowser, func(context.Context, []string, string) error {
		t.Error("--url started a browser")
		return nil
	})
	e.vars["AGENT_DISPLAY_LISTEN"] = "127.0.0.1:7999"
	a, out, errb := e.app()
	if code := a.main([]string{"open", "--url"}); code != 0 || out.String() != "http://127.0.0.1:7999/#/\n" || errb.Len() != 0 {
		t.Errorf("grid: %d %q %q", code, out, errb)
	}
	if len(*asked) != 0 {
		t.Errorf("--url without NAME looked a session up: %q", *asked)
	}
	a, out, _ = e.app()
	if code := a.main([]string{"open", "--url", "demo"}); code != 0 || out.String() != "http://127.0.0.1:7999/#/s/demo\n" {
		t.Errorf("deep link: %d %q", code, out)
	}
	a, out, _ = e.app()
	if code := a.main([]string{"-s", "demo", "open", "--url"}); code != 0 || out.String() != "http://127.0.0.1:7999/#/s/demo\n" {
		t.Errorf("-s: %d %q", code, out)
	}
	a, _, errb = e.app()
	if code := a.main([]string{"open", "--url", "--browser"}); code != proto.ExitUsage {
		t.Errorf("--url --browser: %d %s", code, errb)
	}
}

func TestOpenURLNoSession(t *testing.T) {
	e := newTestEnv(t)
	swap(t, &liveSessions, func(paths.Paths) ([]proto.SessionInfo, error) { return nil, nil })
	a, out, errb := e.app()
	if code := a.main([]string{"open", "--url"}); code != proto.ExitNoSession || out.Len() != 0 || !strings.Contains(errb.String(), "no sessions are running") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if strings.Count(strings.TrimSpace(errb.String()), "\n") != 0 {
		t.Errorf("want one line for a notification, got %q", errb)
	}
	useSession(t, proto.SessionInfo{}, &resolve.LookupError{Reason: `no session named "gone"`, Named: true})
	a, out, _ = e.app()
	if code := a.main([]string{"open", "--url", "gone"}); code != proto.ExitNoSession || out.Len() != 0 {
		t.Errorf("named: %d %q", code, out)
	}
}

func TestOpenURLToken(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	swap(t, &liveSessions, func(paths.Paths) ([]proto.SessionInfo, error) { return []proto.SessionInfo{e.session("demo")}, nil })
	cfgDir := filepath.Join(e.vars["HOME"], ".config", "agent-display")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("[dashboard]\ntoken = true\n"), 0o600)
	tok := "abcdefghijklmnopqrstuvwxyz012345"
	os.WriteFile(filepath.Join(cfgDir, "token"), []byte(tok+"\n"), 0o600)
	for _, c := range []struct {
		args []string
		to   string
	}{{[]string{"open", "--url"}, "/"}, {[]string{"open", "--url", "demo"}, "/#/s/demo"}} {
		a, out, errb := e.app()
		if code := a.main(c.args); code != 0 || strings.Contains(out.String(), tok) {
			t.Fatalf("%v: %d %q %q", c.args, code, out, errb)
		}
		u, err := url.Parse(strings.TrimSuffix(out.String(), "\n"))
		if err != nil || u.Host != "127.0.0.1:7390" || u.Path != "/api/open" || u.Query().Get("to") != c.to {
			t.Fatalf("%v: printed %q", c.args, out)
		}
		if _, err := os.Lstat(filepath.Join(config.NonceDir(e.p.Runtime), u.Query().Get("n"))); err != nil {
			t.Errorf("%v: nonce file: %v", c.args, err)
		}
	}
}
