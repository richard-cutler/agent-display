//go:build integration

package session

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func environOf(t *testing.T, pid int) []string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00")
}

// Programs on the desktop that open a URL reach the session's opener
// (here the test binary's open-url stand-in, which only logs), never
// the user's browser: xdg-open, the legacy opener names, $BROWSER through
// Python's webbrowser, and anything openbox starts.
func TestURLOpenersStayOnSession(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "open-url.log")
	c := startSession(t, childEnv{opts: childOptions{Name: "urls"}, extraEnv: []string{"AGENT_DISPLAY_TEST_OPENURL=" + logf}})
	ci := c.info()
	shims := c.p.ShimDir(ci.Name, ci.PID, ci.Start)

	// A fake home whose default browser is a logging handler, and fake
	// browsers after the shims in PATH: anything that escaped the shims
	// would show up in handler.log.
	home := t.TempDir()
	handlerLog := filepath.Join(home, "handler.log")
	fake := filepath.Join(home, "bin")
	os.MkdirAll(fake, 0o700)
	for _, n := range []string{"incus", "google-chrome", "chromium", "firefox", "www-browser"} {
		os.WriteFile(filepath.Join(fake, n), []byte("#!/bin/sh\necho \"$0 $*\" >> '"+handlerLog+"'\n"), 0o700)
	}
	// No system or user desktop file or mimeapps.list is reachable
	// either, so even an opener that escaped the shims would find no
	// real browser to start.
	empty := filepath.Join(home, "empty")
	os.MkdirAll(empty, 0o700)
	env := sessenv.Merge(os.Environ(), []string{"HOME=" + home, "PATH=" + fake + ":/usr/bin:/bin", "AGENT_DISPLAY_TEST_OPENURL=" + logf,
		"XDG_CONFIG_HOME=" + empty, "XDG_DATA_HOME=" + empty, "XDG_DATA_DIRS=" + empty, "XDG_CONFIG_DIRS=" + empty})
	cases := [][]string{
		{"xdg-open", "http://example.invalid/xdg"},
		{"x-www-browser", "http://example.invalid/xwww"},
		{"sensible-browser", "http://example.invalid/sensible"},
		{"python3", "-c", "import webbrowser; webbrowser.open('http://example.invalid/py')"},
		{"sh", "-c", `"$BROWSER" http://example.invalid/env`},
	}
	for _, argv := range cases {
		var rr proto.RunReply
		if err := c.call(proto.Request{Op: proto.OpRun, Argv: argv, Cwd: "/", Env: env}, &rr); err != nil {
			t.Fatalf("%q: %v", argv, err)
		}
	}
	for _, want := range []string{"/xdg", "/xwww", "/sensible", "/py", "/env"} {
		waitUntil(t, "open-url for "+want, 20*time.Second, func() bool {
			b, _ := os.ReadFile(logf)
			return strings.Contains(string(b), "example.invalid"+want)
		})
	}
	b, _ := os.ReadFile(logf)
	if want := fmt.Sprintf(`"open-url" "--as" "xdg-open" "--session-id" "%d-%d" "--" "http://example.invalid/xdg"`, ci.PID, ci.Start); !strings.Contains(string(b), want) {
		t.Errorf("open-url calls:\n%s", b)
	}
	time.Sleep(500 * time.Millisecond)
	if h, _ := os.ReadFile(handlerLog); len(h) > 0 {
		t.Errorf("a URL escaped the shims:\n%s", h)
	}

	// openbox (whose menu starts programs) has the same PATH, BROWSER
	// and GIO_LAUNCH_DESKTOP; no helper carries a run token.
	ob := c.childByComm("openbox")
	if ob == 0 {
		t.Fatal("no openbox")
	}
	oenv := environOf(t, ob)
	if p, _ := sessenv.Get(oenv, "PATH"); !strings.HasPrefix(p, shims+":") {
		t.Errorf("openbox PATH %q", p)
	}
	if v, _ := sessenv.Get(oenv, "BROWSER"); v != filepath.Join(shims, "xdg-open") {
		t.Errorf("openbox BROWSER %q", v)
	}
	if v, _ := sessenv.Get(oenv, sessenv.EnvGIOLaunch); v != filepath.Join(shims, sessenv.LaunchShim) {
		t.Errorf("openbox GIO_LAUNCH_DESKTOP %q", v)
	}
	for _, pid := range []int{ob, c.xvncPID()} {
		if _, ok := sessenv.Get(environOf(t, pid), sessenv.EnvRun); ok {
			t.Errorf("helper %d carries %s", pid, sessenv.EnvRun)
		}
	}
}

// A shell that eval'd `agent-display env` keeps the ended session's
// shims and data directory. Copies of xdg-open run by absolute path
// must then reach the tombstone's xdg-open shim through
// agent-display-open.desktop and get its refusal, instead of falling
// through to run-mailcap and mimeopen; and they must still get it while
// a new session of the same name runs. The user's handlers, run-mailcap,
// mimeopen and the session browser are fakes that leave a marker.
func TestEndedSessionOpenersRefuse(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("runs copies of xdg-open; runs only in the test container (scripts/itest.sh, CI)")
	}
	needDesktop(t)
	testutil.RequireTools(t, "/usr/bin/xdg-open", "/usr/bin/xdg-mime")
	bin := testutil.BuildBinary(t)
	root := testutil.ShortTempDir(t)
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	marks, fakes, files := filepath.Join(root, "marks"), filepath.Join(root, "fakes"), filepath.Join(root, "files")
	sysApps := filepath.Join(root, "sys", "share", "applications")
	for _, d := range []string{marks, fakes, files, sysApps, filepath.Join(root, "rt")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mark := func(n string) string {
		return "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"" + marks + "/" + n + ".$$\"\n"
	}
	write(filepath.Join(fakes, "run-mailcap"), mark("run-mailcap")+"exit 1\n", 0o755)
	write(filepath.Join(fakes, "mimeopen"), mark("mimeopen")+"exit 0\n", 0o755)
	write(filepath.Join(fakes, "handler"), mark("handler")+"exit 0\n", 0o755)
	write(filepath.Join(fakes, "sessbrowser"), mark("sessbrowser")+"exit 0\n", 0o755)
	for id, mime := range map[string]string{"fakebrowser": "text/html;x-scheme-handler/http;x-scheme-handler/https;", "fakeedit": "text/plain;", "fakepdf": "application/pdf;"} {
		write(filepath.Join(sysApps, id+".desktop"), "[Desktop Entry]\nType=Application\nName="+id+"\nExec="+filepath.Join(fakes, "handler")+" "+id+" %U\nMimeType="+mime+"\n", 0o600)
	}
	write(filepath.Join(root, "cfg", "mimeapps.list"), "[Default Applications]\ntext/html=fakebrowser.desktop\nx-scheme-handler/http=fakebrowser.desktop\n"+
		"x-scheme-handler/https=fakebrowser.desktop\ntext/plain=fakeedit.desktop\napplication/pdf=fakepdf.desktop\n", 0o600)
	write(filepath.Join(root, "cfg", "agent-display", "config.toml"), "[session]\nbrowser = [\""+filepath.Join(fakes, "sessbrowser")+"\", \"{url}\"]\n", 0o600)
	write(filepath.Join(files, "x.html"), "<!DOCTYPE html>\n<html><head><title>x</title></head><body><p>x</p></body></html>\n", 0o600)
	write(filepath.Join(files, "x.txt"), "text\n", 0o600)
	write(filepath.Join(files, "x.pdf"), "%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n", 0o600)
	npm := filepath.Join(root, "npm-xdg-open")
	b, err := os.ReadFile(testutil.XDGOpenFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	write(npm, string(b), 0o755)

	env := []string{"PATH=" + fakes + ":/usr/bin:/bin", "HOME=" + root, "XDG_RUNTIME_DIR=" + filepath.Join(root, "rt"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"), "XDG_CONFIG_HOME=" + filepath.Join(root, "cfg"),
		"XDG_DATA_HOME=" + filepath.Join(root, "data"), "XDG_DATA_DIRS=" + filepath.Join(root, "sys", "share") + ":/usr/share",
		"AGENT_DISPLAY_LISTEN=" + testutil.FreeAddr(t), "LANG=C.UTF-8"}
	ad := func(args ...string) ([]byte, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		return cmd.Output()
	}
	start := func() {
		t.Helper()
		cmd := exec.Command(bin, "session", "--name", "tb", "--owner-pid", strconv.Itoa(os.Getpid()))
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cmd.Process.Signal(syscall.SIGTERM)
			cmd.Wait()
		})
		ready := make(chan bool, 1)
		go func() {
			s := bufio.NewScanner(out)
			ready <- s.Scan() && strings.Contains(s.Text(), "ready")
			for s.Scan() {
			}
		}()
		select {
		case ok := <-ready:
			if !ok {
				t.Fatalf("no ready line; stderr:\n%s", stderr.String())
			}
		case <-time.After(40 * time.Second):
			t.Fatalf("no ready line after 40 s; stderr:\n%s", stderr.String())
		}
	}

	start()
	shellEnv, err := ad("-s", "tb", "env")
	if err != nil {
		t.Fatalf("env: %v", err)
	}
	if _, err := ad("stop", "tb"); err != nil {
		t.Fatalf("stop: %v", err)
	}

	check := func(phase string) {
		t.Helper()
		for _, opener := range []string{"/usr/bin/xdg-open", npm} {
			for _, f := range []string{"x.html", "x.txt", "x.pdf"} {
				cmd := exec.Command("sh", "-c", `eval "$1"; shift; exec "$@"`, "sh", string(shellEnv), opener, filepath.Join(files, f))
				cmd.Env = env
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				done := make(chan struct{})
				go func() { cmd.Run(); close(done) }()
				select {
				case <-done:
				case <-time.After(30 * time.Second):
					cmd.Process.Kill()
					<-done
					t.Errorf("%s: %s %s did not finish", phase, opener, f)
				}
				// The openers check the session before anything else, so
				// every file is refused for the ended session.
				if !strings.Contains(stderr.String(), `session "tb" has ended`) {
					t.Errorf("%s: %s %s: no refusal; stderr:\n%s", phase, opener, f, stderr.String())
				}
			}
		}
		time.Sleep(300 * time.Millisecond)
		ents, _ := os.ReadDir(marks)
		for _, e := range ents {
			b, _ := os.ReadFile(filepath.Join(marks, e.Name()))
			t.Errorf("%s: %s ran: %s", phase, e.Name(), b)
		}
	}
	check("ended")
	start()
	check("new session of the same name")
}
