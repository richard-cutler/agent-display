package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

func TestCallerEnv(t *testing.T) {
	environ := []string{"PATH=/usr/bin", "HOME=/home/u", "LANG=de_DE.UTF-8", "TERM=xterm", "SECRET=x", "KEEP=1"}
	x11 := proto.SessionInfo{Backend: proto.BackendX11}
	docker := proto.SessionInfo{Backend: proto.BackendDocker}
	forward := []string{"LANG", "TZ", "TERM"}
	sets := envFlags{"FOO=bar", "KEEP", "SECRET", "LANG=C", "NOPE"}

	got := callerEnv(x11, forward, environ, nil)
	if !slices.Equal(got, environ) {
		t.Errorf("x11 without -e: %q", got)
	}
	got = callerEnv(x11, forward, environ, envFlags{"FOO=bar", "LANG=C", "HOME"})
	for k, v := range map[string]string{"FOO": "bar", "LANG": "C", "HOME": "/home/u", "SECRET": "x"} {
		if g, _ := sessenv.Get(got, k); g != v {
			t.Errorf("x11 %s=%q, want %q", k, g, v)
		}
	}
	got = callerEnv(docker, forward, environ, sets)
	want := []string{"TERM=xterm", "FOO=bar", "KEEP=1", "SECRET=x", "LANG=C"}
	if !slices.Equal(got, want) {
		t.Errorf("docker: %q, want %q", got, want)
	}
	// A bare -e for a variable the caller doesn't have removes it.
	got = callerEnv(docker, forward, []string{"LANG=C"}, envFlags{"LANG=x", "LANG"})
	if !slices.Equal(got, []string{"LANG=C"}) {
		t.Errorf("bare -e after a set: %q", got)
	}
	got = callerEnv(x11, nil, environ, envFlags{"NOPE", "KEEP"})
	if _, ok := sessenv.Get(got, "NOPE"); ok || len(got) != len(environ) {
		t.Errorf("bare -e of an unset variable: %q", got)
	}
	got = callerEnv(docker, nil, environ, envFlags{"HOME"})
	if !slices.Equal(got, []string{"HOME=/home/u"}) {
		t.Errorf("docker, empty forward_env: %q", got)
	}
}

func TestEnvFlagUsage(t *testing.T) {
	e := newTestEnv(t)
	for _, args := range [][]string{
		{"exec"},
		{"exec", "--"},
		{"exec", "-e", "1X=2", "--", "true"},
		{"exec", "-e", "=x", "--", "true"},
		{"exec", "-e", "A-B", "--", "true"},
		{"run", "-e", "", "--", "true"},
		{"shell", "-e", "X Y"},
		{"shell", "--", ""},
	} {
		a, _, errb := e.app()
		if code := a.main(args); code != proto.ExitUsage {
			t.Errorf("%q: exit %d, want 2 (%s)", args, code, errb)
		}
	}
}

// exec registers, then execs CMD resolved in the session's PATH with
// its own name as argv[0], the session's variables and the -e ones.
func TestExecRegistersThenExecs(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	prog := writeExec(t, bin, "script", "#!/bin/sh\n", 0o755)
	e.vars["PATH"] = bin
	e.vars["FROM_CALLER"] = "c"
	e.vars["DROPPED"] = "d"
	useSession(t, e.session("demo"), nil)
	fake := e.serve(t, "demo", okHandler)
	var dirs []string
	swap(t, &chdir, func(d string) error { dirs = append(dirs, d); return nil })
	var gotPath string
	var gotArgv, gotEnv []string
	swap(t, &execve, func(path string, argv, env []string) error {
		gotPath, gotArgv, gotEnv = path, argv, env
		return syscall.EACCES
	})
	a, _, errb := e.app()
	code := a.main([]string{"exec", "-s", "demo", "--cwd", bin, "-e", "SET=1", "-e", "DROPPED=x", "-e", "DISPLAY=:0", "--", "script", "-x"})
	if code != proto.ExitNotExecutable || !strings.HasPrefix(strings.TrimPrefix(errb.String(), "agent-display: "), "exec: ") {
		t.Errorf("exit %d, want 126 from the faked EACCES, with an exec: error (%s)", code, errb)
	}
	reqs := fake.requests()
	if len(reqs) != 1 || reqs[0].Op != proto.OpRegister || !slices.Equal(reqs[0].Argv, []string{"script", "-x"}) || reqs[0].Cwd != bin {
		t.Fatalf("requests %+v", reqs)
	}
	if gotPath != prog || !slices.Equal(gotArgv, []string{"script", "-x"}) || !slices.Equal(dirs, []string{bin}) {
		t.Errorf("exec %q %q in %q", gotPath, gotArgv, dirs)
	}
	for k, v := range map[string]string{"SET": "1", "DROPPED": "x", "FROM_CALLER": "c", "DISPLAY": ":101", "AGENT_DISPLAY_SESSION": "demo"} {
		if got, _ := sessenv.Get(gotEnv, k); got != v {
			t.Errorf("%s=%q, want %q", k, got, v)
		}
	}
	a, _, errb = e.app()
	if code := a.main([]string{"exec", "--", "no-such-program"}); code != proto.ExitNotFound {
		t.Errorf("missing program: exit %d, want 127 (%s)", code, errb)
	}
}

// launch.Command for x11 returns the command as given, with the
// environment and directory.
func TestLaunchX11(t *testing.T) {
	argv := []string{"/usr/bin/xterm", "-e", "top"}
	lc, err := launch.Command(proto.SessionInfo{Backend: proto.BackendX11}, argv, []string{"A=1"}, "/tmp", []string{"HOST=1"}, launch.Options{Stdin: true, TTY: true})
	if err != nil || lc.Path != argv[0] || !slices.Equal(lc.Args, argv) || !slices.Equal(lc.Env, []string{"A=1"}) || lc.Dir != "/tmp" {
		t.Errorf("%+v %v", lc, err)
	}
	lc.Args[0] = "xterm"
	if argv[0] != "/usr/bin/xterm" {
		t.Error("launch.Command shares argv with its result")
	}
	if _, err := launch.Command(proto.SessionInfo{Backend: "wayland"}, argv, nil, "/", nil, launch.Options{}); err == nil {
		t.Error("an unknown backend was accepted")
	}
	if !launch.Local(proto.SessionInfo{}) || launch.Local(proto.SessionInfo{Backend: proto.BackendDocker}) {
		t.Error("launch.Local")
	}
}

// shell needs a terminal unless it is given a command; it runs the
// caller's $SHELL, falling back to bash, then sh.
func TestShell(t *testing.T) {
	e := newTestEnv(t)
	bin := filepath.Join(e.root, "bin")
	os.Mkdir(bin, 0o755)
	writeExec(t, bin, "bash", "#!/bin/sh\n", 0o755)
	writeExec(t, bin, "fish", "#!/bin/sh\n", 0o755)
	e.vars["PATH"] = bin
	useSession(t, e.session("demo"), nil)
	e.serve(t, "demo", okHandler)
	swap(t, &chdir, func(string) error { return nil })
	var gotArgv []string
	swap(t, &execve, func(path string, argv, env []string) error {
		gotArgv = append([]string{path}, argv...)
		return syscall.EACCES
	})
	a, _, errb := e.app()
	if code := a.main([]string{"shell"}); code != proto.ExitUsage || !strings.Contains(errb.String(), "exec -- CMD") {
		t.Errorf("no terminal: exit %d (%s)", code, errb)
	}
	if gotArgv != nil {
		t.Error("shell ran without a terminal")
	}
	a, _, _ = e.app()
	a.main([]string{"shell", "--", "fish", "-c", "echo hi"})
	if !slices.Equal(gotArgv, []string{filepath.Join(bin, "fish"), "fish", "-c", "echo hi"}) {
		t.Errorf("shell -- CMD ran %q", gotArgv)
	}

	swap(t, &terminal, func(io.Reader) bool { return true })
	for _, c := range []struct{ shell, want string }{{"/bin/nope", "bash"}, {"fish", "fish"}, {"", "bash"}} {
		e.vars["SHELL"] = c.shell
		gotArgv = nil
		a, _, errb = e.app()
		a.main([]string{"shell"})
		if !slices.Equal(gotArgv, []string{filepath.Join(bin, c.want), c.want}) {
			t.Errorf("SHELL=%q: ran %q (%s)", c.shell, gotArgv, errb)
		}
	}
}

// browserReplies serves browser requests from a list of replies, the
// last one repeated, and records the requests.
func browserReplies(t *testing.T, e *testEnv, replies ...any) *fakeSession {
	t.Helper()
	var mu sync.Mutex
	return e.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		r := replies[0]
		if len(replies) > 1 {
			replies = replies[1:]
		}
		if err, ok := r.(error); ok {
			return nil, err
		}
		return r, nil
	})
}

func TestBrowserCommand(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	for _, args := range [][]string{
		{"browser", "https://a", "https://b"},
		{"browser", "--stop", "https://a"},
		{"browser", "--stop", "--fresh"},
		{"browser", "--", "--remote-debugging-port=9222"},
		{"browser", "--", "--user-data-dir=/x", "https://a"},
		{"browser", "--bogus"},
	} {
		a, _, errb := e.app()
		if code := a.main(args); code != proto.ExitUsage {
			t.Errorf("%q: exit %d, want 2 (%s)", args, code, errb)
		}
	}

	started := proto.BrowserReply{URL: "ws://127.0.0.1:9323/" + strings.Repeat("a", 32) + "/devtools/browser", Port: 9323, Token: strings.Repeat("a", 32),
		Browser: "Chrome/131.0", PID: 77, Profile: "/state/_profiles/demo", Log: "/state/demo/1.log"}
	fake := browserReplies(t, e, proto.BrowserReply{Starting: true}, started)
	a, out, errb := e.app()
	if code := a.main([]string{"browser", "--fresh", "https://example.org", "--", "--lang=de", "--incognito"}); code != 0 {
		t.Fatalf("exit %d (%s)", code, errb)
	}
	if out.String() != started.URL+"\n" || !strings.Contains(errb.String(), "started Chrome on session demo (pid 77") {
		t.Errorf("stdout %q stderr %q", out, errb)
	}
	reqs := fake.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests; a starting reply must be asked again", len(reqs))
	}
	r := reqs[1]
	if r.Op != proto.OpBrowser || r.URL != "https://example.org" || !slices.Equal(r.Flags, []string{"--lang=de", "--incognito"}) || !r.Fresh || !slices.Contains(r.Env, "PATH=/usr/bin:/bin") {
		t.Errorf("request %+v", r)
	}

	a, out, _ = e.app()
	if code := a.main([]string{"browser", "--json"}); code != 0 {
		t.Fatal(code)
	}
	var got proto.BrowserReply
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got != started {
		t.Errorf("json %s: %v", out, err)
	}
}

func TestBrowserReusedAndStop(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	info, opened := fakeCDP(t)
	reused := proto.BrowserReply{URL: info.URL, HTTP: info.HTTP, Port: info.Port, Token: info.Token, Reused: true}
	browserReplies(t, e, reused)
	a, out, errb := e.app()
	if code := a.main([]string{"browser", "--fresh", "https://example.org/x"}); code != 0 {
		t.Fatalf("exit %d (%s)", code, errb)
	}
	if out.String() != info.URL+"\n" || !strings.Contains(errb.String(), "--fresh and flags were not applied") || strings.Contains(errb.String(), "started") {
		t.Errorf("stdout %q stderr %q", out, errb)
	}
	if got := opened(); !slices.Equal(got, []string{"https://example.org/x"}) {
		t.Errorf("tabs opened %q", got)
	}

	e2 := newTestEnv(t)
	useSession(t, e2.session("demo"), nil)
	f := e2.serve(t, "demo", func(context.Context, proto.Request) (any, error) { return proto.BrowserStopReply{}, nil })
	a, _, errb = e2.app()
	if code := a.main([]string{"browser", "--stop"}); code != 0 || !strings.Contains(errb.String(), "no managed browser") {
		t.Errorf("stop: exit %d (%s)", code, errb)
	}
	if r := f.requests(); len(r) != 1 || r[0].Op != proto.OpBrowserStop {
		t.Errorf("requests %+v", r)
	}
}

// open-url hands links to the managed browser while it runs.
func TestOpenURLManagedBrowser(t *testing.T) {
	e := newTestEnv(t)
	e.vars[sessenv.EnvSession] = "demo"
	useSession(t, e.session("demo"), nil)
	fake := e.serve(t, "demo", okHandler)
	info, opened := fakeCDP(t)
	if err := cdp.WriteInfo(e.p.CDPInfo("demo"), info); err != nil {
		t.Fatal(err)
	}
	a, _, errb := e.app()
	if code := a.main([]string{"open-url", "--as", "xdg-open", "--session-id", "4242-99", "--", "https://example.org/a"}); code != 0 {
		t.Fatalf("exit %d (%s)", code, errb)
	}
	if got := opened(); !slices.Equal(got, []string{"https://example.org/a"}) || !strings.Contains(errb.String(), "managed browser") {
		t.Errorf("opened %q (%s)", got, errb)
	}
	if n := len(fake.requests()); n != 0 {
		t.Errorf("%d requests to the session; no other browser should start", n)
	}
}

// fakeCDP serves an in-process stand-in for Chromium's pipe behind a
// real cdp.Proxy on loopback, and returns its endpoint and a function
// listing the URLs of Target.createTarget calls.
func fakeCDP(t *testing.T) (cdp.Info, func() []string) {
	t.Helper()
	p, err := cdp.NewProxy(cdp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	toBrowser, cmds := io.Pipe()
	events, fromBrowser := io.Pipe()
	var mu sync.Mutex
	var urls []string
	go func() {
		rd := bufio.NewReader(toBrowser)
		for {
			msg, err := rd.ReadBytes(0)
			if err != nil {
				fromBrowser.Close()
				return
			}
			var m struct {
				ID        int64  `json:"id"`
				Method    string `json:"method"`
				SessionID string `json:"sessionId"`
				Params    struct {
					URL string `json:"url"`
				} `json:"params"`
			}
			json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &m)
			var result any = map[string]any{}
			switch m.Method {
			case "Browser.getVersion":
				result = map[string]any{"product": "Fake/1"}
			case "Target.attachToBrowserTarget":
				result = map[string]any{"sessionId": fmt.Sprint("S", m.ID)}
			case "Target.createTarget":
				mu.Lock()
				urls = append(urls, m.Params.URL)
				mu.Unlock()
				result = map[string]any{"targetId": "T"}
			}
			reply := map[string]any{"id": m.ID, "result": result}
			if m.SessionID != "" {
				reply["sessionId"] = m.SessionID
			}
			b, _ := json.Marshal(reply)
			fromBrowser.Write(append(b, 0))
		}
	}()
	if _, err := p.Attach(context.Background(), events, cmds); err != nil {
		t.Fatal(err)
	}
	l, err := cdp.ListenLoopback(0)
	if err != nil {
		t.Fatal(err)
	}
	go p.Serve(l)
	return p.Info(l.Addr(), ""), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(urls)
	}
}
