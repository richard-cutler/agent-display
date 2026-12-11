package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/dashboard"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// The test binary doubles as the session process for the integration
// tests: with AGENT_DISPLAY_TEST_ROLE=session it runs Run with the
// options in AGENT_DISPLAY_TEST_OPTIONS and exits with its status, and
// as `<test binary> dashboard` it runs the dashboard, so a session can
// spawn one from os.Executable().
const (
	envRole      = "AGENT_DISPLAY_TEST_ROLE"
	envOptions   = "AGENT_DISPLAY_TEST_OPTIONS"
	envDashboard = "AGENT_DISPLAY_TEST_DASHBOARD"
)

// childOptions are the Options fields a test sets for a child session.
type childOptions struct {
	Name          string
	Width, Height int
	OwnerPID      int
	JSON          bool
}

func TestMain(m *testing.M) {
	// The session's URL opener shims run its binary, which in these
	// tests is the test binary: as `open-url` it only logs its arguments
	// (to $AGENT_DISPLAY_TEST_OPENURL, one line per call), so a test
	// never opens a URL anywhere.
	if len(os.Args) > 1 && os.Args[1] == "open-url" {
		if f, err := os.OpenFile(os.Getenv("AGENT_DISPLAY_TEST_OPENURL"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			fmt.Fprintf(f, "%q\n", os.Args[1:])
			f.Close()
		}
		os.Exit(0)
	}
	if os.Getenv(envFakeBrowser) == "1" {
		os.Exit(runFakeBrowser())
	}
	if len(os.Args) > 1 && os.Args[1] == "dashboard" && os.Getenv(envRole) == "fakedash" {
		os.Exit(runFakeDashboard())
	}
	if len(os.Args) > 1 && os.Args[1] == "dashboard" {
		os.Exit(runDashboardChild())
	}
	if len(os.Args) > 1 && os.Args[1] == "session" && os.Getenv(envRole) == "fakesession" {
		os.Exit(runFakeSession())
	}
	if os.Getenv(envRole) == "session" {
		os.Exit(runSessionChild())
	}
	if os.Getenv(envRole) == "register" {
		os.Exit(runRegisterChild())
	}
	if os.Getenv(envRole) == "agent" {
		os.Exit(runAgentChild())
	}
	if os.Getenv(envRole) == "attach" {
		os.Exit(runAttachChild())
	}
	code := m.Run()
	testutil.RemoveBinary()
	os.Exit(code)
}

func childConfig() (config.Config, paths.Paths, error) {
	p, err := paths.Default()
	if err != nil {
		return config.Config{}, p, err
	}
	c, err := config.Load(p.ConfigPath, nil)
	return c, p, err
}

func runSessionChild() int {
	var co childOptions
	if err := json.Unmarshal([]byte(os.Getenv(envOptions)), &co); err != nil {
		fmt.Fprintln(os.Stderr, "bad", envOptions, err)
		return 2
	}
	c, p, err := childConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if os.Getenv(envDashboard) != "1" {
		register = func(context.Context, proto.SessionInfo, []proto.RunInfo, dashboard.ClientOptions) (registrar, error) {
			return nopRegistrar{}, errors.New("no dashboard in this test")
		}
	}
	cwd, _ := os.Getwd()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return Run(ctx, Options{
		Name: co.Name, Width: co.Width, Height: co.Height, OwnerPID: co.OwnerPID, JSON: co.JSON,
		Cwd: cwd, Env: os.Environ(), Config: c, Paths: p,
		Stdout: os.Stdout, Stderr: os.Stderr,
	})
}

// runFakeSession stands in for a nested session (`<binary> session`):
// it starts a helper child, and on SIGTERM checks that the helper is
// still running (an outer teardown must leave it to this process),
// writes "helper alive" or "helper killed" to $AGENT_DISPLAY_TEST_OUT,
// takes a second (its own teardown), ends the helper and exits 0.
func runFakeSession() int {
	helper := exec.Command("sleep", "1000")
	if err := helper.Start(); err != nil {
		return 1
	}
	out := os.Getenv("AGENT_DISPLAY_TEST_OUT")
	os.WriteFile(out+".helper", []byte(fmt.Sprint(helper.Process.Pid)), 0o600)
	exited := make(chan struct{})
	go func() { helper.Wait(); close(exited) }()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	select {
	case <-sig:
	case <-exited:
		os.WriteFile(out, []byte("helper killed\n"), 0o600)
		return 1
	}
	res := "helper alive\n"
	select {
	case <-exited:
		res = "helper killed\n"
	default:
	}
	time.Sleep(time.Second)
	select {
	case <-exited:
		res = "helper killed\n"
	default:
	}
	os.WriteFile(out, []byte(res), 0o600)
	helper.Process.Kill()
	<-exited
	return 0
}

// runFakeDashboard holds an flock on $AGENT_DISPLAY_TEST_LOCK (a
// dashboard.lock) as `dashboard` and sleeps, standing in for a real
// dashboard without opening a port.
func runFakeDashboard() int {
	l, err := paths.TryLock(os.Getenv("AGENT_DISPLAY_TEST_LOCK"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer l.Unlock()
	// Not select {}: with no other goroutine, the runtime would abort it
	// as a deadlock.
	time.Sleep(1000 * time.Second)
	return 0
}

func runDashboardChild() int {
	c, p, err := childConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := dashboard.Run(ctx, dashboard.Options{Config: c, Paths: p, Log: os.Stderr}); err != nil && !errors.Is(err, dashboard.ErrRunning) {
		fmt.Fprintln(os.Stderr, "dashboard:", err)
		return 1
	}
	return 0
}

// fakeBackend starts fakeDisplays.
type fakeBackend struct {
	mu       sync.Mutex
	err      error
	disp     *fakeDisplay
	onStop   func()
	started  backend.StartOptions
	startCnt int
}

func (b *fakeBackend) Start(ctx context.Context, o backend.StartOptions) (backend.Display, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startCnt++
	b.started = o
	if b.err != nil {
		return nil, b.err
	}
	b.disp = &fakeDisplay{o: o, w: o.Width, h: o.Height, done: make(chan struct{}), onStop: b.onStop}
	return b.disp, nil
}

func (b *fakeBackend) display() *fakeDisplay {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.disp
}

// fakeDisplay runs programs on the host without X.
type fakeDisplay struct {
	o      backend.StartOptions
	onStop func()

	mu      sync.Mutex
	w, h    int
	done    chan struct{}
	err     error
	stopped bool
	once    sync.Once
}

func (d *fakeDisplay) Info() backend.Info {
	return backend.Info{Display: ":42", Number: 42, XAuthority: d.o.Dir + "/Xauthority", VNCSocket: d.o.Dir + "/vnc.sock"}
}

func (d *fakeDisplay) Env(base []string) []string {
	return sessenv.Build(base, sessenv.Display{Name: d.o.Name, Display: ":42", XAuthority: d.o.Dir + "/Xauthority"})
}

func (d *fakeDisplay) Command(ctx context.Context, argv []string, env []string, cwd string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = env, cwd
	return cmd
}

func (d *fakeDisplay) DialVNC(context.Context) (net.Conn, error) { return nil, errors.New("no VNC") }

func (d *fakeDisplay) Tool(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("no tools")
}

func (d *fakeDisplay) Size(context.Context) (int, int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.w, d.h, nil
}

func (d *fakeDisplay) Resize(_ context.Context, w, h int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.w, d.h = w, h
	return nil
}

func (d *fakeDisplay) Done() <-chan struct{} { return d.done }

func (d *fakeDisplay) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.err
}

func (d *fakeDisplay) die(err error) {
	d.once.Do(func() {
		d.mu.Lock()
		d.err = err
		d.mu.Unlock()
		close(d.done)
	})
}

func (d *fakeDisplay) Stop(context.Context) error {
	d.mu.Lock()
	first := !d.stopped
	d.stopped = true
	d.mu.Unlock()
	if first && d.onStop != nil {
		d.onStop()
	}
	d.once.Do(func() { close(d.done) })
	return nil
}

// fakeReg records what the session sends to the dashboard.
type fakeReg struct {
	mu     sync.Mutex
	events []string
	infos  []proto.SessionInfo
	runs   []proto.RunInfo
	// actions are the action log entries sent, kept apart from events.
	actions []proto.Action
	opts    dashboard.ClientOptions
	closed  bool
	// dashboard is what Dashboard reports; a zero pid means unregistered.
	dashboard proto.Identity
}

func (r *fakeReg) Dashboard() (proto.Identity, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dashboard, r.dashboard.PID > 0
}

func (r *fakeReg) setDashboard(id proto.Identity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dashboard = id
}

func (r *fakeReg) URL() string { return "http://127.0.0.1:7390/#/s/test" }
func (r *fakeReg) Update(info proto.SessionInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "update:"+info.State)
	r.infos = append(r.infos, info)
}
func (r *fakeReg) Run(run proto.RunInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "run")
	r.runs = append(r.runs, run)
}
func (r *fakeReg) Action(a proto.Action) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions = append(r.actions, a)
}
func (r *fakeReg) Stopping() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "stopping")
}
func (r *fakeReg) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, "close")
	r.closed = true
	return nil
}

func (r *fakeReg) snapshot() ([]string, []proto.SessionInfo, []proto.RunInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...), append([]proto.SessionInfo(nil), r.infos...), append([]proto.RunInfo(nil), r.runs...)
}

// fakeCtl records the control ops.
type fakeCtl struct {
	mu      sync.Mutex
	targets []ctl.Target
	calls   []string
}

func (c *fakeCtl) record(t ctl.Target, call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.targets = append(c.targets, t)
	c.calls = append(c.calls, call)
}

func (c *fakeCtl) Windows(_ context.Context, t ctl.Target) ([]proto.Window, error) {
	c.record(t, "windows")
	return []proto.Window{{ID: "0x400001", Title: "xterm", Class: "xterm.XTerm", PID: 7, Width: 100, Height: 50, Focused: true}}, nil
}

func (c *fakeCtl) Focus(_ context.Context, t ctl.Target, id string) error {
	c.record(t, "focus "+id)
	return nil
}

func (c *fakeCtl) ClipboardServe(_ context.Context, t ctl.Target, text string) error {
	c.record(t, "clip "+text)
	return nil
}

// registerOptions configure a child that registers itself, as `run`
// does before it execs CMD.
type registerOptions struct {
	Sock string
	// PID and Start replace the child's own identity in the request when
	// set; ZeroStart sends no start time.
	PID       int
	Start     uint64
	ZeroStart bool
	// Exec is what the child execs after registering; empty means it
	// waits until killed.
	Exec []string
}

func runRegisterChild() int {
	var ro registerOptions
	if err := json.Unmarshal([]byte(os.Getenv(envOptions)), &ro); err != nil {
		fmt.Println("bad options:", err)
		return 2
	}
	self, err := procSys{}.Self()
	if err != nil {
		fmt.Println("self:", err)
		return 2
	}
	req := proto.Request{Op: proto.OpRegister, PID: self.PID, Start: self.Start, Argv: ro.Exec, Cwd: "/"}
	if ro.PID != 0 {
		req.PID = ro.PID
	}
	if ro.Start != 0 {
		req.Start = ro.Start
	}
	if ro.ZeroStart {
		req.Start = 0
	}
	if err := proto.Call(context.Background(), ro.Sock, req, nil); err != nil {
		fmt.Println("error:", err)
		return 3
	}
	fmt.Println("registered")
	if len(ro.Exec) == 0 {
		select {}
	}
	path, err := exec.LookPath(ro.Exec[0])
	if err != nil {
		return 127
	}
	// As `run` does: mark CMD and its descendants with the run token.
	syscall.Exec(path, ro.Exec, append(os.Environ(), sessenv.EnvRun+"="+sessenv.RunToken(self)))
	return 126
}
