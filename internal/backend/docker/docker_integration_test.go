//go:build integration

package docker

// These tests start their own containers, so they need a Docker daemon
// with host networking on this machine: they skip inside the test
// container (AGENT_DISPLAY_IN_CONTAINER=1) and when docker doesn't
// answer. CI runs them on the runner with
// `go test -tags integration ./internal/backend/docker/...`.
//
// Each test run uses its own container (agent-display-itest-UID-PID),
// never the user's agent-display-UID. The first run builds the desktop
// image, which takes a few minutes.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helperbin"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

var helperBuild struct {
	once sync.Once
	dir  string
	bin  string
	err  error
	out  []byte
}

func TestMain(m *testing.M) {
	code := m.Run()
	if helperBuild.dir != "" {
		os.RemoveAll(helperBuild.dir)
	}
	os.Exit(code)
}

// helperBinary builds a static Linux agent-display to copy in: the test
// binary itself has no helper command.
func helperBinary(t *testing.T) string {
	t.Helper()
	root := testutil.ModuleRoot(t)
	helperBuild.once.Do(func() {
		if helperBuild.dir, helperBuild.err = os.MkdirTemp("", "agent-display-helper-"); helperBuild.err != nil {
			return
		}
		helperBuild.bin = filepath.Join(helperBuild.dir, "agent-display")
		cmd := exec.Command("go", "build", "-trimpath", "-o", helperBuild.bin, "./cmd/agent-display")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
		helperBuild.out, helperBuild.err = cmd.CombinedOutput()
	})
	if helperBuild.err != nil {
		t.Fatalf("go build: %v\n%s", helperBuild.err, helperBuild.out)
	}
	return helperBuild.bin
}

func needDocker(t *testing.T) {
	t.Helper()
	if testutil.InContainer() {
		t.Skip("starts its own containers; run with go test -tags integration on the host")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.OSType}}").Output(); err != nil || strings.TrimSpace(string(out)) != "linux" {
		t.Skipf("docker is not usable: %v", err)
	}
}

type testLog struct{ t *testing.T }

func (l *testLog) Write(p []byte) (int, error) {
	l.t.Logf("%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

type rig struct {
	t     *testing.T
	b     *Backend
	mount string
}

var rigSeq int

// newRig returns a backend with its own container and runtime directory,
// and a mounted scratch directory. The container is removed at cleanup.
func newRig(t *testing.T, grace time.Duration) *rig {
	t.Helper()
	needDocker(t)
	bin := helperBinary(t)
	mount := testutil.ShortTempDir(t)
	cfg := config.Defaults()
	cfg.Docker.Grace = config.Duration{Duration: grace}
	cfg.Docker.Mounts = []string{mount}
	rt := filepath.Join(testutil.ShortTempDir(t), "rt")
	rigSeq++
	b := New(cfg, paths.Paths{Runtime: rt, State: filepath.Join(mount, "state")})
	b.name = fmt.Sprintf("agent-display-itest-%d-%d-%d", os.Getuid(), os.Getpid(), rigSeq)
	b.getenv = func(k string) string {
		if k == helperbin.EnvBinary {
			return bin
		}
		return ""
	}
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", b.name).Run() })
	return &rig{t: t, b: b, mount: mount}
}

func (r *rig) start(name string) backend.Display {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	d, err := r.b.Start(ctx, backend.StartOptions{
		Name: name, Dir: testutil.ShortTempDir(r.t), Width: 1024, Height: 768,
		DisplayBase: 300, Bus: true, Env: os.Environ(), Log: &testLog{t: r.t},
	})
	if err != nil {
		r.t.Fatalf("Start: %v", err)
	}
	r.t.Cleanup(func() { d.Stop(context.Background()) })
	return d
}

func (r *rig) docker(args ...string) (string, error) {
	out, err := exec.Command("docker", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (r *rig) status() helper.Status {
	r.t.Helper()
	out, err := r.docker("exec", r.b.name, filepath.Join(helper.BinDir, "agent-display-"+r.helperHash()), "helper", "status")
	if err != nil {
		r.t.Fatalf("helper status: %v: %s", err, out)
	}
	var st helper.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		r.t.Fatalf("status %q: %v", out, err)
	}
	return st
}

func (r *rig) helperHash() string {
	h, err := helperbin.For(goarchOf(r.t), r.b.getenv)
	if err != nil {
		r.t.Fatal(err)
	}
	return h.Hash
}

func mustHome(t *testing.T) string {
	h, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(h)
}

func goarchOf(t *testing.T) string {
	out, err := exec.Command("docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Fatal(err)
	}
	return goarch(strings.TrimSpace(string(out)))
}

func info(d backend.Display) proto.SessionInfo {
	var s proto.SessionInfo
	s.Name = "itest"
	s.Display = d.Info().Display
	d.(backend.Describer).Describe(&s)
	return s
}

func shot(t *testing.T, d backend.Display) rfb.Shot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := d.DialVNC(ctx)
	if err != nil {
		t.Fatalf("DialVNC: %v", err)
	}
	defer c.Close()
	s, err := rfb.Shoot(ctx, c, rfb.ShotOptions{})
	if err != nil {
		t.Fatalf("Shoot: %v", err)
	}
	return s
}

func windows(t *testing.T, d backend.Display) string {
	t.Helper()
	out, err := d.Tool(context.Background(), "wmctrl", "-l", "-x")
	if err != nil {
		t.Logf("wmctrl: %v", err)
	}
	return string(out)
}

func TestDesktop(t *testing.T) {
	r := newRig(t, time.Minute)
	d := r.start("one")
	in := d.Info()
	if in.Display == "" || in.VNCSocket == "" {
		t.Fatalf("info %+v", in)
	}
	if w, h, err := d.Size(context.Background()); err != nil || w != 1024 || h != 768 {
		t.Errorf("Size %dx%d %v", w, h, err)
	}

	// The dashboard's path: vnc.sock speaks RFB with security None.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := rfb.DialSocket(ctx, in.VNCSocket)
	if err != nil {
		t.Fatalf("vnc.sock: %v", err)
	}
	s, err := rfb.Shoot(ctx, c, rfb.ShotOptions{})
	c.Close()
	if err != nil || s.ScreenWidth != 1024 || s.ScreenHeight != 768 {
		t.Fatalf("shot over vnc.sock: %+v %v", s.ScreenWidth, err)
	}

	// xterm through Command (docker exec via the helper).
	env := d.Env(os.Environ())
	// The user's shell (from the container's passwd) reads their
	// dotfiles from the mounted home, which may set the title; the
	// window must keep this one.
	cmd := d.Command(context.Background(), []string{"xterm", "-xrm", "*allowTitleOps: false", "-title", "itest-term"}, env, r.mount)
	if err := cmd.Start(); err != nil {
		t.Fatalf("xterm: %v", err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		cmd.Wait()
	}()
	testutil.Eventually(t, 20*time.Second, 200*time.Millisecond, "the xterm window", func() bool {
		return strings.Contains(windows(t, d), "itest-term")
	})

	// Type into it and read the result back through a file in the mount.
	out := filepath.Join(r.mount, "typed")
	if _, err := d.Tool(context.Background(), "xdotool", "search", "--name", "itest-term", "windowactivate", "--sync"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if _, err := d.Tool(context.Background(), "xdotool", "type", "--delay", "20", "echo typed-$((6*7)) > "+out+"\n"); err != nil {
		t.Fatalf("type: %v", err)
	}
	testutil.Eventually(t, 10*time.Second, 100*time.Millisecond, "the typed command's output", func() bool {
		b, _ := os.ReadFile(out)
		return strings.TrimSpace(string(b)) == "typed-42"
	})

	// A click lands where it was sent.
	if _, err := d.Tool(context.Background(), "xdotool", "mousemove", "10", "20", "click", "1"); err != nil {
		t.Fatalf("click: %v", err)
	}
	loc, err := d.Tool(context.Background(), "xdotool", "getmouselocation", "--shell")
	if err != nil || !strings.Contains(string(loc), "X=10\nY=20") {
		t.Errorf("mouse at %q %v", loc, err)
	}

	s = shot(t, d)
	if s.ScreenWidth != 1024 || len(s.PNG) == 0 {
		t.Errorf("shot %dx%d", s.ScreenWidth, s.ScreenHeight)
	}

	if err := d.Resize(context.Background(), 800, 600); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	testutil.Eventually(t, 5*time.Second, 100*time.Millisecond, "the new size", func() bool {
		w, h, err := d.Size(context.Background())
		return err == nil && w == 800 && h == 600
	})

	// Stop ends the xterm in the container.
	if err := d.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Done still open after Stop")
	}
	if d.Err() != nil {
		t.Errorf("Err after Stop: %v", d.Err())
	}
	if out, _ := r.docker("exec", r.b.name, "pgrep", "-c", "xterm"); out != "0" {
		t.Errorf("xterms left in the container: %s", out)
	}
}

func TestExec(t *testing.T) {
	r := newRig(t, time.Minute)
	d := r.start("exec")
	s := info(d)
	env := append(d.Env(os.Environ()), "ITEST_VALUE=secret value", "ITEST_MULTI=two\nlines")

	lc, err := launch.Command(s, []string{"sh", "-c", `cat; echo "$ITEST_VALUE"; echo "$ITEST_MULTI"; pwd; id -u; echo err >&2; exit 7`}, env, r.mount, os.Environ(), launch.Options{Stdin: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(lc.Args, " "), "secret value") {
		t.Errorf("the value is on docker's command line: %q", lc.Args)
	}
	cmd := lc.Exec()
	cmd.Stdin = strings.NewReader("from stdin\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 7 {
		t.Errorf("exit: %v", err)
	}
	want := "from stdin\nsecret value\ntwo\nlines\n" + r.mount + "\n" + strconv.Itoa(os.Getuid()) + "\n"
	if stdout.String() != want || stderr.String() != "err\n" {
		t.Errorf("stdout %q stderr %q", stdout.String(), stderr.String())
	}

	// The user's uid has a name in the container, and the session's bus
	// accepts clients (dbus-daemon drops them when it can't look up its
	// own uid).
	run := func(argv ...string) (string, error) {
		lc, err := launch.Command(s, argv, d.Env(os.Environ()), r.mount, os.Environ(), launch.Options{})
		if err != nil {
			t.Fatal(err)
		}
		out, err := lc.Exec().CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	wantName := hostUserName()
	if !validUserName(wantName) {
		wantName = "user" + strconv.Itoa(os.Getuid())
	}
	if out, err := run("id", "-un"); err != nil || (out != wantName && out != "user"+strconv.Itoa(os.Getuid())) {
		t.Errorf("id -un: %q %v", out, err)
	}
	if out, err := run("sh", "-c", `getent passwd "$(id -u)" | cut -d: -f6`); err != nil || out != mustHome(t) {
		t.Errorf("home in passwd: %q %v", out, err)
	}
	if out, err := run("dbus-send", "--session", "--dest=org.freedesktop.DBus", "--type=method_call", "--print-reply",
		"/org/freedesktop/DBus", "org.freedesktop.DBus.ListNames"); err != nil || !strings.Contains(out, "org.freedesktop.DBus") {
		t.Errorf("the session bus: %q %v", out, err)
	}

	// A signal reaches the process in the container through Signal.
	lc, err = launch.Command(s, []string{"sh", "-c", `trap 'echo got-term; exit 3' TERM; echo ready; while :; do sleep 0.1; done`}, env, r.mount, os.Environ(), launch.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cmd = lc.Exec()
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 6)
	if _, err := io.ReadFull(pr, buf); err != nil || string(buf) != "ready\n" {
		t.Fatalf("%q %v", buf, err)
	}
	go io.Copy(io.Discard, pr)
	if err := lc.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	pw.Close()
	if code := cmd.ProcessState.ExitCode(); code != 3 {
		t.Errorf("after TERM: exit %d", code)
	}
}

func TestTwoSessionsAndGrace(t *testing.T) {
	const grace = 3 * time.Second
	r := newRig(t, grace)
	a := r.start("a")
	b := r.start("b")
	if a.Info().Display == b.Info().Display {
		t.Fatalf("both on %s", a.Info().Display)
	}
	if st := r.status(); st.Displays != 2 {
		t.Errorf("status %+v", st)
	}
	id1, _ := r.docker("inspect", "--format", "{{.Id}}", r.b.name)

	a.Stop(context.Background())
	if st := r.status(); st.Displays != 1 {
		t.Errorf("after one stop: %+v", st)
	}
	// The container outlives a session while another runs.
	time.Sleep(grace + 2*time.Second)
	if id, _ := r.docker("inspect", "--format", "{{.Id}}", r.b.name); id != id1 {
		t.Fatalf("container gone or replaced with a session running (%q)", id)
	}
	b.Stop(context.Background())
	testutil.Eventually(t, grace+15*time.Second, 250*time.Millisecond, "the container to go away", func() bool {
		_, err := r.docker("inspect", r.b.name)
		return err != nil
	})

	// The next session starts a new container.
	c := r.start("c")
	if id, _ := r.docker("inspect", "--format", "{{.Id}}", r.b.name); id == "" || id == id1 {
		t.Errorf("container %q", id)
	}
	c.Stop(context.Background())
}

// lockedLog records what the backend writes, for the warning check.
type lockedLog struct {
	t  *testing.T
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	l.b.Write(p)
	l.mu.Unlock()
	return (&testLog{t: l.t}).Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestChangedSettings(t *testing.T) {
	r := newRig(t, time.Minute)
	a := r.start("a")
	id1, _ := r.docker("inspect", "--format", "{{.Id}}", r.b.name)

	// Other settings with a desktop running: the container stays, with
	// a warning.
	other := *r.b
	other.cfg.Docker.Grace = config.Duration{Duration: 2 * time.Minute}
	log := &lockedLog{t: t}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	b, err := other.Start(ctx, backend.StartOptions{Name: "b", Dir: testutil.ShortTempDir(t), Width: 640, Height: 480, DisplayBase: 300, Env: os.Environ(), Log: log})
	if err != nil {
		t.Fatalf("Start with other settings: %v", err)
	}
	if id, _ := r.docker("inspect", "--format", "{{.Id}}", r.b.name); id != id1 {
		t.Error("the container was replaced while a desktop used it")
	}
	if !strings.Contains(log.String(), "other settings") {
		t.Errorf("no warning in %q", log.String())
	}
	b.Stop(context.Background())
	a.Stop(context.Background())

	// With no desktop left, the next start recreates it.
	c, err := other.Start(ctx, backend.StartOptions{Name: "c", Dir: testutil.ShortTempDir(t), Width: 640, Height: 480, DisplayBase: 300, Env: os.Environ(), Log: &testLog{t: t}})
	if err != nil {
		t.Fatalf("Start after: %v", err)
	}
	defer c.Stop(context.Background())
	if id, _ := r.docker("inspect", "--format", "{{.Id}}", r.b.name); id == id1 {
		t.Error("the container was not recreated with the new settings")
	}
	if lbl, _ := r.docker("inspect", "--format", "{{index .Config.Labels \""+LabelSettings+"\"}}", r.b.name); lbl == "" {
		t.Error("no settings label")
	}
}

func TestBrowser(t *testing.T) {
	r := newRig(t, time.Minute)
	d := r.start("web")
	bh, ok := d.(backend.BrowserHost)
	if !ok {
		t.Fatal("not a BrowserHost")
	}
	port := testutil.FreePort(t)
	tok := make([]byte, 16)
	rand.Read(tok)
	token := hex.EncodeToString(tok)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ep, err := bh.StartBrowser(ctx, backend.BrowserOptions{
		Profile: filepath.Join(r.mount, "profile"), URL: "data:text/html,<title>itest-page</title>",
		Port: port, Token: token, Env: d.Env(os.Environ()),
	})
	if err != nil {
		t.Fatalf("StartBrowser: %v", err)
	}
	if ep.Port != port || !strings.Contains(ep.URL, token) {
		t.Errorf("endpoint %+v", ep)
	}
	resp, err := http.Get(ep.HTTP + "/json/version")
	if err != nil {
		t.Fatalf("/json/version through the proxy: %v", err)
	}
	var v struct{ Browser, WebSocketDebuggerURL string }
	json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if !strings.Contains(v.Browser, "Chrome") || !strings.Contains(v.WebSocketDebuggerURL, token) {
		t.Errorf("version %+v", v)
	}
	// Without the token the proxy refuses.
	if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/version", port)); err == nil {
		if resp.StatusCode == http.StatusOK {
			t.Error("the proxy answered without the token")
		}
		resp.Body.Close()
	}
	// The window is on the desktop, and a second call reuses it.
	testutil.Eventually(t, 20*time.Second, 200*time.Millisecond, "the Chromium window", func() bool {
		return strings.Contains(strings.ToLower(windows(t, d)), "chromium")
	})
	ep2, err := bh.StartBrowser(ctx, backend.BrowserOptions{Profile: filepath.Join(r.mount, "profile"), Port: port, Token: token, Env: d.Env(os.Environ())})
	if err != nil || ep2.URL != ep.URL {
		t.Errorf("second StartBrowser: %+v %v", ep2, err)
	}
	if _, err := bh.StartBrowser(ctx, backend.BrowserOptions{Profile: "/var/tmp/outside", Port: port, Token: token}); err == nil {
		t.Error("a profile outside the mounts was accepted")
	}
	if err := bh.StopBrowser(ctx); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, 15*time.Second, 200*time.Millisecond, "Chromium to end", func() bool {
		return !strings.Contains(strings.ToLower(windows(t, d)), "chromium")
	})
}
