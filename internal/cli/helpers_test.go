package cli

// Helpers shared by the unit tests: private directories, fake sessions
// on a real control socket, fake browsers and desktop handlers, and the
// stubs every unit test runs with.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// testApp returns an app with an empty environment and captured output.
func testApp() (*app, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	return &app{ctx: context.Background(), stdout: &out, stderr: &errb, getenv: func(string) string { return "" }}, &out, &errb
}

// testEnv is a private set of agent-display directories. They live in a
// short directory under /tmp, since control sockets must fit in 107
// bytes and $TMPDIR may be long.
type testEnv struct {
	root string
	vars map[string]string
	p    paths.Paths
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	root := testutil.ShortTempDir(t)
	var err error
	e := &testEnv{root: root, vars: map[string]string{
		"XDG_RUNTIME_DIR": filepath.Join(root, "run"),
		"HOME":            filepath.Join(root, "home"),
		"PATH":            "/usr/bin:/bin",
	}}
	for _, d := range []string{"run", "home"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.p, err = paths.FromEnv(e.getenv, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *testEnv) getenv(k string) string { return e.vars[k] }

func (e *testEnv) environ() []string {
	var out []string
	for k, v := range e.vars {
		out = append(out, k+"="+v)
	}
	return out
}

// app returns an app using the environment, with captured output.
func (e *testEnv) app() (*app, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	return &app{ctx: context.Background(), stdin: bytes.NewReader(nil), stdout: &out, stderr: &errb,
		getenv: e.getenv, environ: e.environ()}, &out, &errb
}

// session returns a SessionInfo for name, as session.json would have it.
func (e *testEnv) session(name string) proto.SessionInfo {
	return proto.SessionInfo{Schema: proto.SessionSchema, Name: name, PID: 4242, Start: 99,
		Owner: proto.Owner{PID: 4000, Start: 98, Exe: "/usr/bin/claude"}, Cwd: "/home/u/proj",
		Backend: proto.BackendX11, Display: ":101", Width: 1600, Height: 900, State: proto.StateReady,
		StartedAt: time.Now().Add(-3 * time.Minute), Version: "dev"}
}

func (e *testEnv) serve(t *testing.T, name string, h proto.Handler) *fakeSession {
	t.Helper()
	if err := paths.MkdirPrivate(e.p.SessionDir(name)); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", e.p.ControlSock(name))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	f := &fakeSession{}
	go func() {
		defer close(done)
		proto.Serve(ctx, l, func(ctx context.Context, req proto.Request) (any, error) {
			f.mu.Lock()
			f.reqs = append(f.reqs, req)
			f.mu.Unlock()
			return h(ctx, req)
		}, nil)
	}()
	return f
}

// fakeSession serves a session's control socket with handler h and
// records every request.
type fakeSession struct {
	mu   sync.Mutex
	reqs []proto.Request
}

func (f *fakeSession) requests() []proto.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]proto.Request(nil), f.reqs...)
}

// useSession makes findSession and findAnySession return s (or err) for
// any name, and records the names asked for.
func useSession(t *testing.T, s proto.SessionInfo, err error) *[]string {
	t.Helper()
	var asked []string
	old, oldAny := findSession, findAnySession
	findSession = func(a *app, name string) (proto.SessionInfo, error) {
		asked = append(asked, name)
		return s, err
	}
	findAnySession = findSession
	t.Cleanup(func() { findSession, findAnySession = old, oldAny })
	return &asked
}

// swap sets *p to v for the test.
func swap[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// init replaces, for every unit test, the package's hooks that would
// wait or reach the host.
func init() {
	// Unit tests don't wait for the browser they "start"; TestOpenURLStartCheck does.
	startCheckWait = 0
	pidRunning = func(int) bool { return true }
	// Unit tests never run the host's xdg-mime; tests that need an
	// answer set fakeMime.
	mimeQuery = func(*app, ...string) string { return "" }
}

// realMimeQuery is mimeQuery before the test init replaces it: package
// variables are set before any init function runs.
var realMimeQuery = mimeQuery

// fakeMime makes xdg-mime queries answer from answers, keyed by the
// query's arguments joined by spaces, and records them.
func fakeMime(t *testing.T, answers map[string]string) *[]string {
	t.Helper()
	var asked []string
	swap(t, &mimeQuery, func(_ *app, args ...string) string {
		asked = append(asked, strings.Join(args, " "))
		return answers[strings.Join(args, " ")]
	})
	return &asked
}

// runEnv is runCLI with te's environment, for commands that read the
// config.
func runEnv(te *testEnv, args ...string) (int, string, string) {
	a, out, errb := te.app()
	code := a.main(args)
	return code, out.String(), errb.String()
}

// liveSession writes session.json for a session whose process is this
// test, so resolve.Live counts it as running.
func liveSession(t *testing.T, e *testEnv, s proto.SessionInfo) proto.SessionInfo {
	t.Helper()
	self, err := proc.Self()
	if err != nil {
		t.Fatal(err)
	}
	s.PID, s.Start = self.PID, self.Start
	writeSessionJSON(t, e, s)
	return s
}

// writeSessionJSON writes s as its session.json under e's runtime
// directory.
func writeSessionJSON(t *testing.T, e *testEnv, s proto.SessionInfo) {
	t.Helper()
	if err := paths.MkdirPrivate(e.p.SessionDir(s.Name)); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.WriteFileAtomic(e.p.SessionJSON(s.Name), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeBrowsers puts executable files named names in a new directory and
// makes it the only place open-url looks for browsers.
func fakeBrowsers(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	swap(t, &browserDirs, []string{dir})
	return dir
}

// fakeShimDir makes a directory that looks like an agent-display shim
// directory to isShimDir.
func fakeShimDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.WriteFile(filepath.Join(d, "gio-launch-desktop"), []byte("#!/bin/sh\nexec '/x/agent-display' open-url --as gio-launch-desktop -- \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// openURLEnv is a fake session for open-url with a fake chromium, an
// execve that records instead of exec'ing, and a run helper.
type openURLEnv struct {
	e     *testEnv
	fs    *fakeSession
	dir   string
	execd []string
}

func newOpenURLEnv(t *testing.T) *openURLEnv {
	t.Helper()
	o := &openURLEnv{e: newTestEnv(t), dir: testutil.TempDir(t)}
	useSession(t, o.e.session("demo"), nil)
	o.fs = o.e.serve(t, "demo", func(context.Context, proto.Request) (any, error) { return proto.RunReply{PID: 1}, nil })
	fakeBrowsers(t, "chromium")
	o.e.vars["AGENT_DISPLAY_SESSION"] = "demo"
	swap(t, &execve, func(path string, argv []string, env []string) error {
		o.execd = append([]string{path}, argv...)
		return errors.New("exec refused in test")
	})
	return o
}

func (o *openURLEnv) run(desk string, as string, args ...string) (int, string) {
	o.execd = nil
	o.e.vars["GIO_LAUNCHED_DESKTOP_FILE"] = desk
	a, _, errb := o.e.app()
	return a.main(append([]string{"open-url", "--session-id", "4242-99", "--as", as, "--"}, args...)), errb.String()
}

func (o *openURLEnv) file(t *testing.T, name, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(o.dir, name)
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// handlerEnv is a fake session with a private "real desktop": desktop
// files in a data directory of the test's own, fake handlers that
// leave a marker when run, and an execve that records.
type handlerEnv struct {
	*openURLEnv
	apps, marks, bin string
}

func newHandlerEnv(t *testing.T) *handlerEnv {
	t.Helper()
	h := &handlerEnv{openURLEnv: newOpenURLEnv(t)}
	sys := filepath.Join(h.dir, "sys")
	h.apps = filepath.Join(sys, "applications")
	h.marks = filepath.Join(h.dir, "marks")
	h.bin = filepath.Join(h.dir, "bin")
	for _, d := range []string{h.apps, h.marks, h.bin} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	h.e.vars["XDG_DATA_HOME"] = filepath.Join(h.dir, "home-data")
	h.e.vars["XDG_DATA_DIRS"] = h.e.p.ShimData("demo", 4242, 99) + ":" + sys
	h.e.vars["XDG_CONFIG_HOME"] = filepath.Join(h.dir, "config")
	h.e.vars["XDG_CONFIG_DIRS"] = filepath.Join(h.dir, "etc-xdg")
	h.e.vars["PATH"] = h.bin + ":/usr/bin:/bin"
	fake := "#!/bin/sh\ntouch \"" + h.marks + "/$(basename \"$0\")\"\n"
	for _, n := range []string{"myedit", "fakebrowser", "fakemail"} {
		if err := os.WriteFile(filepath.Join(h.bin, n), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	h.desktop(t, "myedit.desktop", "Exec=myedit --new %F\nMimeType=text/plain;x-scheme-handler/org-protocol;\nName=My Edit\n")
	h.desktop(t, "fakebrowser.desktop", "Exec=fakebrowser %U\nMimeType=x-scheme-handler/http;x-scheme-handler/https;text/html;application/pdf;\n")
	h.desktop(t, "fakemail.desktop", "Exec=fakemail %u\nMimeType=x-scheme-handler/mailto;\n")
	h.desktop(t, "chromish.desktop", "Exec=chromium %U\nMimeType=application/pdf;\n")
	return h
}

func (h *handlerEnv) desktop(t *testing.T, id, body string) string {
	t.Helper()
	p := filepath.Join(h.apps, id)
	if err := os.WriteFile(p, []byte("[Desktop Entry]\nType=Application\n"+body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// handler runs `open-url --as handler -- --id ID -- ARGS`, as a shadow's
// Exec does.
func (h *handlerEnv) handler(id string, args ...string) (int, string) {
	return h.run("", sessenv.AsHandler, append([]string{"--id", id, "--"}, args...)...)
}

// entry builds a desktop entry from the value of an Exec key as it
// stands in the file, with a fixed name and icon.
func entry(t *testing.T, ex string) deskEntry {
	t.Helper()
	args, err := splitExec(unescapeValue(ex))
	if err != nil {
		t.Fatalf("splitExec(%q): %v", ex, err)
	}
	return deskEntry{path: "/apps/x.desktop", name: "X App", icon: "x-icon", exec: args}
}

// entryAsRead builds the entry readEntry would, with the given name and
// icon: an Exec with no file or URL code gets %f at the end. It reports
// false for an Exec that readEntry refuses.
func entryAsRead(t testing.TB, ex, name, icon string) (deskEntry, bool) {
	t.Helper()
	args, err := splitExec(unescapeValue(ex))
	if err != nil || len(args) == 0 || fileCodes(args) > 1 {
		return deskEntry{}, false
	}
	if fileCodes(args) == 0 {
		args = append(args, execArg{text: "%f"})
	}
	return deskEntry{path: "/apps/x.desktop", name: name, icon: icon, exec: args}, true
}

// hostileNames are file names that are shell or interpreter syntax when
// spliced into a command string unquoted, in single quotes or in double
// quotes.
var hostileNames = []string{"/tmp/a;touch PWNED;b.txt", "/tmp/a$(touch PWNED)b.txt", "/tmp/a`touch PWNED`b.txt",
	"/tmp/a');import os;os.system('touch PWNED');('b.txt", "/tmp/a\");system(\"touch PWNED\");(\"b.txt",
	"/tmp/a&touch PWNED&b.txt", "/tmp/a b'c\"d.txt"}
