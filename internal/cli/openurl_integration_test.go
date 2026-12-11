//go:build integration

package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// TestOpenURLOnSession: xdg-open and Python's webbrowser from a program
// on the session open the link in a browser on the session, with the
// session's private profile; a mailto: link is refused and starts
// nothing; gio subcommands other than open reach the real gio.
func TestOpenURLOnSession(t *testing.T) {
	// Outside the test container a mistake here could hand a URL to the
	// browser on the machine's real desktop, so it runs only there.
	if !testutil.InContainer() {
		t.Skip("opens links; runs only in the test container (scripts/itest.sh, CI)")
	}
	if _, err := os.Stat("/usr/bin/chromium"); err != nil {
		t.Fatal("chromium not installed in the test container")
	}
	bin, env := realSession(t, "links")
	// Chromium in the test container needs --no-sandbox, which the
	// built-in command line doesn't pass, so this goes through
	// session.browser; the built-in lines are unit tested.
	cfgDir := filepath.Join(envGet(env, "XDG_CONFIG_HOME"), "agent-display")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `[session]
browser = ["chromium", "--no-sandbox", "--disable-gpu", "--user-data-dir={profile}", "--no-first-run", "--no-default-browser-check", "--class=openurl-probe", "{url}"]
`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	h := serveHits(t)
	t.Cleanup(func() {
		// The browser is the session's; stopping the session ends it.
		stop := exec.Command(bin, "stop", "links")
		stop.Env = env
		_ = stop.Run()
	})
	runCmd := func(args ...string) (int, string) {
		cmd := exec.Command(bin, append([]string{"-s", "links", "run", "--"}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, string(out)
	}

	if code, out := runCmd("xdg-open", h.base+"/xdg"); code != 0 || !strings.Contains(out, "in chromium on session links") {
		t.Fatalf("xdg-open: exit %d\n%s", code, out)
	}
	h.wait(t, "/xdg")
	for deadline := time.Now().Add(30 * time.Second); ; {
		cmd := exec.Command(bin, "-s", "links", "windows", "--json", "--raw")
		cmd.Env = env
		out, _ := cmd.Output()
		var r proto.WindowsReply
		_ = json.Unmarshal(out, &r)
		found := false
		for _, w := range r.Windows {
			if strings.Contains(w.Class, "openurl-probe") {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no browser window on the session:\n%s", out)
		}
		time.Sleep(200 * time.Millisecond)
	}
	profile := filepath.Join(envGet(env, "XDG_STATE_HOME"), "agent-display", "links", "browser-profile")
	if fi, err := os.Stat(filepath.Join(profile, "Default")); err != nil || !fi.IsDir() {
		t.Errorf("the browser didn't use the session's profile %s: %v", profile, err)
	}

	py := "import sys, webbrowser; sys.exit(0 if webbrowser.open(sys.argv[1]) else 1)"
	if code, out := runCmd("python3", "-c", py, h.base+"/python"); code != 0 {
		t.Fatalf("webbrowser: exit %d\n%s", code, out)
	}
	h.wait(t, "/python")

	before := runLogs(t, env, "links")
	if code, out := runCmd("xdg-open", "mailto:x@y"); code != exitOpenRefused || !strings.Contains(out, "mailto") {
		t.Errorf("mailto: exit %d\n%s", code, out)
	}
	if code, out := runCmd("sensible-browser", "--help"); code != exitOpenRefused {
		t.Errorf("option: exit %d\n%s", code, out)
	}
	if n := runLogs(t, env, "links"); n != before {
		t.Errorf("refused links started %d programs", n-before)
	}

	// gio: a subcommand other than open goes to the real gio.
	if _, err := os.Stat("/usr/bin/gio"); err == nil {
		if code, out := runCmd("gio", "--version"); code != 0 {
			t.Errorf("gio --version: exit %d\n%s", code, out)
		}
	} else if code, out := runCmd("gio", "--version"); code != proto.ExitNotFound || !strings.Contains(out, "not found") {
		t.Errorf("gio --version without gio: exit %d\n%s", code, out)
	}
}

// TestLinkRoutesOnSession: GIO launches and copies of xdg-open run by
// absolute path never start a handler for a non-web scheme, web links
// open in the session's browser, a local file goes to its (non-browser)
// handler on the session, and xdg-settings can't change the defaults.
// The user's handlers are fakes in the test's own HOME that leave a
// marker file when they run.
func TestLinkRoutesOnSession(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("opens links; runs only in the test container (scripts/itest.sh, CI)")
	}
	testutil.RequireTools(t, "/usr/bin/chromium", "/usr/bin/gio", "/usr/bin/xdg-open", "/usr/bin/xdg-settings")
	bin, env := realSession(t, "routes")
	home := envGet(env, "HOME")
	cfgHome := envGet(env, "XDG_CONFIG_HOME")
	marks := filepath.Join(home, "marks")
	apps := filepath.Join(home, ".local", "share", "applications")
	for _, d := range []string{marks, apps, filepath.Join(cfgHome, "agent-display")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	handler := filepath.Join(home, "handler.sh")
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(handler, "#!/bin/sh\ntouch \""+marks+"/$1\"\n", 0o755)
	write(filepath.Join(apps, "fake-slack.desktop"), "[Desktop Entry]\nType=Application\nName=Slack\nExec="+handler+" slack %u\nMimeType=x-scheme-handler/slack;x-scheme-handler/mailto;\n", 0o600)
	write(filepath.Join(apps, "fake-text.desktop"), "[Desktop Entry]\nType=Application\nName=Text\nExec="+handler+" text %f\nMimeType=text/plain;\n", 0o600)
	// The user's browser handler: it must never run either.
	write(filepath.Join(apps, "fake-browser.desktop"), "[Desktop Entry]\nType=Application\nName=Browser\nExec="+handler+" browser %u\nMimeType=x-scheme-handler/http;x-scheme-handler/https;text/html;\n", 0o600)
	mimeapps := "[Default Applications]\nx-scheme-handler/slack=fake-slack.desktop\nx-scheme-handler/mailto=fake-slack.desktop\ntext/plain=fake-text.desktop\nx-scheme-handler/http=fake-browser.desktop\nx-scheme-handler/https=fake-browser.desktop\ntext/html=fake-browser.desktop\n"
	write(filepath.Join(cfgHome, "mimeapps.list"), mimeapps, 0o600)
	write(filepath.Join(cfgHome, "agent-display", "config.toml"), `[session]
browser = ["chromium", "--no-sandbox", "--disable-gpu", "--user-data-dir={profile}", "{url}"]
`, 0o600)
	notes := filepath.Join(home, "notes.txt")
	write(notes, "hello\n", 0o600)
	h := serveHits(t)
	t.Cleanup(func() {
		stop := exec.Command(bin, "stop", "routes")
		stop.Env = env
		_ = stop.Run()
	})
	runCmd := func(args ...string) (int, string) {
		cmd := exec.Command(bin, append([]string{"-s", "routes", "run", "--cwd", home, "--"}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, string(out)
	}
	marked := func() []string {
		e, _ := os.ReadDir(marks)
		var n []string
		for _, f := range e {
			n = append(n, f.Name())
		}
		return n
	}

	py := "import sys; from gi.repository import Gio; Gio.AppInfo.launch_default_for_uri(sys.argv[1], None)"
	for _, args := range [][]string{
		{"/usr/bin/gio", "open", "slack://open?team=T1"},
		{"/usr/bin/gio", "open", "mailto:a@b.invalid"},
		{"/usr/bin/xdg-open", "slack://open?team=T1"},
		{"/usr/bin/xdg-open", "mailto:a@b.invalid"},
		{"python3", "-c", py, "slack://open"},
	} {
		// GIO starts the launcher without waiting for it, so the exit
		// code can be 0; the refusal is on stderr.
		if _, out := runCmd(args...); !strings.Contains(out, "link; on the session only http, https and file links open") {
			t.Errorf("%q: no refusal\n%s", args, out)
		}
	}
	time.Sleep(time.Second)
	if m := marked(); len(m) != 0 {
		t.Fatalf("a handler ran for a non-web link: %q", m)
	}

	// Web links from those routes open in the session's browser.
	for i, args := range [][]string{
		{"/usr/bin/gio", "open", h.base + "/gio"},
		{"/usr/bin/xdg-open", h.base + "/xdgabs"},
	} {
		if code, out := runCmd(args...); code != 0 {
			t.Errorf("%q: exit %d\n%s", args, code, out)
			continue
		}
		h.wait(t, []string{"/gio", "/xdgabs"}[i])
	}

	// A local file goes to its handler, which runs on the session.
	if code, out := runCmd("/usr/bin/gio", "open", notes); code != 0 {
		t.Errorf("gio open notes.txt: exit %d\n%s", code, out)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(strings.Join(marked(), " "), "text"); {
		if time.Now().After(deadline) {
			t.Fatalf("the text handler never ran: %q", marked())
		}
		time.Sleep(100 * time.Millisecond)
	}
	if m := strings.Join(marked(), " "); strings.Contains(m, "browser") || strings.Contains(m, "slack") {
		t.Errorf("handlers that must not run ran: %q", m)
	}

	// An app started through GLib with no files or URIs: a browser's
	// desktop file starts the session's browser and never its handler; any
	// other app runs as given, on the session.
	app := filepath.Join(home, "app.sh")
	write(app, "#!/bin/sh\ntouch \""+marks+"/app$#\"\n", 0o755)
	write(filepath.Join(apps, "fake-web.desktop"), "[Desktop Entry]\nType=Application\nName=Web\nExec="+app+" %u\nMimeType=x-scheme-handler/https;text/html;\n", 0o600)
	write(filepath.Join(apps, "fake-app.desktop"), "[Desktop Entry]\nType=Application\nName=App\nExec="+app+" %F\nMimeType=text/x-fake;\n", 0o600)
	launch := "import sys; from gi.repository import Gio; Gio.DesktopAppInfo.new_from_filename(sys.argv[1]).launch([], None)"
	if code, out := runCmd("python3", "-c", launch, filepath.Join(apps, "fake-web.desktop")); code != 0 || !strings.Contains(out, "started chromium on session routes") {
		t.Errorf("browser app with no arguments: exit %d\n%s", code, out)
	}
	time.Sleep(time.Second)
	if m := strings.Join(marked(), " "); strings.Contains(m, "app") {
		t.Errorf("a browser's handler ran: %q", m)
	}
	if code, out := runCmd("python3", "-c", launch, filepath.Join(apps, "fake-app.desktop")); code != 0 {
		t.Errorf("app with no arguments: exit %d\n%s", code, out)
	}
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(strings.Join(marked(), " "), "app0"); {
		if time.Now().After(deadline) {
			t.Fatalf("the app never ran: %q", marked())
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The defaults can be read but not changed.
	if code, out := runCmd("xdg-settings", "set", "default-web-browser", "fake-slack.desktop"); code != exitOpenRefused || !strings.Contains(out, "default applications") {
		t.Errorf("xdg-settings set: exit %d\n%s", code, out)
	}
	if code, out := runCmd("xdg-mime", "default", "fake-slack.desktop", "x-scheme-handler/https"); code != exitOpenRefused {
		t.Errorf("xdg-mime default: exit %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(cfgHome, "mimeapps.list")); string(b) != mimeapps {
		t.Errorf("mimeapps.list changed:\n%s", b)
	}
	// The answer is the shadow's alias, which no real file has.
	if code, out := runCmd("xdg-mime", "query", "default", "text/plain"); code != 0 || strings.TrimSpace(out) != sessenv.ShadowAlias("fake-text.desktop") {
		t.Errorf("xdg-mime query default text/plain: exit %d %q", code, out)
	}
}

// TestHandlerRoutesOnSession runs handler launches on a real session in
// the test container: hostile file names through handlers whose Exec is
// a shell command string, a directory whose handler is a file manager
// named like a shim, and xdg-open under LXQt variables set inside the
// session. Every handler is a fake that records its arguments.
func TestHandlerRoutesOnSession(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("runs link handlers; runs only in the test container (scripts/itest.sh, CI)")
	}
	var root, marks, files, sysApps, dir string
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	shapes := map[string]string{
		"shA": `sh -c "fake %f"`,
		"shB": `env A=1 sh -c "fake %f"`,
		"shC": `nice sh -c "fake %F"`,
		"q1":  `sh -c "fake '%f'"`,
		"q2":  `sh -c "fake \\"%f\\""`,
		"q3":  `bash -c "fake \\$'%f'"`,
		"q4":  `sh -c "fake --file=%f"`,
		"q5":  `sh -c "fake \\` + "`" + `echo %f\\` + "`" + `"`,
		"q6":  `sh -c "fake \\$(echo %f)"`,
	}
	bin, env := realSessionWith(t, "handlers", func(r string) []string {
		root = r
		marks = filepath.Join(root, "marks")
		files = filepath.Join(root, "files")
		dir = filepath.Join(root, "a dir")
		sys := filepath.Join(root, "sys", "share")
		sysApps = filepath.Join(sys, "applications")
		fakebin := filepath.Join(root, "fakebin")
		for _, d := range []string{marks, files, dir, sysApps, fakebin} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// fake records its arguments NUL-separated; the others a line.
		write(filepath.Join(fakebin, "fake"), "#!/bin/sh\nprintf '%s\\0' \"$@\" > \""+marks+"/fake.${F7_CASE:-none}.$$\"\n", 0o755)
		for _, n := range []string{"pcmanfm", "fakeedit"} {
			write(filepath.Join(fakebin, n), "#!/bin/sh\nprintf '%s\\n' \"DISPLAY=$DISPLAY $*\" > \""+marks+"/"+n+".${F7_CASE:-none}.$$\"\n", 0o755)
		}
		for id, ex := range shapes {
			write(filepath.Join(sysApps, id+".desktop"), "[Desktop Entry]\nType=Application\nName="+id+"\nExec="+ex+"\nMimeType=text/csv;\n", 0o600)
		}
		write(filepath.Join(sysApps, "pcmanfm.desktop"), "[Desktop Entry]\nType=Application\nName=File Manager\nExec=pcmanfm %U\nMimeType=inode/directory;\n", 0o600)
		write(filepath.Join(sysApps, "fakeedit.desktop"), "[Desktop Entry]\nType=Application\nName=Edit\nExec=fakeedit %f\nMimeType=text/plain;\n", 0o600)
		write(filepath.Join(root, "cfg", "mimeapps.list"), "[Default Applications]\ninode/directory=pcmanfm.desktop\ntext/plain=fakeedit.desktop\n", 0o600)
		sb := filepath.Join(root, "sessbrowser")
		write(sb, "#!/bin/sh\nexit 0\n", 0o755)
		write(filepath.Join(root, "cfg", "agent-display", "config.toml"), "[session]\nbrowser = [\""+sb+"\", \"{url}\"]\n", 0o600)
		write(filepath.Join(files, "x.txt"), "text\n", 0o600)
		return []string{"XDG_DATA_DIRS=" + sys + ":/usr/local/share:/usr/share", "PATH=" + fakebin + ":/usr/bin:/bin"}
	})
	t.Cleanup(func() {
		stop := exec.Command(bin, "stop", "handlers")
		stop.Env = env
		_ = stop.Run()
	})
	dcmd := exec.Command(bin, "-s", "handlers", "run", "--", "sh", "-c", `printf %s "$DISPLAY"`)
	dcmd.Env = env
	out, err := dcmd.Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("the session's DISPLAY: %v %q", err, out)
	}
	display := string(out)
	n := 0
	run := func(script string, args ...string) (string, string, int) {
		t.Helper()
		n++
		c := strconv.Itoa(n)
		cmd := exec.Command(bin, append([]string{"-s", "handlers", "run", "--cwd", files, "--", "sh", "-c", script, "sh"}, args...)...)
		cmd.Env = append(append([]string(nil), env...), "F7_CASE="+c)
		done := make(chan struct{})
		timer := time.AfterFunc(30*time.Second, func() {
			select {
			case <-done:
			default:
				if cmd.Process != nil {
					cmd.Process.Kill()
				}
			}
		})
		o, _ := cmd.CombinedOutput()
		close(done)
		timer.Stop()
		return c, string(o), cmd.ProcessState.ExitCode()
	}
	markers := func(prefix string) []string {
		ents, _ := filepath.Glob(filepath.Join(marks, prefix+".*"))
		return ents
	}
	nargs := func(p string) []string {
		b, _ := os.ReadFile(p)
		return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	}

	// Hostile names, by the handler route and by a GLib launch.
	names := []string{"a;touch PWN;b.csv", "$(touch PWN).csv", "`touch PWN`.csv", `q'u"o.csv`, "nl\nx.csv", "-dash.csv", "sp ace.csv"}
	for _, nm := range names {
		write(filepath.Join(files, nm), "a,b\n", 0o600)
	}
	gl := `import sys
from gi.repository import Gio
app = Gio.DesktopAppInfo.new_from_filename(sys.argv[1])
app.launch([Gio.File.new_for_path(sys.argv[2])], None)
`
	py := filepath.Join(t.TempDir(), "gl.py")
	write(py, gl, 0o644)
	type gioCase struct{ c, id, file string }
	var gio []gioCase
	ran := 0
	for id := range shapes {
		ok := strings.HasPrefix(id, "sh")
		for _, nm := range names {
			f := filepath.Join(files, nm)
			c, o, code := run(`agent-display-handler --id "$1" -- "$2"`, id+".desktop", f)
			got := markers("fake." + c)
			switch {
			case !ok && (code != exitOpenRefused || len(got) != 0 || !strings.Contains(o, id+".desktop") && !strings.Contains(nm, "\n")):
				t.Errorf("%s with %q: exit %d, %d runs, want a refusal naming the file: %s", id, nm, code, len(got), o)
			case ok && strings.Contains(nm, "\n"):
				if code != exitOpenRefused || len(got) != 0 {
					t.Errorf("%s with %q: exit %d, %d runs: %s", id, nm, code, len(got), o)
				}
			case ok && (len(got) != 1 || !slices.Equal(nargs(got[0]), []string{f})):
				t.Errorf("%s with %q: exit %d, runs %q, want one run with the file as its one argument: %s", id, nm, code, got, o)
			case ok:
				ran++
			}
			c, _, _ = run(`python3 "$1" "$2" "$3"`, py, filepath.Join(sysApps, id+".desktop"), f)
			gio = append(gio, gioCase{c, id, nm})
		}
	}
	// GIO starts the launcher without waiting for it.
	time.Sleep(3 * time.Second)
	gioRan := 0
	for _, g := range gio {
		got := markers("fake." + g.c)
		f := filepath.Join(files, g.file)
		switch {
		case len(got) == 0:
			if strings.HasPrefix(g.id, "sh") && g.file == "a;touch PWN;b.csv" {
				t.Errorf("GLib launch of %s with %q: nothing ran", g.id, g.file)
			}
		case !strings.HasPrefix(g.id, "sh") || len(got) != 1 || !slices.Equal(nargs(got[0]), []string{f}):
			t.Errorf("GLib launch of %s with %q: runs %q", g.id, g.file, got)
		default:
			gioRan++
		}
	}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), "PWN") {
			t.Errorf("a file name ran as a command: %s", p)
		}
		return nil
	})

	// A directory whose handler is pcmanfm, on every general route.
	npm := filepath.Join(t.TempDir(), "npm-xdg-open")
	b, err := os.ReadFile(testutil.XDGOpenFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	write(npm, string(b), 0o755)
	routes := []string{`xdg-open "$1"`, `gnome-open "$1"`, `gio open "$1"`, `/usr/bin/gio open "$1"`, `kde-open "$1"`, `kde-open5 "$1"`,
		`kde-open6 "$1"`, `exo-open "$1"`, `enlightenment_open "$1"`, `dde-open "$1"`, `mate-open "$1"`, `gvfs-open "$1"`,
		`pcmanfm "$1"`, `pcmanfm-qt "$1"`, `qtxdg-mat open "$1"`, `kfmclient exec "$1"`, `/usr/bin/xdg-open "$1"`, npm + ` "$1"`,
		`$BROWSER "$1"`, `python3 -c "import webbrowser,sys; webbrowser.open(sys.argv[1])" "$1"`, `pcmanfm -p lxde "$1"`}
	for _, r := range routes {
		c, o, code := run(r, dir)
		if strings.Contains(r, "/usr/bin/gio") {
			time.Sleep(2 * time.Second)
		}
		got := markers("pcmanfm." + c)
		if len(got) != 1 || strings.Contains(o, "levels deep") {
			t.Errorf("route %s on a directory: exit %d, %d pcmanfm runs, want 1: %s", r, code, len(got), o)
			continue
		}
		body, _ := os.ReadFile(got[0])
		if !strings.HasPrefix(string(body), "DISPLAY="+display+" ") {
			t.Errorf("route %s: pcmanfm ran with %q", r, body)
		}
	}

	// LXQt variables set inside the session don't stop a text file
	// from opening in its editor.
	for _, opener := range []string{"xdg-open", "/usr/bin/xdg-open", npm} {
		c, o, code := run(`env XDG_CURRENT_DESKTOP=LXQt "$1" x.txt`, opener)
		got := markers("fakeedit." + c)
		if len(got) != 1 {
			t.Errorf("LXQt %s x.txt: exit %d, %d editor runs, want 1: %s", opener, code, len(got), o)
			continue
		}
		body, _ := os.ReadFile(got[0])
		if !strings.HasPrefix(string(body), "DISPLAY="+display+" ") || !strings.Contains(string(body), filepath.Join(files, "x.txt")) {
			t.Errorf("LXQt %s: the editor ran with %q", opener, body)
		}
	}
	t.Logf("%d handler runs, %d GLib launches ran, %d directory routes", ran, gioRan, len(routes))
}
