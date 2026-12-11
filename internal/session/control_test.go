package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func TestControlOps(t *testing.T) {
	var stopMu sync.Mutex
	var aliveAtStop []int
	var watched []int
	onStop := func() {
		stopMu.Lock()
		defer stopMu.Unlock()
		for _, p := range watched {
			if alive(p) {
				aliveAtStop = append(aliveAtStop, p)
			}
		}
	}
	h := newHarness(t, func(o *Options) { o.Backend.(*fakeBackend).onStop = onStop })
	h.waitReady()
	if h.name != "my-project" || h.ready.Display != ":42" || h.ready.Width != 1600 || h.ready.Height != 900 ||
		h.ready.DashboardURL == "" || h.ready.PID != os.Getpid() {
		t.Errorf("ready %+v", h.ready)
	}
	o := h.be.started
	if o.Name != "my-project" || o.Dir != h.p.SessionDir("my-project") || o.AllocLock != h.p.AllocLock() || !o.Bus || o.DisplayBase != 100 {
		t.Errorf("StartOptions %+v", o)
	}
	info := h.sessionJSON()
	if info.State != proto.StateReady || info.Owner.PID != h.owner.Process.Pid || info.Display != ":42" || info.Backend != "x11" {
		t.Errorf("session.json %+v", info)
	}
	if fi, err := os.Stat(h.p.ControlSock(h.name)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("control.sock %v %v", fi, err)
	}

	// info, then human input and viewers from the dashboard.
	var ir proto.InfoReply
	if err := h.call(proto.Request{Op: proto.OpInfo}, &ir); err != nil {
		t.Fatal(err)
	}
	if ir.Name != h.name || ir.HumanActive || ir.HumanInputAt != nil || ir.Viewers != 0 {
		t.Errorf("info %+v", ir)
	}
	h.reg.opts.OnInput(time.Now())
	h.reg.opts.OnViewers(2)
	if err := h.call(proto.Request{Op: proto.OpInfo}, &ir); err != nil {
		t.Fatal(err)
	}
	if !ir.HumanActive || ir.HumanInputAt == nil || ir.Viewers != 2 {
		t.Errorf("info after input %+v", ir)
	}
	h.reg.opts.OnInput(time.Now().Add(-time.Minute))
	if err := h.call(proto.Request{Op: proto.OpInfo}, &ir); err != nil || ir.HumanActive {
		t.Errorf("old input still active: %+v %v", ir, err)
	}

	// A detached run gets the caller's environment with the overrides.
	var rr proto.RunReply
	err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", `echo "d=$DISPLAY w=$WAYLAND_DISPLAY h=$HYPRLAND_INSTANCE_SIGNATURE$NIRI_SOCKET q=$QT_QPA_PLATFORM s=$AGENT_DISPLAY_SESSION x=$MINE"; exec sleep 1000`},
		Cwd: "/", Env: []string{"PATH=/usr/bin:/bin", "WAYLAND_DISPLAY=wayland-1", "HYPRLAND_INSTANCE_SIGNATURE=abc", "NIRI_SOCKET=/n.sock", "QT_QPA_PLATFORM=wayland", "MINE=yes"}}, &rr)
	if err != nil {
		t.Fatal(err)
	}
	stopMu.Lock()
	watched = append(watched, rr.PID)
	stopMu.Unlock()
	if rr.Log != h.p.RunLog(h.name, 1) {
		t.Errorf("log %q", rr.Log)
	}
	eventually(t, "the program's output", func() bool {
		b, _ := os.ReadFile(rr.Log)
		return strings.Contains(string(b), "\n")
	})
	if b, _ := os.ReadFile(rr.Log); string(b) != "d=:42 w="+sessenv.NoWayland+" h= q=xcb s=my-project x=yes\n" {
		t.Errorf("output %q", b)
	}
	// Errors: not found, a bad cwd.
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"no-such-program"}, Cwd: "/", Env: []string{"PATH=/usr/bin"}}, nil); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing program: %v", err)
	}
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{testutil.True(t)}, Cwd: "/nonexistent"}, nil); err == nil {
		t.Error("bad cwd accepted")
	}

	// A registered foreground program with a child of its own: it
	// registers itself, then execs.
	fg, _, line := registerChild(t, registerOptions{Sock: h.p.ControlSock(h.name), Exec: []string{"sh", "-c", "sleep 1000 & wait"}})
	if line != "registered" {
		t.Fatalf("register: %s", line)
	}
	stopMu.Lock()
	watched = append(watched, fg.Process.Pid)
	stopMu.Unlock()
	var fgChild int
	eventually(t, "the foreground program's child", func() bool {
		kids, _ := procSys{}.Children(fg.Process.Pid)
		if len(kids) > 0 {
			fgChild = kids[0]
		}
		return len(kids) > 0
	})
	stopMu.Lock()
	watched = append(watched, fgChild)
	stopMu.Unlock()
	// A registered program that exits is noticed.
	short, shortDone, line := registerChild(t, registerOptions{Sock: h.p.ControlSock(h.name), Exec: []string{"sleep", "0.2"}})
	if line != "registered" {
		t.Fatalf("register: %s", line)
	}
	<-shortDone
	eventually(t, "the short run's end", func() bool {
		_, _, runs := h.reg.snapshot()
		for _, r := range runs {
			if r.PID == short.Process.Pid && r.EndedAt != nil {
				return true
			}
		}
		return false
	})

	// windows, focus and clip_set go to package ctl with the session's
	// target.
	var wr proto.WindowsReply
	if err := h.call(proto.Request{Op: proto.OpWindows}, &wr); err != nil || len(wr.Windows) != 1 || wr.Windows[0].Title != "xterm" {
		t.Errorf("windows %+v %v", wr, err)
	}
	if err := h.call(proto.Request{Op: proto.OpFocus, ID: "0x400001"}, nil); err != nil {
		t.Error(err)
	}
	if err := h.call(proto.Request{Op: proto.OpClipSet, Text: "hello"}, nil); err != nil {
		t.Error(err)
	}
	h.ctl.mu.Lock()
	if !slices.Equal(h.ctl.calls, []string{"windows", "focus 0x400001", "clip hello"}) ||
		h.ctl.targets[0].Display != ":42" || h.ctl.targets[0].ControlSocket != h.p.ControlSock(h.name) {
		t.Errorf("ctl calls %q targets %+v", h.ctl.calls, h.ctl.targets)
	}
	h.ctl.mu.Unlock()

	// A viewer resizing the desktop reaches session.json and the
	// dashboard.
	h.be.display().Resize(context.Background(), 1024, 768)
	eventually(t, "the new size in session.json", func() bool {
		i := h.sessionJSON()
		return i.Width == 1024 && i.Height == 768
	})
	eventually(t, "an update with the new size", func() bool {
		_, infos, _ := h.reg.snapshot()
		last := infos[len(infos)-1]
		return last.Width == 1024 && last.Height == 768
	})

	// stop: the reply, then the shutdown in order.
	if err := h.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("exit %d", c)
	}
	stopMu.Lock()
	if len(aliveAtStop) > 0 {
		t.Errorf("programs alive when the display stopped: %v (watched %v)", aliveAtStop, watched)
	}
	stopMu.Unlock()
	events, _, runs := h.reg.snapshot()
	if i, j, k := slices.Index(events, "update:stopping"), slices.Index(events, "stopping"), slices.Index(events, "close"); i < 0 || j < i || k < j {
		t.Errorf("registration events %q", events)
	}
	var detached *proto.RunInfo
	for i := range runs {
		if runs[i].PID == rr.PID && runs[i].EndedAt != nil {
			detached = &runs[i]
		}
	}
	if detached == nil || !detached.Detached || detached.Signal != "SIGTERM" || detached.ExitCode != nil {
		t.Errorf("detached run at the end %+v", detached)
	}
	for _, p := range []string{h.p.SessionDir(h.name), h.p.SessionLogDir(h.name)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind: %v", p, err)
		}
	}
	if !strings.Contains(h.stderr.String(), "agent-display stop from") {
		t.Errorf("log:\n%s", h.stderr.String())
	}
}

// register accepts only the connecting process's own pid with its start
// time, and never init, the session, the owner or an ancestor.
func TestRegisterRefuses(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	sock := h.p.ControlSock(h.name)
	ownerID, _ := procSys{}.Read(h.owner.Process.Pid)
	for _, tc := range []struct {
		what string
		ro   registerOptions
		want string
	}{
		{"another process's pid", registerOptions{PID: h.owner.Process.Pid, Start: ownerID.Start}, "not the connecting process"},
		{"pid 1", registerOptions{PID: 1}, "can't be registered"},
		{"no start time", registerOptions{ZeroStart: true}, "start time"},
		{"a wrong start time", registerOptions{Start: 12345}, "process gone"},
	} {
		tc.ro.Sock = sock
		_, _, line := registerChild(t, tc.ro)
		if !strings.Contains(line, tc.want) {
			t.Errorf("%s: %q, want an error with %q", tc.what, line, tc.want)
		}
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()

	// The protected processes, asked as themselves.
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	s.owner = ownerID
	s.addAncestors()
	parent, _ := procSys{}.Read(os.Getppid())
	for what, id := range map[string]proc.Identity{"the session": s.self, "the owner": ownerID.Identity, "the parent": parent.Identity} {
		ctx := context.WithValue(context.Background(), peerKey{}, id.PID)
		_, err := s.register(ctx, proto.Request{Op: proto.OpRegister, PID: id.PID, Start: id.Start})
		if err == nil || !strings.Contains(err.Error(), "the session, its owner or one of its ancestors") {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestOwnerPIDChecks(t *testing.T) {
	for _, pid := range []int{1, -5, os.Getpid()} {
		h := newHarness(t, func(o *Options) { o.OwnerPID = pid })
		if c := h.wait(); c != proto.ExitUsage || h.be.startCnt != 0 {
			t.Errorf("--owner-pid %d: exit %d, starts %d: %s", pid, c, h.be.startCnt, h.stderr.String())
		}
	}
	if w := ownerWarning(proc.Process{Identity: proc.Identity{PID: 1}}, false); w == "" {
		t.Error("no warning for init")
	}
	sd := proc.Process{Identity: proc.Identity{PID: 900}, Exe: "/usr/lib/systemd/systemd", Argv: []string{"/usr/lib/systemd/systemd", "--user"}}
	if w := ownerWarning(sd, false); !strings.Contains(w, "pass --owner-pid") {
		t.Errorf("systemd user manager: %q", w)
	}
	if w := ownerWarning(sd, true); w == "" || strings.Contains(w, "pass --owner-pid") {
		t.Errorf("systemd user manager given as --owner-pid: %q", w)
	}
	if w := ownerWarning(proc.Process{Identity: proc.Identity{PID: 900}, Exe: "/usr/bin/claude", Argv: []string{"claude"}}, false); w != "" {
		t.Errorf("warning for an agent: %s", w)
	}
}

func TestMinimumSize(t *testing.T) {
	for _, sz := range [][2]int{{1, 1}, {3841, 2160}} {
		h := newHarness(t, func(o *Options) { o.Width, o.Height = sz[0], sz[1] })
		if c := h.wait(); c != proto.ExitUsage || !strings.Contains(h.stderr.String(), "outside 320x200 to 3840x2160") {
			t.Errorf("%v: exit %d: %s", sz, c, h.stderr.String())
		}
	}
	h := newHarness(t, func(o *Options) { o.Width, o.Height = 320, 200 })
	h.waitReady()
	h.call(proto.Request{Op: proto.OpStop}, nil)
	if c := h.wait(); c != proto.ExitOK {
		t.Errorf("320x200: exit %d: %s", c, h.stderr.String())
	}
}

// control.sock answers nothing before session.json says ready: a request
// sent as soon as the socket exists gets its answer after the ready
// state was written.
func TestControlAnswersOnlyWhenReady(t *testing.T) {
	gate := make(chan struct{})
	old := beforeReady
	beforeReady = func() { <-gate }
	t.Cleanup(func() { beforeReady = old })
	h := newHarness(t, func(o *Options) { o.Name = "early" })
	sock := h.p.ControlSock("early")
	eventually(t, "control.sock", func() bool { _, err := os.Lstat(sock); return err == nil })
	if info, err := proto.ParseSessionInfo(must(os.ReadFile(h.p.SessionJSON("early")))); err != nil || info.State != proto.StateStarting {
		t.Fatalf("state %q while the socket is bound", info.State)
	}
	replied := make(chan proto.InfoReply, 1)
	go func() {
		var ir proto.InfoReply
		if err := proto.Call(context.Background(), sock, proto.Request{Op: proto.OpInfo}, &ir); err != nil {
			t.Error(err)
		}
		replied <- ir
	}()
	select {
	case ir := <-replied:
		t.Fatalf("answered before ready: %+v", ir)
	case <-time.After(300 * time.Millisecond):
	}
	close(gate)
	select {
	case ir := <-replied:
		if ir.State != proto.StateReady || ir.Display != ":42" {
			t.Errorf("info %+v", ir)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no answer after ready")
	}
	h.waitReady()
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

func TestResizeOp(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	if err := h.call(proto.Request{Op: proto.OpResize, Width: 800, Height: 600}, &proto.Empty{}); err != nil {
		t.Fatal(err)
	}
	// session.json and the dashboard have the new size when the reply
	// arrives, without waiting for the poll.
	if info := h.sessionJSON(); info.Width != 800 || info.Height != 600 {
		t.Fatalf("session.json size %dx%d right after resize", info.Width, info.Height)
	}
	_, infos, _ := h.reg.snapshot()
	if last := infos[len(infos)-1]; last.Width != 800 || last.Height != 600 {
		t.Fatalf("last dashboard update %dx%d", last.Width, last.Height)
	}
	for _, sz := range [][2]int{{100, 80}, {319, 600}, {3841, 2160}, {0, 0}} {
		err := h.call(proto.Request{Op: proto.OpResize, Width: sz[0], Height: sz[1]}, &proto.Empty{})
		var re *proto.RemoteError
		if !errors.As(err, &re) || re.Code != proto.CodeBadRequest {
			t.Fatalf("resize %v: %v, want bad_request", sz, err)
		}
		if sz[0] > 0 && !strings.Contains(re.Message, "320x200") {
			t.Fatalf("resize %v message %q does not state the limits", sz, re.Message)
		}
	}
	h.call(proto.Request{Op: proto.OpStop}, &proto.Empty{})
	h.wait()
}

// A viewer can resize the desktop below the minimum through VNC; info
// reports the live size and the session restores the minimum.
func TestInfoLiveSizeAndMinimum(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	d := h.be.display()
	d.Resize(context.Background(), 1000, 700)
	var info proto.InfoReply
	if err := h.call(proto.Request{Op: proto.OpInfo}, &info); err != nil {
		t.Fatal(err)
	}
	if info.Width != 1000 || info.Height != 700 {
		t.Fatalf("info size %dx%d right after a resize, want 1000x700", info.Width, info.Height)
	}
	d.Resize(context.Background(), 100, 80)
	if err := h.call(proto.Request{Op: proto.OpInfo}, &info); err != nil {
		t.Fatal(err)
	}
	if info.Width != MinWidth || info.Height != MinHeight {
		t.Fatalf("info size %dx%d after a shrink to 100x80, want the minimum", info.Width, info.Height)
	}
	if w, hh, _ := d.Size(context.Background()); w != MinWidth || hh != MinHeight {
		t.Fatalf("desktop left at %dx%d", w, hh)
	}
	h.call(proto.Request{Op: proto.OpStop}, &proto.Empty{})
	h.wait()
}

// resize takes the input lock unless the requester holds it, and gives
// up with busy.
func TestResizeInputLock(t *testing.T) {
	var lockCalls atomic.Int32
	var blockLock atomic.Bool
	oldLock, oldHolds := lockInput, peerHoldsLock
	lockInput = func(ctx context.Context, t ctl.Target) (*ctl.InputLock, error) {
		lockCalls.Add(1)
		if blockLock.Load() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &ctl.InputLock{}, nil
	}
	var peerHolds atomic.Bool
	peerHoldsLock = func(int, string) bool { return peerHolds.Load() }
	t.Cleanup(func() { lockInput, peerHoldsLock = oldLock, oldHolds })

	h := newHarness(t, nil)
	h.waitReady()
	if err := h.call(proto.Request{Op: proto.OpResize, Width: 800, Height: 600}, nil); err != nil {
		t.Fatal(err)
	}
	if lockCalls.Load() != 1 {
		t.Errorf("lock taken %d times", lockCalls.Load())
	}
	peerHolds.Store(true)
	blockLock.Store(true)
	if err := h.call(proto.Request{Op: proto.OpResize, Width: 820, Height: 600}, nil); err != nil {
		t.Errorf("a requester holding the lock waited for it: %v", err)
	}
	peerHolds.Store(false)
	start := time.Now()
	err := h.call(proto.Request{Op: proto.OpResize, Width: 840, Height: 600}, nil)
	var re *proto.RemoteError
	if !errors.As(err, &re) || re.Code != proto.CodeBusy {
		t.Errorf("held lock: %v", err)
	}
	if d := time.Since(start); d > resizeLockWait+2*time.Second {
		t.Errorf("waited %v", d)
	}
	var info proto.InfoReply
	h.call(proto.Request{Op: proto.OpInfo}, &info)
	if info.Width != 820 {
		t.Errorf("a busy resize changed the size: %+v", info)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// The size poll on the main loop never waits for a resize in progress.
func TestPollSizeSkipsWhileResizing(t *testing.T) {
	s := tokenServer(t)
	s.sizeMu.Lock()
	done := make(chan struct{})
	go func() { s.pollSize(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("pollSize waited for sizeMu")
	}
	s.sizeMu.Unlock()
}

// The busy reply after the 3 s wait says it timed out, not that it was
// stopped.
func TestResizeBusyWording(t *testing.T) {
	err := fmt.Errorf("wrapped: %w", &ctl.WaitCancelledError{Session: "s", Holder: ctl.Holder{Identity: proto.Identity{PID: 42}, Command: "type"}, Err: context.DeadlineExceeded})
	msg := busyMessage(err)
	if !strings.Contains(msg, "type (pid 42)") || !strings.Contains(msg, "waited 3s and was not done") || strings.Contains(msg, "stopped while waiting") {
		t.Errorf("busy message %q", msg)
	}
	if msg := busyMessage(errors.New("held too long")); !strings.Contains(msg, "held too long") || !strings.Contains(msg, "was not done") {
		t.Errorf("other busy message %q", msg)
	}
}

// writeHolder puts a holder record into the harness session's input
// lock file, as a CLI killed while holding it leaves it.
func writeHolder(t *testing.T, h *harness, id proc.Identity) {
	t.Helper()
	b, _ := json.Marshal(ctl.Holder{Identity: id, Command: "key", Since: time.Now()})
	if err := os.WriteFile(filepath.Join(h.p.SessionDir(h.name), ctl.InputLockFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The session releases stuck input within a second of finding a holder
// record whose process is gone, and leaves a live holder alone.
func TestSessionReleasesLeftInput(t *testing.T) {
	var calls atomic.Int32
	old := releaseLeftInput
	releaseLeftInput = func(ctx context.Context, tg ctl.Target) (bool, error) {
		calls.Add(1)
		// As ctl.ReleaseLeftInput does: the record is cleared.
		return true, os.Truncate(filepath.Join(tg.SessionDir, ctl.InputLockFile), 0)
	}
	t.Cleanup(func() { releaseLeftInput = old })
	h := newHarness(t, nil)
	h.waitReady()

	live, liveDone := startProc(t, "sleep", "1000")
	lp, _ := procSys{}.Read(live.Process.Pid)
	writeHolder(t, h, lp.Identity)
	time.Sleep(time.Second)
	if n := calls.Load(); n != 0 {
		t.Fatalf("released %d times while the holder was alive", n)
	}
	live.Process.Kill()
	<-liveDone
	start := time.Now()
	eventually(t, "the release", func() bool { return calls.Load() == 1 })
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Errorf("released after %v", d)
	}
	time.Sleep(600 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Errorf("released %d times for one record", n)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// info carries the recent runs, so open-url can tell that the browser
// it started has exited.
func TestInfoHasRuns(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	var rr proto.RunReply
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "exit 3"}, Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, &rr); err != nil {
		t.Fatal(err)
	}
	var info proto.InfoReply
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		info = proto.InfoReply{}
		if err := h.call(proto.Request{Op: proto.OpInfo}, &info); err != nil {
			t.Fatal(err)
		}
		if len(info.Runs) == 1 && info.Runs[0].EndedAt != nil {
			break
		}
	}
	if len(info.Runs) != 1 || info.Runs[0].PID != rr.PID || info.Runs[0].ExitCode == nil || *info.Runs[0].ExitCode != 3 {
		t.Errorf("runs %+v", info.Runs)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}
