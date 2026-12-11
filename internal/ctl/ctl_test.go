package ctl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// fakeRunner records tool calls and answers them from a function.
type fakeRunner struct {
	mu    sync.Mutex
	calls [][]string
	reply func(argv []string) ([]byte, error)
}

func (f *fakeRunner) run(_ context.Context, _ Target, _ io.Reader, name string, args ...string) ([]byte, error) {
	argv := append([]string{name}, args...)
	f.mu.Lock()
	f.calls = append(f.calls, argv)
	f.mu.Unlock()
	if f.reply == nil {
		return nil, nil
	}
	return f.reply(argv)
}

func (f *fakeRunner) argvs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, c := range f.calls {
		s = append(s, strings.Join(c, " "))
	}
	return s
}

// useFake swaps the tool runner for the test.
func useFake(t *testing.T, reply func(argv []string) ([]byte, error)) *fakeRunner {
	t.Helper()
	f := &fakeRunner{reply: reply}
	old := run
	run = f.run
	t.Cleanup(func() { run = old })
	return f
}

var tgt = Target{Name: "demo", Display: ":101", XAuthority: "/x/Xauthority"}

func TestInputArgv(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		do   func() error
		want string
	}{
		{func() error { return Click(ctx, tgt, 10, 20, 0, false) }, "xdotool mousemove 10 20 click 1"},
		{func() error { return Click(ctx, tgt, 10, 20, 3, false) }, "xdotool mousemove 10 20 click 3"},
		{func() error { return Click(ctx, tgt, -1, 5, 1, true) }, "xdotool mousemove -1 5 click --repeat 2 --delay 80 1"},
		{func() error { return Move(ctx, tgt, 7, 8) }, "xdotool mousemove 7 8"},
		{func() error { return Type(ctx, tgt, "-hello world") }, "xdotool type --delay 12 -- -hello world"},
		{func() error { return Key(ctx, tgt, []string{"ctrl+l", "Return"}) }, "xdotool key --delay 40 -- ctrl+l Return"},
		{func() error { return Scroll(ctx, tgt, 1, 2, 0, 3) }, "xdotool mousemove 1 2 click --repeat 3 --delay 20 5"},
		{func() error { return Scroll(ctx, tgt, 1, 2, 0, -3) }, "xdotool mousemove 1 2 click --repeat 3 --delay 20 4"},
		{func() error { return Scroll(ctx, tgt, 1, 2, -2, 0) }, "xdotool mousemove 1 2 click --repeat 2 --delay 20 6"},
		{func() error { return Scroll(ctx, tgt, 1, 2, 500, -500) }, "xdotool mousemove 1 2 click --repeat 100 --delay 20 4 click --repeat 100 --delay 20 7"},
		{func() error { return Scroll(ctx, tgt, 1, 2, 0, 0) }, "xdotool mousemove 1 2"},
		{func() error { return Focus(ctx, tgt, "0x00c00003") }, "xprop -root -notype _NET_CLIENT_LIST|wmctrl -i -a 0x00c00003"},
		{func() error { return Focus(ctx, tgt, "12583043") }, "xprop -root -notype _NET_CLIENT_LIST|wmctrl -i -a 12583043"},
	}
	for _, c := range cases {
		f := useFake(t, func(argv []string) ([]byte, error) {
			if argv[0] == "xprop" {
				return []byte("_NET_CLIENT_LIST: window id # 0xc00003, 0xc00083\n"), nil
			}
			return nil, nil
		})
		if err := c.do(); err != nil {
			t.Errorf("%s: %v", c.want, err)
			continue
		}
		if got := f.argvs(); !slices.Equal(got, strings.Split(c.want, "|")) {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

func TestInputRefusals(t *testing.T) {
	ctx := context.Background()
	f := useFake(t, nil)
	keys := make([]string, MaxKeys)
	for i := range keys {
		keys[i] = "a"
	}
	if err := Key(ctx, tgt, keys); err != nil {
		t.Errorf("%d keys: %v", MaxKeys, err)
	}
	if err := Type(ctx, tgt, strings.Repeat("a", MaxTypeBytes)); err != nil {
		t.Errorf("%d bytes: %v", MaxTypeBytes, err)
	}
	f.calls = nil
	bad := []struct {
		name string
		err  error
	}{
		{"button 4", Click(ctx, tgt, 1, 1, 4, false)},
		{"button -1", Click(ctx, tgt, 1, 1, -1, false)},
		{"no keys", Key(ctx, tgt, nil)},
		{"65 keys", Key(ctx, tgt, append(keys, "a"))},
		{"empty key", Key(ctx, tgt, []string{"a", ""})},
		{"option as key", Key(ctx, tgt, []string{"--window", "1"})},
		{"dash key", Key(ctx, tgt, []string{"-"})},
		{"long key", Key(ctx, tgt, []string{strings.Repeat("a", 65)})},
		{"long text", Type(ctx, tgt, strings.Repeat("a", MaxTypeBytes+1))},
		{"bad utf-8", Type(ctx, tgt, "\xff")},
		{"focus ; rm", Focus(ctx, tgt, "; rm")},
		{"focus 0x", Focus(ctx, tgt, "0x")},
		{"focus abc", Focus(ctx, tgt, "abc")},
		{"focus -1", Focus(ctx, tgt, "-1")},
		{"focus 0xzz", Focus(ctx, tgt, "0xzz")},
		{"focus --help", Focus(ctx, tgt, "--help")},
		{"no display", Move(ctx, Target{}, 1, 1)},
	}
	for _, b := range bad {
		if b.err == nil {
			t.Errorf("%s accepted", b.name)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("tools ran for refused input: %q", f.argvs())
	}
	if err := Type(ctx, tgt, ""); err != nil || len(f.calls) != 0 {
		t.Errorf("empty text: %v %q", err, f.argvs())
	}
}

// writeTool writes an executable shell script and points Tools[name] at
// it for the test.
func writeTool(t *testing.T, name, script string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	old, had := Tools[name]
	Tools[name] = p
	t.Cleanup(func() {
		if had {
			Tools[name] = old
		} else {
			delete(Tools, name)
		}
	})
}

func TestTool(t *testing.T) {
	ctx := context.Background()
	t.Setenv("SECRET_VAR", "leak")
	t.Setenv("DISPLAY", ":0")
	writeTool(t, "xdotool", `env | sort; echo "args:$*"; cat`)
	out, err := Tool(ctx, tgt, strings.NewReader("stdin-text"), "xdotool", "a b", "c")
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	for _, want := range []string{"DISPLAY=:101\n", "XAUTHORITY=/x/Xauthority\n", "PATH=/usr/bin:/bin\n", "HOME=" + home + "\n", "args:a b c\n", "stdin-text"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"SECRET_VAR", "DISPLAY=:0"} {
		if strings.Contains(string(out), bad) {
			t.Errorf("caller's %s leaked:\n%s", bad, out)
		}
	}

	writeTool(t, "wmctrl", "echo partial; echo 'Cannot get client list properties.' >&2; echo second line >&2; exit 1")
	out, err = Tool(ctx, tgt, nil, "wmctrl", "-lpGx")
	if err == nil || err.Error() != "wmctrl: Cannot get client list properties. second line" || string(out) != "partial\n" {
		t.Errorf("failure: %q %v", out, err)
	}
	writeTool(t, "xprop", "exit 3")
	if _, err := Tool(ctx, tgt, nil, "xprop"); err == nil || err.Error() != "xprop: exit status 3" {
		t.Errorf("silent failure: %v", err)
	}
	writeTool(t, "xclip", "head -c 3000000 /dev/zero; head -c 10000 /dev/zero >&2; exit 1")
	out, err = Tool(ctx, tgt, nil, "xclip")
	if len(out) != MaxToolStdout || err == nil || len(err.Error()) > MaxToolStderr+len("xclip: ") {
		t.Errorf("caps: stdout %d, err %d", len(out), len(err.Error()))
	}
	if _, err := Tool(ctx, tgt, nil, "sh", "-c", "true"); err == nil {
		t.Error("a tool not in Tools ran")
	}
	if _, err := Tool(ctx, Target{}, nil, "xprop"); err == nil {
		t.Error("ran without a display")
	}

	writeTool(t, "xwininfo", "sleep 5")
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Tool(cctx, tgt, nil, "xwininfo"); err == nil || time.Since(start) > 4*time.Second {
		t.Errorf("deadline: %v after %v", err, time.Since(start))
	}

	// A tool that leaves a child holding stdout (as xclip -i does) must
	// not block Tool past toolWaitDelay.
	writeTool(t, "xdotool", "sleep 4 & echo done")
	start = time.Now()
	out, _ = Tool(ctx, tgt, nil, "xdotool")
	if time.Since(start) > toolWaitDelay+time.Second || !strings.HasPrefix(string(out), "done") {
		t.Errorf("forked child: %q after %v", out, time.Since(start))
	}
}

// fakeSession serves a control socket with h and returns the Target that
// points at it.
func fakeSession(t *testing.T, h proto.Handler) Target {
	t.Helper()
	// Under /tmp, not $TMPDIR: a socket path must fit in 107 bytes.
	dir := testutil.ShortTempDir(t)
	sock := filepath.Join(dir, "control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { proto.Serve(ctx, l, h, nil); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	tg := tgt
	tg.ControlSocket = sock
	tg.SessionDir = dir
	return tg
}

func TestCheckInput(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	active, asked := false, 0
	tg := fakeSession(t, func(ctx context.Context, req proto.Request) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if req.Op != proto.OpInfo {
			return nil, errors.New("unexpected op " + req.Op)
		}
		return proto.InfoReply{SessionInfo: proto.SessionInfo{Name: "demo"}, HumanActive: active}, nil
	})
	if err := CheckInput(ctx, tg, false); err != nil {
		t.Fatalf("idle: %v", err)
	}
	mu.Lock()
	active = true
	mu.Unlock()
	err := CheckInput(ctx, tg, false)
	var ee *proto.ExitError
	if !errors.As(err, &ee) || ee.Code != proto.ExitHumanActive || err.Error() != proto.HumanActiveMessage {
		t.Fatalf("active: %v", err)
	}
	if ok, ask, err := HumanActive(ctx, tg); !ok || ask != nil || err != nil {
		t.Errorf("HumanActive: %v %v %v", ok, ask, err)
	}
	mu.Lock()
	before := asked
	mu.Unlock()
	if err := CheckInput(ctx, tg, true); err != nil {
		t.Errorf("force: %v", err)
	}
	mu.Lock()
	if asked != before {
		t.Error("force still asked the session")
	}
	mu.Unlock()
	tg.ControlSocket = filepath.Join(t.TempDir(), "none.sock")
	if err := CheckInput(ctx, tg, false); err == nil || errors.As(err, &ee) {
		t.Errorf("no session: %v", err)
	}
}

func TestFocusNoWindow(t *testing.T) {
	ctx := context.Background()
	f := useFake(t, func(argv []string) ([]byte, error) {
		switch argv[0] {
		case "xprop":
			return []byte("_NET_CLIENT_LIST: window id # 0x400001\n"), nil
		case "wmctrl":
			return nil, errors.New("wmctrl: X Error of failed request:  BadWindow (invalid Window parameter)")
		}
		return nil, nil
	})
	for _, id := range []string{"0xdead", "57005"} {
		err := Focus(ctx, tgt, id)
		var re *proto.RemoteError
		if !errors.As(err, &re) || re.Code != proto.CodeNoWindow || !strings.HasPrefix(re.Message, "no window with id "+id) {
			t.Errorf("%s: %#v", id, err)
		}
	}
	if got := f.argvs(); len(got) != 2 {
		t.Errorf("wmctrl ran for a missing window: %q", got)
	}
	// Listed, but gone by the time wmctrl runs.
	err := Focus(ctx, tgt, "0x400001")
	var re *proto.RemoteError
	if !errors.As(err, &re) || re.Code != proto.CodeNoWindow {
		t.Errorf("BadWindow: %#v", err)
	}
}

func TestToolEnvLocale(t *testing.T) {
	env := toolEnv(tgt)
	for _, want := range []string{"LANG=C.UTF-8", "LC_ALL=C.UTF-8", "DISPLAY=:101", "XAUTHORITY=/x/Xauthority"} {
		if !slices.Contains(env, want) {
			t.Errorf("tool env %q lacks %s", env, want)
		}
	}
}

// optsRunner records the toolOpts each call gets and can write stderr.
func optsRunner(t *testing.T, stderr string, err error) *[]toolOpts {
	t.Helper()
	var got []toolOpts
	old := run
	run = func(ctx context.Context, _ Target, _ io.Reader, name string, args ...string) ([]byte, error) {
		o, _ := ctx.Value(toolOptsKey{}).(toolOpts)
		got = append(got, o)
		if o.stderr != nil {
			*o.stderr = stderr
		}
		return nil, err
	}
	t.Cleanup(func() { run = old })
	return &got
}

func TestTypeAndKeyTimeouts(t *testing.T) {
	ctx := context.Background()
	got := optsRunner(t, "", nil)
	old := openKeymap
	t.Cleanup(func() { openKeymap = old })
	var log []string
	openKeymap = func(context.Context, Target) (keymapper, error) {
		return &fakeKeymap{syms: map[uint32]bool{0xe9: true}, spares: 4, log: &log}, nil
	}
	big := strings.Repeat("é", MaxTypeBytes/2)
	if err := Type(ctx, tgt, big); err != nil {
		t.Fatal(err)
	}
	if err := Key(ctx, tgt, make64("a")); err != nil {
		t.Fatal(err)
	}
	// 16 KiB of ASCII takes about 105 s at xdotool's rate.
	if d := TypeTimeout(strings.Repeat("a", MaxTypeBytes)); d < 150*time.Second {
		t.Errorf("type timeout for %d bytes is %v", MaxTypeBytes, d)
	}
	// One xdotool run per typeChunk characters, each with its own
	// timeout, then the key call.
	n := len(*got)
	if n != (MaxTypeBytes/2+typeChunk-1)/typeChunk+1 || (*got)[0].timeout != TypeTimeout(strings.Repeat("é", typeChunk)) ||
		(*got)[n-1].timeout != KeyTimeout(MaxKeys) || KeyTimeout(MaxKeys) <= ToolTimeout {
		t.Errorf("timeouts %+v", *got)
	}

	optsRunner(t, "", &TimeoutError{Tool: "xdotool", Timeout: time.Minute})
	err := Type(ctx, tgt, "hello")
	var te *TimeoutError
	if !errors.As(err, &te) || !strings.Contains(err.Error(), "some of the 5 characters may have been typed") {
		t.Errorf("type timeout: %v", err)
	}
}

func make64(k string) []string {
	keys := make([]string, MaxKeys)
	for i := range keys {
		keys[i] = k
	}
	return keys
}

func TestKeyUnknownName(t *testing.T) {
	ctx := context.Background()
	optsRunner(t, "(symbol) No such key name 'NotAKey'. Ignoring it.\n(symbol) No such key name 'NotAKey'. Ignoring it.\n", nil)
	err := Key(ctx, tgt, []string{"NotAKey", "Return"})
	if err == nil || !strings.Contains(err.Error(), `key name "NotAKey", so`) {
		t.Errorf("unknown key: %v", err)
	}
	optsRunner(t, "", nil)
	if err := Key(ctx, tgt, []string{"Return"}); err != nil {
		t.Errorf("known key: %v", err)
	}
}

func TestToolTimeoutError(t *testing.T) {
	// /usr/bin/xdotool may be missing on the host; any tool path works
	// for the timeout as long as it runs long enough.
	if _, err := os.Stat("/bin/sleep"); err != nil {
		t.Skip("no /bin/sleep")
	}
	old := Tools["xdotool"]
	Tools["xdotool"] = "/bin/sleep"
	t.Cleanup(func() { Tools["xdotool"] = old })
	start := time.Now()
	_, err := Tool(withToolOpts(context.Background(), toolOpts{timeout: 100 * time.Millisecond}), tgt, nil, "xdotool", "5")
	var te *TimeoutError
	if !errors.As(err, &te) || te.Timeout != 100*time.Millisecond || time.Since(start) > 4*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

// A long Type asks between chunks whether the human started using the
// desktop and stops with exit code 3 and exact counts if so.
func TestTypeStopsForHuman(t *testing.T) {
	old := typeChunk
	t.Cleanup(func() { typeChunk = old })
	typeChunk = 4
	f := useFake(t, func([]string) ([]byte, error) { return nil, nil })
	asks := 0
	o := TypeOptions{HumanActive: func(context.Context) (bool, *proto.Ask, error) { asks++; return asks == 2, nil, nil }}
	err := TypeWith(context.Background(), lockTarget(t), "abcdefghijklmnopq", o)
	var ie *InterruptedError
	if !errors.As(err, &ie) || !ie.Human || ie.Done != 8 || ie.Total != 17 || ie.ExitCode() != proto.ExitHumanActive {
		t.Fatalf("type: %#v", err)
	}
	if !strings.Contains(err.Error(), "the first 8 of 17 characters were sent, the rest were not") {
		t.Errorf("message %q", err)
	}
	if len(f.calls) != 2 || asks != 2 {
		t.Errorf("xdotool calls %q, asks %d", f.calls, asks)
	}

	// An error from the check doesn't stop typing; neither does no check.
	f.calls = nil
	o = TypeOptions{HumanActive: func(context.Context) (bool, *proto.Ask, error) { return true, nil, errors.New("no session") }}
	if err := TypeWith(context.Background(), lockTarget(t), "abcdefghij", o); err != nil || len(f.calls) != 3 {
		t.Errorf("check errors: %v, calls %q", err, f.calls)
	}

	// The human stopping a keymap segment still clears its keycodes.
	var log []string
	fakeKeymapFor(t, &fakeKeymap{syms: map[uint32]bool{}, spares: 4, log: &log})
	f.calls = nil
	asks = 0
	o = TypeOptions{HumanActive: func(context.Context) (bool, *proto.Ask, error) { asks++; return true, nil, nil }}
	err = TypeWith(context.Background(), lockTarget(t), "ééééé", o)
	if !errors.As(err, &ie) || !ie.Human || ie.Done != 4 {
		t.Fatalf("keymap type: %v", err)
	}
	if !slices.Contains(log, "unbind 1") {
		t.Errorf("keymap calls %q", log)
	}
}

// A Type stopped by an ask that opened says a person was asked and
// quotes the question, with exit code 3.
func TestTypeStopsForAsk(t *testing.T) {
	old := typeChunk
	t.Cleanup(func() { typeChunk = old })
	typeChunk = 4
	useFake(t, func([]string) ([]byte, error) { return nil, nil })
	ask := &proto.Ask{Message: "Enter the\n2FA code"}
	o := TypeOptions{HumanActive: func(context.Context) (bool, *proto.Ask, error) { return true, ask, nil }}
	err := TypeWith(context.Background(), lockTarget(t), "abcdefgh", o)
	var ie *InterruptedError
	if !errors.As(err, &ie) || !ie.Human || ie.Done != 4 || ie.ExitCode() != proto.ExitHumanActive {
		t.Fatalf("type: %#v", err)
	}
	want := `type stopped because a person was asked "Enter the 2FA code": the first 4 of 8 characters were sent, the rest were not`
	if !strings.HasPrefix(err.Error(), want) || strings.Contains(err.Error(), "started using") {
		t.Errorf("message %q", err)
	}
}

func TestChunks(t *testing.T) {
	if got := chunks("aé€日bc", 2); !slices.Equal(got, []string{"aé", "€日", "bc"}) {
		t.Errorf("chunks %q", got)
	}
	if got := chunks("abc", 5); !slices.Equal(got, []string{"abc"}) {
		t.Errorf("chunks %q", got)
	}
	if got := chunks("", 5); len(got) != 0 {
		t.Errorf("chunks %q", got)
	}
}

// A tool started by a CLI process that is killed with SIGKILL dies
// too, so a killed `type` stops typing.
func TestToolDiesWithCaller(t *testing.T) {
	if pidFile := os.Getenv("CTL_TOOL_HELPER_PIDFILE"); pidFile != "" {
		Tools["xdotool"] = "/bin/sh"
		_, err := Tool(context.Background(), tgt, nil, "xdotool", "-c", `echo $$ > "$0.tmp" && mv "$0.tmp" "$0" && exec sleep 60`, pidFile)
		fmt.Println(err)
		os.Exit(0)
	}
	if runtime.GOOS != "linux" {
		t.Skip("needs a parent death signal, which only Linux has (proc.SetParentDeathSignal)")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command(os.Args[0], "-test.run=^TestToolDiesWithCaller$")
	cmd.Env = append(os.Environ(), "CTL_TOOL_HELPER_PIDFILE="+pidFile)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	var child proc.Identity
	for deadline := time.Now().Add(10 * time.Second); ; {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			p, err := proc.Host.Read(pid)
			if err != nil {
				t.Fatal(err)
			}
			child = proc.Identity{PID: pid, Start: p.Start}
			t.Cleanup(func() {
				// Only if the test failed: the tool outlived the helper.
				if proc.Alive(proc.Host, child) {
					_ = syscall.Kill(child.PID, syscall.SIGKILL)
				}
			})
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the helper's tool never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The helper is this test's own child.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	for deadline := time.Now().Add(2 * time.Second); proc.Alive(proc.Host, child); {
		if time.Now().After(deadline) {
			t.Fatalf("tool pid %d still running 2 s after its caller was killed", child.PID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A chunk never ends before a combining mark, a variation selector or
// inside a ZWJ sequence or a flag, and the chunks put back together are
// the text.
func TestChunksKeepCharactersWhole(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want []string
	}{
		{"abcd", 2, []string{"ab", "cd"}},
		{"aéb", 2, []string{"aé", "b"}}, // e + combining acute
		{"a❤️b", 2, []string{"a❤️", "b"}}, // heart + VS16
		{"a\U0001F468‍\U0001F469‍\U0001F467b", 2, []string{"a\U0001F468‍\U0001F469‍\U0001F467", "b"}},
		{"a\U0001F44D\U0001F3FDb", 2, []string{"a\U0001F44D\U0001F3FD", "b"}},                                     // thumbs up + skin tone
		{"\U0001F1EB\U0001F1F7\U0001F1E9\U0001F1EA", 1, []string{"\U0001F1EB\U0001F1F7", "\U0001F1E9\U0001F1EA"}}, // two flags
		{"x\U0001F1EB\U0001F1F7", 2, []string{"x\U0001F1EB\U0001F1F7"}},
		{"\u0915\u094d\u0937a", 1, []string{"\u0915\u094d", "\u0937", "a"}}, // virama is a mark; the next consonant starts a new rune
	} {
		got := chunks(c.in, c.n)
		if !slices.Equal(got, c.want) {
			t.Errorf("chunks(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
		if strings.Join(got, "") != c.in {
			t.Errorf("%q: chunks lose text", c.in)
		}
	}
}

// A long run of combining marks is still cut into pieces of at most
// maxChunk runes.
func TestChunksCapCombiningRun(t *testing.T) {
	in := "a" + strings.Repeat("\u0301", 5000) + "b"
	got := chunks(in, 200)
	if strings.Join(got, "") != in || len(got) < 5000/maxChunk {
		t.Fatalf("%d pieces", len(got))
	}
	for _, c := range got {
		if n := utf8.RuneCountInString(c); n > maxChunk {
			t.Errorf("a piece of %d runes", n)
		}
	}
}
