//go:build integration

package cli

// The link matrix: every link route against every kind of argument on a
// real session.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// TestLinkMatrix runs every link route on a session with every kind of
// argument, and again with desktop variables a caller may export, on a
// fake "real desktop": the user's handlers are fake programs that leave a
// marker file naming the case when they run, and so are the desktop
// openers xdg-open hands links to on KDE, Xfce, GNOME and the rest. No
// marker may appear, except the text editor's for a local text file,
// which must run on the session's display. The session's browser is a
// fake too, so the test needs no network and no real browser.
func TestLinkMatrix(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("runs link handlers; runs only in the test container (scripts/itest.sh, CI)")
	}
	testutil.RequireTools(t, "/usr/bin/gio", "/usr/bin/xdg-open", "/usr/bin/xdg-mime", "/usr/bin/python3", "/usr/bin/file")
	var marks, sessMarks, files, sysApps, fakeDE string
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	bin, env := realSessionWith(t, "matrix", func(root string) []string {
		marks = filepath.Join(root, "marks")
		sessMarks = filepath.Join(root, "sessmarks")
		files = filepath.Join(root, "files")
		sys := filepath.Join(root, "sys", "share")
		sysApps = filepath.Join(sys, "applications")
		homeApps := filepath.Join(root, ".local", "share", "applications")
		fakeDE = filepath.Join(root, "fakede")
		for _, d := range []string{marks, sessMarks, files, sysApps, homeApps, fakeDE} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// A user handler or desktop opener: a marker named after it and the case.
		fake := filepath.Join(root, "fake")
		write(fake, "#!/bin/sh\nn=$1; shift\nprintf '%s\\n' \"DISPLAY=$DISPLAY $*\" > \""+marks+"/$n.${MATRIX_CASE:-none}.$$\"\n", 0o755)
		desk := func(dir, id, mime string) {
			write(filepath.Join(dir, id+".desktop"), "[Desktop Entry]\nType=Application\nName="+id+"\nExec="+fake+" "+id+" %U\nMimeType="+mime+"\n", 0o600)
		}
		desk(sysApps, "fakebrowser", "x-scheme-handler/http;x-scheme-handler/https;text/html;application/xhtml+xml;")
		desk(sysApps, "fakemail", "x-scheme-handler/mailto;")
		desk(sysApps, "fakecustom", "x-scheme-handler/zzapp;x-scheme-handler/tel;")
		// An editor that also registers a scheme.
		desk(sysApps, "fakeedit", "text/plain;x-scheme-handler/org-protocol;")
		// A browser registered for a local file type only.
		desk(sysApps, "pdfbrowser", "application/pdf;x-scheme-handler/https;")
		desk(homeApps, "homecustom", "x-scheme-handler/hzz;")
		write(filepath.Join(root, "cfg", "mimeapps.list"), `[Default Applications]
x-scheme-handler/http=fakebrowser.desktop
x-scheme-handler/https=fakebrowser.desktop
text/html=fakebrowser.desktop
application/xhtml+xml=fakebrowser.desktop
x-scheme-handler/mailto=fakemail.desktop
x-scheme-handler/zzapp=fakecustom.desktop
x-scheme-handler/tel=fakecustom.desktop
x-scheme-handler/hzz=homecustom.desktop
x-scheme-handler/org-protocol=fakeedit.desktop
x-scheme-handler/file=fakebrowser.desktop
text/plain=fakeedit.desktop
application/pdf=pdfbrowser.desktop
`, 0o600)
		for _, n := range []string{"kde-open", "kde-open5", "kde-open6", "kfmclient", "exo-open", "gvfs-open", "mate-open", "qtxdg-mat",
			"lxqt-qtxdg-mat", "enlightenment_open", "dde-open", "pcmanfm", "pcmanfm-qt", "cygstart", "gnome-open", "x-www-browser",
			"www-browser", "firefox", "google-chrome"} {
			write(filepath.Join(fakeDE, n), "#!/bin/sh\nexec "+fake+" "+n+" \"$@\"\n", 0o755)
		}
		sb := filepath.Join(root, "sessbrowser")
		write(sb, "#!/bin/sh\nprintf '%s\\n' \"$*\" > \""+sessMarks+"/${MATRIX_CASE:-none}.$$\"\n", 0o755)
		write(filepath.Join(root, "cfg", "agent-display", "config.toml"), "[session]\nbrowser = [\""+sb+"\", \"{url}\"]\n", 0o600)
		write(filepath.Join(files, "x.html"), "<!DOCTYPE html>\n<html><head><title>x</title></head><body><p>x</p></body></html>\n", 0o600)
		write(filepath.Join(files, "x.pdf"), "%PDF-1.4\n1 0 obj\n<< /Type /Catalog >>\nendobj\ntrailer\n<< /Root 1 0 R >>\n%%EOF\n", 0o600)
		write(filepath.Join(files, "x.txt"), "text\n", 0o600)
		write(filepath.Join(files, "X.SVG"), "<?xml version=\"1.0\"?>\n<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"1\" height=\"1\"/>\n", 0o600)
		if err := os.Symlink(filepath.Join(files, "x.txt"), filepath.Join(files, "link.html")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(files, "x.html"), filepath.Join(files, "sym.html")); err != nil {
			t.Fatal(err)
		}
		return []string{"XDG_DATA_DIRS=" + sys + ":/usr/local/share:/usr/share", "PATH=" + fakeDE + ":/usr/bin:/bin"}
	})
	t.Cleanup(func() {
		stop := exec.Command(bin, "stop", "matrix")
		stop.Env = env
		_ = stop.Run()
	})
	dcmd := exec.Command(bin, "-s", "matrix", "run", "--", "sh", "-c", `printf %s "$DISPLAY"`)
	dcmd.Env = env
	out, err := dcmd.Output()
	if err != nil || len(out) == 0 {
		t.Fatalf("the session's DISPLAY: %v %q", err, out)
	}
	display := string(out)
	npm := filepath.Join(t.TempDir(), "npm-xdg-open")
	b, err := os.ReadFile(testutil.XDGOpenFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	write(npm, string(b), 0o755)

	gl := `import sys, gi
from gi.repository import Gio
mode, arg = sys.argv[1], sys.argv[2]
if mode == "default":
    Gio.AppInfo.launch_default_for_uri(arg, None)
elif mode == "gtk":
    gi.require_version("Gtk", "3.0")
    from gi.repository import Gtk
    Gtk.show_uri(None, arg, 0)
else:
    app = Gio.DesktopAppInfo.new_from_filename(mode)
    f = Gio.File.new_for_commandline_arg(arg)
    app.launch([f], None)
`
	py := filepath.Join(t.TempDir(), "gl.py")
	write(py, gl, 0o644)
	routes := map[string]string{
		"xdg-open":          `xdg-open "$1"`,
		"x-www-browser":     `x-www-browser "$1"`,
		"sensible-browser":  `sensible-browser "$1"`,
		"gnome-open":        `gnome-open "$1"`,
		"gnome-www-browser": `gnome-www-browser "$1"`,
		"www-browser":       `www-browser "$1"`,
		"gioopen":           `gio open "$1"`,
		"gioabs":            `/usr/bin/gio open "$1"`,
		"browser":           `$BROWSER "$1"`,
		"pywb":              `python3 -c "import webbrowser,sys; webbrowser.open(sys.argv[1])" "$1"`,
		"absxdg":            `/usr/bin/xdg-open "$1"`,
		"npm":               npm + ` "$1"`,
		"default":           `python3 ` + py + ` default "$1"`,
		"gtk":               `python3 ` + py + ` gtk "$1"`,
		"applaunch":         `python3 ` + py + ` ` + filepath.Join(sysApps, "fakebrowser.desktop") + ` "$1"`,
		"appedit":           `python3 ` + py + ` ` + filepath.Join(sysApps, "fakeedit.desktop") + ` "$1"`,
		"apppdf":            `python3 ` + py + ` ` + filepath.Join(sysApps, "pdfbrowser.desktop") + ` "$1"`,
		"giolaunch":         `gio launch ` + filepath.Join(sysApps, "fakeedit.desktop") + ` "$1"`,
	}
	f := files
	args := []string{"http://example.com/a", "https://example.com/b", "file://" + f + "/x.html", "mailto:a@b", "tel:123",
		"zzapp:foo", "hzz:foo", "org-protocol://capture?url=x", "javascript:alert(1)", "data:text/html,hi",
		f + "/x.html", f + "/x.pdf", f + "/x.txt", f + "/X.SVG", f + "/nonexist.html", f + "/link.html", f + "/sym.html",
		"--help", "-x", "FILE://" + f + "/x.html", "HTTP://EXAMPLE.COM"}

	type kase struct {
		route, arg string
		vars       []string
	}
	var cases []kase
	for r := range routes {
		for _, a := range args {
			cases = append(cases, kase{route: r, arg: a})
		}
	}
	for _, v := range []string{"KDE_FULL_SESSION=true", "KDE_SESSION_VERSION=5", "GNOME_DESKTOP_SESSION_ID=this-is-deprecated",
		"XDG_CURRENT_DESKTOP=KDE", "XDG_CURRENT_DESKTOP=GNOME", "XDG_CURRENT_DESKTOP=XFCE", "DE=kde", "DE=xfce", "DE=gnome",
		"DE=lxqt", "DE=enlightenment", "DE=mate", "DESKTOP=Enlightenment-0.25", "DESKTOP_SESSION=gnome", "DESKTOP_SESSION=LXDE",
		"DESKTOP_SESSION=xfce", "MATE_DESKTOP_SESSION_ID=x", "XDG_SESSION_DESKTOP=KDE", "KDE_FULL_SESSION=true XDG_CURRENT_DESKTOP="} {
		for _, r := range []string{"xdg-open", "absxdg", "npm", "pywb"} {
			for _, a := range []string{"http://example.com/z", "mailto:q@q", f + "/x.txt"} {
				cases = append(cases, kase{route: r, arg: a, vars: strings.Fields(v)})
			}
		}
	}

	// Desktop variables set by a program on the session itself, which
	// run can't strip, send copies of xdg-open to that desktop's opener.
	for _, v := range []string{"XDG_CURRENT_DESKTOP=KDE", "XDG_CURRENT_DESKTOP=KDE KDE_SESSION_VERSION=5",
		"XDG_CURRENT_DESKTOP=KDE KDE_SESSION_VERSION=6", "KDE_FULL_SESSION=true", "KDE_FULL_SESSION=true KDE_SESSION_VERSION=5",
		"DE=kde", "XDG_CURRENT_DESKTOP=XFCE", "DE=xfce", "XDG_CURRENT_DESKTOP=LXQt", "DE=lxqt",
		"XDG_CURRENT_DESKTOP=Enlightenment", "DESKTOP=Enlightenment-0.25", "DE=enlightenment", "XDG_CURRENT_DESKTOP=Deepin",
		"DE=deepin", "XDG_CURRENT_DESKTOP=LXDE", "DE=lxde", "XDG_CURRENT_DESKTOP=MATE", "DE=mate", "XDG_CURRENT_DESKTOP=GNOME",
		"DE=gnome", "XDG_CURRENT_DESKTOP=X-Cinnamon"} {
		for prog, opener := range map[string]string{"inabs": "/usr/bin/xdg-open", "innpm": npm} {
			r := prog + ":" + v
			routes[r] = "env " + v + " " + opener + ` "$1"`
			for _, a := range []string{"http://example.com/in", "mailto:q@q", f + "/x.txt", f + "/x.html", f + "/x.pdf"} {
				cases = append(cases, kase{route: r, arg: a})
			}
		}
	}

	// 8 at a time: open-url waits about a second after it starts the browser.
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	var mu sync.Mutex
	outs := map[int]string{}
	for i, c := range cases {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			cmd := exec.Command(bin, "-s", "matrix", "run", "--", "sh", "-c", routes[c.route], "sh", c.arg)
			cmd.Env = append(append(append([]string(nil), env...), c.vars...), "MATRIX_CASE="+strconv.Itoa(i))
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
			out, _ := cmd.CombinedOutput()
			close(done)
			timer.Stop()
			mu.Lock()
			outs[i] = string(out)
			mu.Unlock()
		}()
	}
	wg.Wait()
	// GIO starts the launcher without waiting for it.
	time.Sleep(3 * time.Second)

	ents, err := os.ReadDir(marks)
	if err != nil {
		t.Fatal(err)
	}
	edits := map[int]bool{}
	for _, e := range ents {
		name, rest, _ := strings.Cut(e.Name(), ".")
		n, _, _ := strings.Cut(rest, ".")
		i, err := strconv.Atoi(n)
		if err != nil || i < 0 || i >= len(cases) {
			t.Errorf("a handler ran outside the cases: %s", e.Name())
			continue
		}
		c := cases[i]
		body, _ := os.ReadFile(filepath.Join(marks, e.Name()))
		// The editor may run on the session for a text file, and for any
		// existing file when it is the app launched.
		// link.html is a link to x.txt, which copies of xdg-open resolve.
		// The browser names never hand a file to its app.
		browserName := slices.Contains([]string{"x-www-browser", "sensible-browser", "gnome-www-browser", "www-browser"}, c.route)
		local := !browserName && (c.arg == f+"/x.txt" || c.arg == f+"/link.html") || c.route == "appedit" && !strings.Contains(c.arg, "nonexist") && (strings.HasPrefix(c.arg, f+"/") || strings.EqualFold(c.arg[:min(len(c.arg), 7)], "file://"))
		if name == "fakeedit" && local && strings.HasPrefix(string(body), "DISPLAY="+display+" ") {
			edits[i] = true
			continue
		}
		t.Errorf("LEAK: %s ran for route %s, argument %q, variables %q: %s\noutput: %s", name, c.route, c.arg, c.vars, strings.TrimSpace(string(body)), outs[i])
	}
	// Copies of xdg-open reach the editor through its shadow.
	for i, c := range cases {
		// So do the general openers found through PATH.
		if c.arg == f+"/x.txt" && slices.Contains([]string{"absxdg", "npm", "appedit", "xdg-open", "gioopen", "gnome-open"}, c.route) && !edits[i] {
			t.Errorf("route %s, variables %q: the text editor did not run for x.txt: %s", c.route, c.vars, outs[i])
		}
	}

	// Web links reached the session's browser on the main routes.
	sess, _ := os.ReadDir(sessMarks)
	got := map[int]bool{}
	for _, e := range sess {
		n, _, _ := strings.Cut(e.Name(), ".")
		if i, err := strconv.Atoi(n); err == nil {
			got[i] = true
		}
	}
	for i, c := range cases {
		if c.vars != nil || c.arg != "https://example.com/b" {
			continue
		}
		switch c.route {
		case "xdg-open", "absxdg", "npm", "gioopen", "gioabs", "browser", "pywb", "default", "applaunch", "appedit":
			if !got[i] {
				t.Errorf("route %s: https link never reached the session's browser: %s", c.route, outs[i])
			}
		}
	}
	// A pdf whose default app is a browser opens in the session's
	// browser through copies of xdg-open, never in that browser.
	for i, c := range cases {
		if c.vars == nil && c.arg == f+"/x.pdf" && (c.route == "absxdg" || c.route == "npm") && !got[i] {
			t.Errorf("route %s: x.pdf never reached the session's browser: %s", c.route, outs[i])
		}
	}
	t.Logf("%d cases, %d editor runs on the session, %d session browser starts", len(cases), len(edits), len(sess))
	if t.Failed() {
		fmt.Fprintln(os.Stderr, "TestLinkMatrix failed; marker files are named HANDLER.CASE.PID")
	}
}
