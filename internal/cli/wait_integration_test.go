//go:build integration

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// detach runs `run --detach -- argv` on the session and returns the
// program's pid.
func detach(t *testing.T, bin string, env []string, name string, argv ...string) int {
	t.Helper()
	code, out, errb := cli(t, bin, env, "", append([]string{"-s", name, "run", "--detach", "--"}, argv...)...)
	if code != 0 {
		t.Fatalf("run --detach %q: exit %d: %s", argv, code, errb)
	}
	f := strings.Fields(out)
	if len(f) < 2 || f[0] != "pid" {
		t.Fatalf("run --detach printed %q", out)
	}
	pid, err := strconv.Atoi(f[1])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// waitFor runs wait on the session and returns its exit status, stdout
// and stderr.
func waitFor(t *testing.T, bin string, env []string, name string, args ...string) (int, string, string) {
	t.Helper()
	return cli(t, bin, env, "", append([]string{"-s", name, "wait"}, args...)...)
}

// windowID returns the id of the one window the windows output names.
func windowID(t *testing.T, out string) string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimPrefix(line, "| ")
		if strings.HasPrefix(line, "0x") {
			return strings.Fields(line)[0]
		}
	}
	t.Fatalf("no window in %q", out)
	return ""
}

// The window conditions against a real desktop: appear, active, a
// timeout that names the windows, gone, and the program's exit.
func TestWaitWindowOnSession(t *testing.T) {
	bin, env := realSession(t, "waitwin")
	pid := detach(t, bin, env, "waitwin", "xterm", "-T", "wait target", "-geometry", "40x10+100+100")
	code, out, errb := waitFor(t, bin, env, "waitwin", "--window", "^wait target$", "--class", `(?i)^xterm\.`, "--timeout", "20s")
	if code != 0 {
		t.Fatalf("--window: exit %d: %s", code, errb)
	}
	if !strings.Contains(out, "wait target") || !strings.Contains(out, "<<<agent-display untrusted") {
		t.Errorf("--window printed:\n%s", out)
	}
	id := windowID(t, out)
	// A second window takes the focus; focusing the first makes it
	// active.
	other := detach(t, bin, env, "waitwin", "xterm", "-T", "other window", "-geometry", "40x10+500+100")
	if code, _, errb := waitFor(t, bin, env, "waitwin", "--window", "^other window$", "--active", "--timeout", "20s"); code != 0 {
		t.Fatalf("the new window never became active: exit %d: %s", code, errb)
	}
	if code, _, errb := cli(t, bin, env, "", "-s", "waitwin", "focus", id); code != 0 {
		t.Fatalf("focus: exit %d: %s", code, errb)
	}
	if code, out, errb := waitFor(t, bin, env, "waitwin", "--window", "^wait target$", "--active", "--json", "--raw", "--timeout", "10s"); code != 0 || !strings.Contains(out, `"focused":true`) {
		t.Errorf("--active after focus: exit %d, %s: %s", code, out, errb)
	}
	code, _, errb = waitFor(t, bin, env, "waitwin", "--window", "^no such window$", "--timeout", "500ms")
	if code != 6 || !strings.Contains(errb, "the session's windows now:") || !strings.Contains(errb, "| ") || !strings.Contains(errb, "wait target") {
		t.Errorf("timeout: exit %d:\n%s", code, errb)
	}
	if err := syscall.Kill(other, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if code, out, errb := waitFor(t, bin, env, "waitwin", "--window", "^other window$", "--gone", "--timeout", "10s"); code != 0 || out != "" {
		t.Errorf("--gone: exit %d, %q: %s", code, out, errb)
	}
	if code, out, errb := waitFor(t, bin, env, "waitwin", "--exit", strconv.Itoa(other), "--timeout", "10s"); code != 0 || out != fmt.Sprintf("pid %d killed by signal SIGKILL\n", other) {
		t.Errorf("--exit after SIGKILL: exit %d, %q: %s", code, out, errb)
	}
	// xterm catches SIGTERM and exits with status 15.
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code, out, errb := waitFor(t, bin, env, "waitwin", "--exit", strconv.Itoa(pid), "--timeout", "10s"); code != 0 || out != fmt.Sprintf("pid %d exited with status 15\n", pid) {
		t.Errorf("--exit after SIGTERM: exit %d, %q: %s", code, out, errb)
	}
}

// --exit reports a detached program's exit status, and times out while
// it runs.
func TestWaitExitOnSession(t *testing.T) {
	bin, env := realSession(t, "waitexit")
	pid := detach(t, bin, env, "waitexit", "sh", "-c", "sleep 1; exit 3")
	code, out, errb := waitFor(t, bin, env, "waitexit", "--exit", strconv.Itoa(pid), "--timeout", "200ms")
	if code != 6 || !strings.Contains(errb, "it is still running") {
		t.Errorf("while running: exit %d, %q: %s", code, out, errb)
	}
	code, out, errb = waitFor(t, bin, env, "waitexit", "--exit", strconv.Itoa(pid), "--json", "--timeout", "10s")
	var got waitExitJSON
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.ExitCode == nil || *got.ExitCode != 3 || !got.Exited {
		t.Errorf("exit %d, %s (%v): %s", code, out, err, errb)
	}
	if code, _, errb := waitFor(t, bin, env, "waitexit", "--exit", "1"); code != 1 || !strings.Contains(errb, `is not a program that session "waitexit" tracks`) {
		t.Errorf("untracked pid: exit %d: %s", code, errb)
	}
}

// A blinking xterm caret doesn't keep --settle from settling, though
// every blink is a change on the screen.
func TestWaitSettleBlinkingCaret(t *testing.T) {
	bin, env := realSession(t, "waitsettle")
	detach(t, bin, env, "waitsettle", "xterm", "-T", "blink", "-bc", "-bcn", "200", "-bcf", "200", "-geometry", "60x15+50+50")
	if code, _, errb := waitFor(t, bin, env, "waitsettle", "--window", "^blink$", "--active", "--timeout", "20s"); code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	start := time.Now()
	code, out, errb := waitFor(t, bin, env, "waitsettle", "--settle", "1500ms", "--json", "--timeout", "20s")
	if code != 0 {
		t.Fatalf("--settle with a blinking caret: exit %d: %s", code, errb)
	}
	t.Logf("settled after %v: %s", time.Since(start), out)
	// Every blink counts with --min-pixels 1, so it never settles.
	code, _, errb = waitFor(t, bin, env, "waitsettle", "--settle", "1500ms", "--min-pixels", "1", "--timeout", "3s")
	if code != 6 || !strings.Contains(errb, "it last changed") {
		t.Errorf("--min-pixels 1: exit %d: %s", code, errb)
	}
}

// --change sees an xdotool action, with the screen at the start or a
// shot as the baseline.
func TestWaitChangeOnSession(t *testing.T) {
	bin, env := realSession(t, "waitchange")
	detach(t, bin, env, "waitchange", "xterm", "-T", "change", "-geometry", "80x24+0+0")
	if code, _, errb := waitFor(t, bin, env, "waitchange", "--window", "^change$", "--active", "--timeout", "20s"); code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if code, _, errb := waitFor(t, bin, env, "waitchange", "--settle", "500ms", "--timeout", "10s"); code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	// Nothing happens: a timeout that says so.
	code, _, errb := waitFor(t, bin, env, "waitchange", "--change", "--timeout", "1s")
	if code != 6 || !strings.Contains(errb, "nothing changed") {
		t.Errorf("idle --change: exit %d: %s", code, errb)
	}
	base := filepath.Join(t.TempDir(), "base.png")
	if code, _, errb := cli(t, bin, env, "", "-s", "waitchange", "shot", "-o", base); code != 0 {
		t.Fatalf("shot: exit %d: %s", code, errb)
	}
	// A fresh shot is the screen as it is, so nothing differs from it.
	if code, out, errb := waitFor(t, bin, env, "waitchange", "--change", "--from", base, "--json", "--timeout", "1s"); code != 6 {
		t.Errorf("--from a fresh shot: exit %d, %s: %s", code, out, errb)
	} else {
		t.Logf("--from a fresh shot: %s", out)
	}
	type result struct {
		code      int
		out, errb string
	}
	done := make(chan result, 1)
	go func() {
		code, out, errb := waitFor(t, bin, env, "waitchange", "--change", "--json", "--timeout", "20s")
		done <- result{code, out, errb}
	}()
	time.Sleep(time.Second)
	if code, _, errb := cli(t, bin, env, "", "-s", "waitchange", "type", "ls -la /usr\n"); code != 0 {
		t.Fatalf("type: exit %d: %s", code, errb)
	}
	r := <-done
	if r.code != 0 || !strings.Contains(r.out, `"changed_pixels"`) {
		t.Errorf("--change after typing: exit %d, %s: %s", r.code, r.out, r.errb)
	}
	// The screen now differs from the shot, so --from returns at once.
	start := time.Now()
	if code, out, errb := waitFor(t, bin, env, "waitchange", "--change", "--from", base, "--json", "--timeout", "10s"); code != 0 || time.Since(start) > 5*time.Second {
		t.Errorf("--from after typing: exit %d after %v, %s: %s", code, time.Since(start), out, errb)
	}
	// A region the typing didn't touch saw no change.
	code, _, errb = waitFor(t, bin, env, "waitchange", "--change", "--from", base, "--region", "1000,600,200,200", "--timeout", "1s")
	if code != 6 {
		t.Errorf("--from in an untouched region: exit %d: %s", code, errb)
	}
	small := filepath.Join(t.TempDir(), "small.png")
	if code, _, errb := cli(t, bin, env, "", "-s", "waitchange", "shot", "--max-width", "400", "-o", small); code != 0 {
		t.Fatalf("shot: exit %d: %s", code, errb)
	}
	if code, _, errb := waitFor(t, bin, env, "waitchange", "--change", "--from", small); code != 2 || !strings.Contains(errb, "but the desktop is") {
		t.Errorf("--from a scaled shot: exit %d: %s", code, errb)
	}
	if code, _, errb := waitFor(t, bin, env, "waitchange", "--settle", "1s", "--region", "0,0,5000,10"); code != 2 || !strings.Contains(errb, "not inside the") {
		t.Errorf("--region off the desktop: exit %d: %s", code, errb)
	}
}

// TestCaretBlinkPixels measures how many pixels one update changes
// while only a text caret blinks, for the --min-pixels default. It
// logs the sizes (go test -v) and fails when one reaches the default.
func TestCaretBlinkPixels(t *testing.T) {
	bin, env := realSession(t, "caret")
	target := ctl.Target{Name: "caret", VNCSocket: filepath.Join(envGet(env, "XDG_RUNTIME_DIR"), "agent-display", "sessions", "caret", "vnc.sock"), MaxWidth: 3840, MaxHeight: 2160}
	measure := func(what string, d time.Duration) {
		t.Helper()
		w, err := ctl.WatchScreen(context.Background(), target)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		var sizes []int
		stop := time.AfterFunc(d, func() { w.Close() })
		defer stop.Stop()
		for {
			u, err := w.Next()
			if err != nil {
				break
			}
			if u.Changed > 0 {
				sizes = append(sizes, u.Changed)
			}
		}
		if len(sizes) == 0 {
			t.Errorf("%s: no blink seen in %v", what, d)
			return
		}
		most := slices.Max(sizes)
		t.Logf("%s: %d updates, changed pixels %v, most %d", what, len(sizes), sizes, most)
		if most >= DefaultMinPixels {
			t.Errorf("%s: a blink changed %d pixels, at or over the --min-pixels default %d", what, most, DefaultMinPixels)
		}
	}
	settle := func() {
		t.Helper()
		if code, _, errb := waitFor(t, bin, env, "caret", "--settle", "700ms", "--timeout", "20s"); code != 0 {
			t.Fatalf("exit %d: %s", code, errb)
		}
	}
	xterms := []struct {
		what string
		args []string
	}{
		{"xterm, default font", nil},
		{"xterm, DejaVu Sans Mono 11", []string{"-fa", "DejaVu Sans Mono", "-fs", "11"}},
		{"xterm, DejaVu Sans Mono 14", []string{"-fa", "DejaVu Sans Mono", "-fs", "14"}},
		{"xterm, DejaVu Sans Mono 18", []string{"-fa", "DejaVu Sans Mono", "-fs", "18"}},
	}
	for i, x := range xterms {
		title := fmt.Sprintf("caret%d", i)
		argv := append([]string{"xterm", "-T", title, "-bc", "-bcn", "300", "-bcf", "300", "-geometry", "40x5+20+20"}, x.args...)
		pid := detach(t, bin, env, "caret", argv...)
		if code, _, errb := waitFor(t, bin, env, "caret", "--window", "^"+title+"$", "--active", "--timeout", "20s"); code != 0 {
			t.Fatalf("exit %d: %s", code, errb)
		}
		time.Sleep(500 * time.Millisecond)
		measure(x.what, 3*time.Second)
		syscall.Kill(pid, syscall.SIGTERM)
		waitFor(t, bin, env, "caret", "--exit", strconv.Itoa(pid), "--timeout", "10s")
	}
	// The pointer moved by xdotool, as a click moves it, over the empty
	// desktop: Xtigervnc draws it into the framebuffer.
	settle()
	go func() {
		for i := range 10 {
			time.Sleep(250 * time.Millisecond)
			cli(t, bin, env, "", "-s", "caret", "move", "--force", strconv.Itoa(300+40*i), strconv.Itoa(300+20*i))
		}
	}()
	measure("pointer moves", 3*time.Second)
	if _, err := os.Stat("/usr/bin/zenity"); err == nil {
		pid := detach(t, bin, env, "caret", "zenity", "--entry", "--title", "caretgtk", "--text", "Name")
		if code, _, errb := waitFor(t, bin, env, "caret", "--window", "^caretgtk$", "--active", "--timeout", "20s"); code != 0 {
			t.Fatalf("exit %d: %s", code, errb)
		}
		settle()
		// GTK stops blinking 10 seconds after the last input.
		measure("GTK entry (zenity)", 3*time.Second)
		syscall.Kill(pid, syscall.SIGTERM)
	} else {
		t.Log("no zenity: GTK entry not measured")
	}
	chrome := findChromium()
	if chrome == "" {
		t.Log("no Chromium: text field not measured")
		return
	}
	profile := testutil.ShortTempDir(t)
	page := "data:text/html,<title>caretweb</title><body style='margin:40px'><input autofocus style='font-size:16px'>"
	args := []string{chrome, "--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check", "--disable-gpu", "--window-size=600,300", "--app=" + page}
	if os.Getuid() == 0 || testutil.InContainer() {
		// The test container has no usable Chromium sandbox.
		args = append(args, "--no-sandbox")
	}
	pid := detach(t, bin, env, "caret", args...)
	if code, _, errb := waitFor(t, bin, env, "caret", "--window", "caretweb", "--timeout", "40s"); code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	settle()
	if code, _, errb := cli(t, bin, env, "", "-s", "caret", "click", "--force", "120", "75"); code != 0 {
		t.Logf("click: exit %d: %s", code, errb)
	}
	settle()
	measure("Chromium text field, 16px", 3*time.Second)
	syscall.Kill(pid, syscall.SIGTERM)
}
