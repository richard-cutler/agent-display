package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

func TestParseInterleaved(t *testing.T) {
	a, _, _ := testApp()
	f := a.flags("click", "X Y")
	var s string
	var b int
	f.session(&s)
	f.IntVar(&b, "button", 1, "")
	pos, err := f.parse([]string{"10", "--button", "3", "20", "-s", "demo"})
	if err != nil || !slices.Equal(pos, []string{"10", "20"}) || b != 3 || s != "demo" {
		t.Errorf("%v %v %d %q", pos, err, b, s)
	}
	f = a.flags("type", "TEXT")
	pos, err = f.parse([]string{"--", "-not-a-flag", "--x"})
	if err != nil || !slices.Equal(pos, []string{"-not-a-flag", "--x"}) {
		t.Errorf("after --: %v %v", pos, err)
	}
	f = a.flags("type", "TEXT")
	if pos, err := f.parse([]string{"-"}); err != nil || !slices.Equal(pos, []string{"-"}) {
		t.Errorf("stdin dash: %v %v", pos, err)
	}
	f = a.flags("run", "-- CMD")
	var d bool
	f.BoolVar(&d, "detach", false, "")
	rest, err := f.parseHead([]string{"--detach", "--", "ls", "-l", "--x"})
	if err != nil || !d || !slices.Equal(rest, []string{"ls", "-l", "--x"}) {
		t.Errorf("run: %v %v", rest, err)
	}
	f = a.flags("x", "")
	if _, err := f.parse([]string{"--bogus"}); ExitCode(err) != proto.ExitUsage {
		t.Errorf("unknown flag: %v", err)
	}
}

func TestExitCodes(t *testing.T) {
	if ExitCode(nil) != 0 || ExitCode(errors.New("x")) != 1 ||
		ExitCode(&resolve.LookupError{Reason: "none"}) != proto.ExitNoSession ||
		ExitCode(proto.Exitf(proto.ExitHumanActive, "busy")) != 3 {
		t.Error("exit codes")
	}
	a, _, errb := testApp()
	if code := a.main([]string{"nope"}); code != proto.ExitUsage || errb.Len() == 0 {
		t.Errorf("unknown command: %d", code)
	}
	a, out, _ := testApp()
	if code := a.main([]string{"version"}); code != 0 || !bytes.Contains(out.Bytes(), []byte("agent-display")) {
		t.Errorf("version: %d %q", code, out)
	}
	for _, c := range commands {
		if c.run == nil {
			t.Errorf("%s has no handler", c.name)
		}
	}
}

func TestHelpListsCommands(t *testing.T) {
	a, out, _ := testApp()
	if code := a.main([]string{"help"}); code != 0 {
		t.Fatal(code)
	}
	for _, c := range commands {
		if got := strings.Contains(out.String(), "  "+c.name+" "); got == c.hidden {
			t.Errorf("%s: listed=%v hidden=%v", c.name, got, c.hidden)
		}
	}
	a, out, _ = testApp()
	if code := a.main([]string{"run", "-h"}); code != 0 || !strings.Contains(out.String(), "--detach") {
		t.Errorf("run -h: %d %q", code, out)
	}
	a, out, _ = testApp()
	if code := a.main([]string{"version", "--json"}); code != 0 {
		t.Fatal(code)
	}
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v["version"] == "" || v["novnc"] == "" || v["frontend"] == nil {
		t.Errorf("%v %q", err, out)
	}
}

func TestSessionFlagBeforeCommand(t *testing.T) {
	for _, c := range []struct {
		in, want []string
		code     int
	}{
		{[]string{"-s", "demo", "clip"}, []string{"clip", "-s", "demo"}, 0},
		{[]string{"--session", "demo", "click", "1", "2"}, []string{"click", "--session", "demo", "1", "2"}, 0},
		{[]string{"-s=demo", "windows", "--json"}, []string{"windows", "-s=demo", "--json"}, 0},
		{[]string{"--session=demo", "run", "--", "xterm"}, []string{"run", "--session=demo", "--", "xterm"}, 0},
		{[]string{"clip", "-s", "demo"}, []string{"clip", "-s", "demo"}, 0},
		{[]string{"-s", "demo", "list"}, nil, proto.ExitUsage},
		{[]string{"-s", "demo"}, nil, proto.ExitUsage},
		{[]string{"-s=demo"}, nil, proto.ExitUsage},
	} {
		got, err := sessionBefore(c.in)
		if code := ExitCode(err); code != c.code || (err == nil && !slices.Equal(got, c.want)) {
			t.Errorf("%q: %q %v, want %q", c.in, got, err, c.want)
		}
	}
}

func TestFlagUsageErrors(t *testing.T) {
	e := newTestEnv(t)
	a, _, errb := e.app()
	if code := a.main([]string{"-s", "a", "-s", "b", "shot"}); code != proto.ExitUsage || !strings.Contains(errb.String(), "once") {
		t.Errorf("-s twice: %d %q", code, errb)
	}
	a, _, errb = e.app()
	if code := a.main([]string{"-s", "Bad Name", "shot"}); code != proto.ExitUsage || !strings.Contains(errb.String(), "must match") {
		t.Errorf("bad name: %d %q", code, errb)
	}
	a, _, errb = e.app()
	if code := a.main([]string{"shot", "-o", "-"}); code != proto.ExitUsage || !strings.Contains(errb.String(), "-o -") {
		t.Errorf("shot -o -: %d %q", code, errb)
	}
	for _, size := range []string{"1x1", "3841x2160", "0x0"} {
		a, _, errb = e.app()
		swap(t, &checkDeps, func() error { t.Error("got past the size check"); return nil })
		if code := a.main([]string{"session", "--size", size}); code != proto.ExitUsage || !strings.Contains(errb.String(), "from 320x200 to 3840x2160") {
			t.Errorf("--size %s: %d %q", size, code, errb)
		}
	}
}

func TestOwnerPIDFlag(t *testing.T) {
	e := newTestEnv(t)
	swap(t, &checkDeps, func() error { t.Error("got past the flag check"); return nil })
	for _, v := range []string{"1", "0", "-5"} {
		a, _, errb := e.app()
		if code := a.main([]string{"session", "--owner-pid", v}); code != proto.ExitUsage || !strings.Contains(errb.String(), "--owner-pid") {
			t.Errorf("%s: %d %q", v, code, errb)
		}
	}
}

func TestSessionChecksDeps(t *testing.T) {
	e := newTestEnv(t)
	swap(t, &checkDeps, func() error {
		return errors.New("missing /usr/bin/xdotool; install with: sudo apt install xdotool")
	})
	a, out, errb := e.app()
	if code := a.main([]string{"session"}); code != proto.ExitFailure || !strings.Contains(errb.String(), "sudo apt install xdotool") || out.Len() != 0 {
		t.Errorf("%d %q %q", code, out, errb)
	}
	a, _, _ = e.app()
	if code := a.main([]string{"session", "--name", "Bad_Name"}); code != proto.ExitUsage {
		t.Errorf("bad name: %d", code)
	}
	a, _, _ = e.app()
	if code := a.main([]string{"session", "--size", "big"}); code != proto.ExitUsage {
		t.Errorf("bad size: %d", code)
	}
}

func TestMissingConfigOverride(t *testing.T) {
	e := newTestEnv(t)
	e.vars["AGENT_DISPLAY_CONFIG"] = filepath.Join(e.root, "nope.toml")
	useSession(t, e.session("demo"), nil)
	a, _, errb := e.app()
	if code := a.main([]string{"open"}); code != proto.ExitFailure || !strings.Contains(errb.String(), "AGENT_DISPLAY_CONFIG") {
		t.Errorf("%d %q", code, errb)
	}
}

// TestMissingConfigOverrideEverywhere: run and list refuse a missing
// AGENT_DISPLAY_CONFIG like the other commands.
func TestMissingConfigOverrideEverywhere(t *testing.T) {
	e := newTestEnv(t)
	e.vars["AGENT_DISPLAY_CONFIG"] = filepath.Join(e.root, "nope.toml")
	for _, args := range [][]string{{"list"}, {"run", "--", "true"}, {"stop", "demo"}} {
		a, _, errb := e.app()
		if code := a.main(args); code == 0 || !strings.Contains(errb.String(), "AGENT_DISPLAY_CONFIG") {
			t.Errorf("%q: %d %q", args, code, errb)
		}
	}
}

func TestUnsafeRuntimeDir(t *testing.T) {
	e := newTestEnv(t)
	if err := os.Chmod(e.p.Runtime, 0o755); err != nil {
		t.Fatal(err)
	}
	a, out, errb := e.app()
	if code := a.main([]string{"list"}); code != proto.ExitFailure || strings.Contains(out.String(), "no sessions") ||
		!strings.Contains(errb.String(), "runtime directory") {
		t.Errorf("list: %d %q %q", code, out, errb)
	}
	os.Chmod(e.p.Runtime, 0o700)
	a, _, errb = e.app()
	if code := a.main([]string{"list"}); code != 0 {
		t.Errorf("private: %d %q", code, errb)
	}
}

func TestStopSignalsForSession(t *testing.T) {
	got := stopSignals([]string{"session", "--name", "x"})
	for _, s := range []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT} {
		if !slices.Contains(got, s) {
			t.Errorf("session signals %v lack %v", got, s)
		}
	}
	// Other commands keep the default action for SIGHUP and SIGQUIT, and
	// `run` must not leave a handler that changes what CMD inherits.
	if got := stopSignals([]string{"run", "--", "session"}); slices.Contains(got, os.Signal(syscall.SIGHUP)) {
		t.Errorf("run signals %v", got)
	}
}

// TestSignalledMessage: a bare "context canceled" after a signal reads
// as what happened.
func TestSignalledMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := signalled(ctx, "click", context.Canceled)
	if err == nil || !strings.Contains(err.Error(), "click stopped by a signal before it finished; some of its input may have been sent") {
		t.Errorf("click: %v", err)
	}
	err = signalled(ctx, "shot", errors.New("screenshot: context canceled"))
	if err == nil || err.Error() != "shot stopped by a signal before it finished" {
		t.Errorf("shot: %v", err)
	}
	// Errors that explain themselves, and errors without a signal, stay.
	ie := &ctl.InterruptedError{What: "type", Unit: "characters", Done: 1, Upto: 1, Total: 2}
	if got := signalled(ctx, "type", fmt.Errorf("x: %w", errors.Join(ie, context.Canceled))); !errors.As(got, &ie) {
		t.Errorf("interrupted: %v", got)
	}
	if got := signalled(context.Background(), "shot", context.Canceled); got != context.Canceled {
		t.Errorf("no signal: %v", got)
	}
}

func TestStartingSession(t *testing.T) {
	e := newTestEnv(t)
	swap(t, &readyWait, 300*time.Millisecond)
	swap(t, &readyPoll, 10*time.Millisecond)
	s := e.session("demo")
	s.State, s.Display = proto.StateStarting, ""
	s = liveSession(t, e, s)

	// env never prints an empty DISPLAY: it waits, then fails.
	a, out, errb := e.app()
	start := time.Now()
	code := a.main([]string{"env", "-s", "demo"})
	if code != proto.ExitFailure || out.Len() != 0 || !strings.Contains(errb.String(), `session "demo" is still starting`) {
		t.Errorf("env: %d %q %q", code, out, errb)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Errorf("env gave up after %v", d)
	}
	// run fails before CMD with 125.
	a, _, errb = e.app()
	if code := a.main([]string{"run", "-s", "demo", "--", "true"}); code != proto.ExitRunFailed || !strings.Contains(errb.String(), "still starting") {
		t.Errorf("run: %d %q", code, errb)
	}
	// list shows the state and no display.
	a, out, _ = e.app()
	if code := a.main([]string{"list"}); code != 0 || !strings.Contains(out.String(), "demo  -        1600x900  starting") {
		t.Errorf("list: %d\n%s", code, out)
	}

	// Ready within the wait: env answers with the display.
	go func() {
		time.Sleep(50 * time.Millisecond)
		r := s
		r.State, r.Display = proto.StateReady, ":105"
		writeSessionJSON(t, e, r)
	}()
	a, out, errb = e.app()
	if code := a.main([]string{"env", "-s", "demo"}); code != 0 || !strings.Contains(out.String(), "export DISPLAY=':105'") {
		t.Errorf("env after ready: %d %q %q", code, out, errb)
	}
}

func TestAwaitReadySessionEnds(t *testing.T) {
	swap(t, &readyPoll, time.Millisecond)
	s := proto.SessionInfo{Name: "demo", State: proto.StateStarting}
	_, err := awaitReady(context.Background(), s, func() (proto.SessionInfo, error) {
		return proto.SessionInfo{}, &resolve.LookupError{Reason: "no session named \"demo\""}
	})
	if err == nil || !strings.Contains(err.Error(), "ended while starting") || ExitCode(err) != proto.ExitFailure {
		t.Errorf("%v", err)
	}
	ready := proto.SessionInfo{Name: "demo", State: proto.StateReady, Display: ":1"}
	if got, err := awaitReady(context.Background(), ready, nil); err != nil || got.Display != ready.Display {
		t.Errorf("ready: %v", err)
	}
}
