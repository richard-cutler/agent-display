package cli

// Tests for open-url's handler launches and browser detection
// (openurl_handler.go, openurl_browser.go).

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// TestLinkDecisionTable walks the decision table in openurl_handler.go
// row by row, for each kind of handler.
func TestLinkDecisionTable(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"page.html", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	page, notes := filepath.Join(dir, "page.html"), filepath.Join(dir, "notes.txt")
	const (
		refuse = "refuse"
		web    = "web"    // session's browser with the links
		start  = "start"  // session's browser, no URL
		run    = "run"    // the real handler with the files
		webrun = "webrun" // both
	)
	kinds := map[int]string{handlerBrowser: "browser", handlerOther: "other", handlerUnknown: "unknown"}
	for _, c := range []struct {
		args []string
		want map[int]string
	}{
		{[]string{"mailto:a@b"}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{"org-protocol://capture?x"}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{"https://a.invalid/", "slack:x"}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{notes, "JAVASCRIPT:x"}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{"https://a.invalid/"}, map[int]string{handlerBrowser: web, handlerOther: web, handlerUnknown: web}},
		{[]string{"HTTP://A.INVALID/"}, map[int]string{handlerBrowser: web, handlerOther: web, handlerUnknown: web}},
		{[]string{page}, map[int]string{handlerBrowser: web, handlerOther: run, handlerUnknown: web}},
		{[]string{"file://" + page}, map[int]string{handlerBrowser: web, handlerOther: run, handlerUnknown: web}},
		{[]string{notes}, map[int]string{handlerBrowser: refuse, handlerOther: run, handlerUnknown: refuse}},
		{[]string{filepath.Join(dir, "missing.txt")}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{"file://otherhost" + notes}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{"--help"}, map[int]string{handlerBrowser: refuse, handlerOther: refuse, handlerUnknown: refuse}},
		{[]string{"https://a.invalid/", notes}, map[int]string{handlerBrowser: refuse, handlerOther: webrun, handlerUnknown: refuse}},
		{nil, map[int]string{handlerBrowser: start, handlerOther: run, handlerUnknown: refuse}},
	} {
		for kind, want := range c.want {
			plan, err := decideLaunch(kind, c.args, dir)
			got := refuse
			if err == nil {
				switch {
				case plan.startBrowser:
					got = start
				case len(plan.web) > 0 && plan.runHandler:
					got = webrun
				case len(plan.web) > 0:
					got = web
				case plan.runHandler:
					got = run
				default:
					got = "nothing"
				}
			} else if ee, ok := errors.AsType[*proto.ExitError](err); !ok || ee.Code != exitOpenRefused {
				got = "error " + err.Error()
			}
			if got != want {
				t.Errorf("%q to a %s handler: %s, want %s (%v)", c.args, kinds[kind], got, want, err)
			}
		}
	}
	// Too many links is refused before anything else.
	many := slices.Repeat([]string{"https://a.invalid/"}, maxOpenURLs+1)
	if _, err := decideLaunch(handlerBrowser, many, dir); err == nil {
		t.Error("17 links were accepted")
	}
}

// TestOpenURLHandlerRoute: a shadow hands off to the real app it
// shadows. A text editor that also registers a custom scheme opens a
// .txt, starts when started, and never sees its custom scheme; a
// browser id opens in the session's browser; an id without a real file
// is refused.
func TestOpenURLHandlerRoute(t *testing.T) {
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	page := h.file(t, "page.html", "", 0o600)
	editor := filepath.Join(h.bin, "myedit")

	if code, msg := h.handler("myedit.desktop", notes); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new", notes}) {
		t.Errorf("editor with notes.txt: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.handler("myedit.desktop"); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new"}) {
		t.Errorf("editor app start: exit %d, exec %q, %q", code, h.execd, msg)
	}
	for _, arg := range []string{"org-protocol://capture?url=x", "mailto:a@b", "file://otherhost/x.txt", "--evil"} {
		if code, msg := h.handler("myedit.desktop", arg); code != exitOpenRefused || h.execd != nil || !strings.Contains(msg, "nothing was started") {
			t.Errorf("editor with %s: exit %d, exec %q, %q", arg, code, h.execd, msg)
		}
	}
	if code, msg := h.handler("fakemail.desktop", "mailto:a@b"); code != exitOpenRefused || h.execd != nil {
		t.Errorf("mail handler: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if n := len(h.fs.requests()); n != 0 {
		t.Fatalf("%d run requests before any browser link", n)
	}

	// Browser ids, by MimeType or by program, open in the session's browser.
	for i, c := range []struct{ id, arg string }{
		{"fakebrowser.desktop", "https://example.invalid/x"},
		{"fakebrowser.desktop", page},
		{"chromish.desktop", page},
		{"fakebrowser.desktop", ""},
	} {
		args := []string{c.arg}
		if c.arg == "" {
			args = nil
		}
		code, msg := h.handler(c.id, args...)
		reqs := h.fs.requests()
		if code != 0 || h.execd != nil || len(reqs) != i+1 || filepath.Base(reqs[i].Argv[0]) != "chromium" {
			t.Errorf("%s %s: exit %d, exec %q, %d requests, %q", c.id, c.arg, code, h.execd, len(reqs), msg)
		}
	}
	// A web link given to the editor goes to the browser, not the editor.
	if code, _ := h.handler("myedit.desktop", "https://example.invalid/e"); code != 0 || h.execd != nil || len(h.fs.requests()) != 5 {
		t.Errorf("editor with a web link: exit %d, exec %q", code, h.execd)
	}

	// No real file, a bad id, no id: refused.
	for _, args := range [][]string{{"--id", "nonesuch.desktop", "--", notes}, {"--id", "../x.desktop", "--", notes}, {notes}} {
		if code, msg := h.run("", sessenv.AsHandler, args...); code != exitOpenRefused || h.execd != nil {
			t.Errorf("%q: exit %d, exec %q, %q", args, code, h.execd, msg)
		}
	}
	// The shadow itself is never taken for the real file.
	shadowApps := filepath.Join(h.e.p.ShimData("demo", 4242, 99), "applications")
	os.MkdirAll(shadowApps, 0o700)
	os.WriteFile(filepath.Join(shadowApps, sessenv.OpenDesktopID), nil, 0o600)
	os.WriteFile(filepath.Join(shadowApps, "ghost.desktop"), []byte("[Desktop Entry]\nExec=myedit %f\nMimeType=text/plain;\n"), 0o600)
	if code, _ := h.handler("ghost.desktop", notes); code != exitOpenRefused || h.execd != nil {
		t.Errorf("an id only in the shim data dir: exit %d, exec %q", code, h.execd)
	}
	if e, _ := os.ReadDir(h.marks); len(e) != 0 {
		t.Errorf("a fake handler ran: %v", e)
	}
}

// TestOpenURLHandlerThroughGIO: GLib launching a shadow file runs the
// launcher with the handler shim's command line; it takes the same
// route. A launched real file's fixed Exec arguments are not taken for
// files.
func TestOpenURLHandlerThroughGIO(t *testing.T) {
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	editor := filepath.Join(h.bin, "myedit")
	shadowShim := filepath.Join(h.e.p.ShimDir("demo", 4242, 99), sessenv.HandlerShim)

	if code, msg := h.run("", sessenv.LaunchShim, shadowShim, "--id", "myedit.desktop", "--", notes); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new", notes}) {
		t.Errorf("through GIO: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, _ := h.run("", sessenv.LaunchShim, shadowShim, "--id", "myedit.desktop", "--", "org-protocol://x"); code != exitOpenRefused || h.execd != nil {
		t.Errorf("custom scheme through GIO: exit %d, exec %q", code, h.execd)
	}
	real := filepath.Join(h.apps, "myedit.desktop")
	if code, msg := h.run(real, sessenv.LaunchShim, editor, "--new"); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new"}) {
		t.Errorf("app start with fixed arguments: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.run(real, sessenv.LaunchShim, editor, "--new", notes); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new", notes}) {
		t.Errorf("file with fixed arguments: exit %d, exec %q, %q", code, h.execd, msg)
	}
	// A browser with fixed arguments: started on the session, never itself.
	fb := filepath.Join(h.apps, "fakebrowser.desktop")
	h.desktop(t, "fakebrowser.desktop", "Exec=fakebrowser --fixed %U\nMimeType=text/html;\n")
	if code, msg := h.run(fb, sessenv.LaunchShim, filepath.Join(h.bin, "fakebrowser"), "--fixed"); code != 0 || h.execd != nil || len(h.fs.requests()) != 1 {
		t.Errorf("browser app start: exit %d, exec %q, %q", code, h.execd, msg)
	}
	// A symlinked desktop file (Flatpak exports, NixOS profiles) is read.
	link := filepath.Join(h.dir, "linked.desktop")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if code, msg := h.run(link, sessenv.LaunchShim, editor, "--new", notes); code == 0 || len(h.execd) != 4 {
		t.Errorf("symlinked desktop file: exit %d, exec %q, %q", code, h.execd, msg)
	}
	// A Terminal=true app keeps the terminal GLib put in front, through
	// its shadow and launched directly.
	h.desktop(t, "termedit.desktop", "Exec=myedit %f\nTerminal=true\nMimeType=text/x-term;\n")
	xterm := filepath.Join(h.bin, "xterm")
	os.WriteFile(xterm, []byte("#!/bin/sh\n"), 0o755)
	want := []string{xterm, "xterm", "-e", "myedit", notes}
	if code, msg := h.run("", sessenv.LaunchShim, "xterm", "-e", shadowShim, "--id", "termedit.desktop", "--", notes); code == 0 || !slices.Equal(h.execd, want) {
		t.Errorf("terminal app through its shadow: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.run(filepath.Join(h.apps, "termedit.desktop"), sessenv.LaunchShim, "xterm", "-e", "myedit", notes); code == 0 || !slices.Equal(h.execd, want) {
		t.Errorf("terminal app: exit %d, exec %q, %q", code, h.execd, msg)
	}
	// An argv that doesn't fit a non-browser's Exec is refused.
	if code, _ := h.run(real, sessenv.LaunchShim, "otherprog", notes); code != exitOpenRefused || h.execd != nil {
		t.Errorf("mismatched argv: exit %d, exec %q", code, h.execd)
	}
}

// TestHandlerFileAbsolute: relative files become absolute paths and
// file: URIs before the handler's Path= applies.
func TestHandlerFileAbsolute(t *testing.T) {
	t.Chdir(".") // runRealHandler changes to Path= before its (faked) exec
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a b.txt"), nil, 0o600)
	f, err := handlerLocal("a b.txt", dir)
	want := filepath.Join(dir, "a b.txt")
	if err != nil || f.path != want || f.uri != "file://"+strings.ReplaceAll(want, " ", "%20") {
		t.Errorf("handlerLocal: %+v %v", f, err)
	}
	h := newHandlerEnv(t)
	work := t.TempDir()
	h.desktop(t, "pathed.desktop", "Exec=myedit %u\nPath="+work+"\nMimeType=text/plain;\n")
	notes := h.file(t, "n.txt", "", 0o600)
	if code, _ := h.handler("pathed.desktop", "file://"+notes); code == 0 || !slices.Equal(h.execd, []string{filepath.Join(h.bin, "myedit"), "myedit", "file://" + notes}) {
		t.Errorf("Path= handler: exit %d, exec %q", code, h.execd)
	}
}

// TestHandlerProgramReal: a handler's program is found outside the shim
// directories, also behind a wrapper, and a handler that is an opener
// is refused.
func TestHandlerProgramReal(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	h := newHandlerEnv(t)
	shims := fakeShimDir(t)
	os.WriteFile(filepath.Join(shims, "pcmanfm"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(h.bin, "pcmanfm"), []byte("#!/bin/sh\n"), 0o755)
	h.e.vars["PATH"] = shims + ":" + h.bin + ":/usr/bin:/bin"
	dir := t.TempDir()
	fakeMime(t, map[string]string{"query filetype " + dir: "inode/directory", "query default inode/directory": "pcmanfm.desktop"})
	h.desktop(t, "pcmanfm.desktop", "Exec=pcmanfm %U\nMimeType=inode/directory;\n")
	real := filepath.Join(h.bin, "pcmanfm")
	uri := localHandlerFile(dir).uri
	for _, as := range []string{"xdg-open", "gio", "kde-open", "pcmanfm", "exo-open"} {
		args := []string{dir}
		if as == "gio" {
			args = []string{"open", dir}
		}
		if code, msg := h.run("", as, args...); code == 0 || !slices.Equal(h.execd, []string{real, "pcmanfm", uri}) {
			t.Errorf("%s DIR: exit %d, exec %q, %q", as, code, h.execd, msg)
		}
	}
	h.desktop(t, "envfm.desktop", "Exec=env A=1 pcmanfm %U\nMimeType=inode/directory;\n")
	if code, msg := h.handler("envfm.desktop", dir); code == 0 || !slices.Equal(h.execd, []string{"/usr/bin/env", "env", "A=1", real, uri}) && !slices.Equal(h.execd, []string{"/bin/env", "env", "A=1", real, uri}) {
		t.Errorf("env pcmanfm: exit %d, exec %q, %q", code, h.execd, msg)
	}
	for _, ex := range []string{"xdg-open %u", "env A=1 kde-open5 %u", "/usr/bin/gio open %U", "nice exo-open %U", "x-www-browser %u"} {
		h.desktop(t, "opener.desktop", "Exec="+ex+"\nMimeType=inode/directory;\n")
		if code, msg := h.handler("opener.desktop", dir); code != exitOpenRefused || h.execd != nil || !strings.Contains(msg, "is an opener") {
			t.Errorf("Exec=%s: exit %d, exec %q, %q", ex, code, h.execd, msg)
		}
	}
}

// TestShellHandlerFirstCommand: the first command of a handler's sh -c
// string is checked as the program is. An opener there is refused, and
// a program named like a shim gets the real program's path in the
// string.
func TestShellHandlerFirstCommand(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	h := newHandlerEnv(t)
	shims := fakeShimDir(t)
	os.WriteFile(filepath.Join(shims, "pcmanfm"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(h.bin, "pcmanfm"), []byte("#!/bin/sh\n"), 0o755)
	h.e.vars["PATH"] = shims + ":" + h.bin + ":/usr/bin:/bin"
	dir := t.TempDir()
	uri := localHandlerFile(dir).uri
	real := filepath.Join(h.bin, "pcmanfm")
	for _, ex := range []string{`sh -c "xdg-open %f"`, `sh -c "cd /tmp && exec xdg-open %u"`, `bash -c "env -iu A gio open %U"`,
		`sh -c "FOO=1 kde-open5 %u"`, `env A=1 sh -c "exo-open %f"`} {
		h.desktop(t, "shopen.desktop", "Exec="+ex+"\nMimeType=inode/directory;\n")
		code, msg := h.handler("shopen.desktop", dir)
		if code != exitOpenRefused || h.execd != nil || !strings.Contains(msg, "is an opener") || !strings.Contains(msg, "shopen.desktop") {
			t.Errorf("Exec=%s: exit %d, exec %q, %q", ex, code, h.execd, msg)
		}
	}
	for ex, want := range map[string]string{
		`sh -c "pcmanfm %U"`:              shellQuote(real) + ` "$@"`,
		`sh -c "cd /tmp && pcmanfm %U"`:   `cd /tmp && ` + shellQuote(real) + ` "$@"`,
		`sh -c "exec env A=1 pcmanfm %U"`: `exec env A=1 ` + shellQuote(real) + ` "$@"`,
		`sh -c "/usr/bin/true; x %U"`:     `/usr/bin/true; x "$@"`,
	} {
		h.desktop(t, "shfm.desktop", "Exec="+ex+"\nMimeType=inode/directory;\n")
		code, msg := h.handler("shfm.desktop", dir)
		if code == 0 || len(h.execd) != 6 || h.execd[3] != want || h.execd[5] != uri {
			t.Errorf("Exec=%s: exit %d, exec %q, want the string %q: %q", ex, code, h.execd, want, msg)
		}
	}
	os.Remove(real)
	h.desktop(t, "shfm.desktop", "Exec=sh -c \"pcmanfm %U\"\nMimeType=inode/directory;\n")
	if code, msg := h.handler("shfm.desktop", dir); code == 0 || h.execd != nil || !strings.Contains(msg, "not found") {
		t.Errorf("a shim-named program with no real one: exit %d, exec %q, %q", code, h.execd, msg)
	}
}

// TestTerminalHandler: a Terminal=true handler started by a general
// opener runs in a terminal found as GIO does, or is refused.
func TestTerminalHandler(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	h := newHandlerEnv(t)
	notes := h.file(t, "n.txt", "", 0o600)
	fakeMime(t, map[string]string{"query filetype " + notes: "text/x-term", "query default text/x-term": "termedit.desktop"})
	h.desktop(t, "termedit.desktop", "Exec=myedit %f\nTerminal=true\nMimeType=text/x-term;\n")
	h.e.vars["PATH"] = h.bin
	if code, msg := h.run("", "xdg-open", notes); code != exitOpenRefused || h.execd != nil || !strings.Contains(msg, "Terminal=true") {
		t.Errorf("no terminal: exit %d, exec %q, %q", code, h.execd, msg)
	}
	xterm := filepath.Join(h.bin, "xterm")
	os.WriteFile(xterm, []byte("#!/bin/sh\n"), 0o755)
	if code, msg := h.run("", "xdg-open", notes); code == 0 || !slices.Equal(h.execd, []string{xterm, xterm, "-e", "myedit", notes}) {
		t.Errorf("xterm: exit %d, exec %q, %q", code, h.execd, msg)
	}
	xte := filepath.Join(h.bin, "xdg-terminal-exec")
	os.WriteFile(xte, []byte("#!/bin/sh\n"), 0o755)
	if code, msg := h.handler("termedit.desktop", notes); code == 0 || !slices.Equal(h.execd, []string{xte, xte, "myedit", notes}) {
		t.Errorf("xdg-terminal-exec: exit %d, exec %q, %q", code, h.execd, msg)
	}
}

// TestExecBrowser: a browser is found behind the wrappers that only
// start it, and under its program names and Flatpak ids.
func TestExecBrowser(t *testing.T) {
	for exec, want := range map[string]bool{
		`google-chrome %U`:                         true,
		`env GDK_SCALE=2 google-chrome %U`:         true,
		`env FOO=1 chromium %U`:                    true,
		`env -i PATH=/usr/bin brave-browser %U`:    true,
		`env -u X -- vivaldi-stable %U`:            true,
		`/usr/bin/env A=1 B=2 /opt/x/firefox %u`:   true,
		`sh -c "google-chrome %U"`:                 true,
		`bash -c "exec env A=1 firefox %u"`:        true,
		`dash -c "chromium-browser --x %U"`:        true,
		`/bin/sh -lc "librewolf %u"`:               true,
		`thorium-browser %U`:                       true,
		`google-chrome-canary %U`:                  true,
		`google-chrome-beta %U`:                    true,
		`google-chrome-unstable %U`:                true,
		`ungoogled-chromium %U`:                    true,
		`brave %U`:                                 true,
		`brave-browser-nightly %U`:                 true,
		`microsoft-edge-dev %U`:                    true,
		`vivaldi-snapshot %U`:                      true,
		`opera-developer %U`:                       true,
		`firefox-developer-edition %u`:             true,
		`firefox-nightly %u`:                       true,
		`firefox-esr %u`:                           true,
		`waterfox %u`:                              true,
		`epiphany-browser %U`:                      true,
		`falkon %u`:                                true,
		`qutebrowser %u`:                           true,
		`konqueror %u`:                             true,
		`midori %u`:                                true,
		`min %u`:                                   false,
		`yandex-browser-beta %U`:                   true,
		`/snap/bin/chromium %U`:                    true,
		`/snap/bin/firefox %u`:                     true,
		`nice -n 5 timeout 9 google-chrome %U`:     true,
		`flatpak run org.mozilla.firefox %u`:       true,
		`flatpak run org.mozilla.FirefoxNightly`:   true,
		`flatpak run com.microsoft.EdgeDev @@u %U`: true,
		`flatpak run com.google.ChromeDev %U`:      true,
		`/usr/bin/flatpak run --branch=stable --arch=x86_64 --command=/app/bin/chrome --file-forwarding com.google.Chrome @@u %U @@`: true,
		`/usr/bin/flatpak run --branch=stable --arch=x86_64 --file-forwarding com.google.Chrome @@u %U @@`:                           true,
		`flatpak run --command=ed org.x.Browserish`:                   false,
		`flatpak run --command=firefox org.x.Wrapper %u`:              true,
		`flatpak run io.github.ungoogled_software.ungoogled_chromium`: true,
		`flatpak run org.chromium.Chromium/x86_64/stable %U`:          true,
		`flatpak run com.brave.Browser %U`:                            true,
		`flatpak run com.vivaldi.Vivaldi %U`:                          true,
		`flatpak run com.opera.Opera %U`:                              true,
		`flatpak run org.gnome.Epiphany %U`:                           true,
		`flatpak run org.torproject.torbrowser-launcher %u`:           true,
		`flatpak run io.gitlab.librewolf-community %u`:                true,
		`flatpak run net.waterfox.waterfox %u`:                        true,
		`flatpak run org.qutebrowser.qutebrowser %u`:                  true,
		`flatpak run org.kde.falkon %u`:                               true,
		`code %F`:                                                     false,
		`myedit %f`:                                                   false,
		`env EDITOR=vim gedit %U`:                                     false,
		`sh -c "myedit %f"`:                                           false,
		`/usr/bin/flatpak run --command=ed org.x.Ed @@u %U @@`:        false,
		`operator %u`:                                                 false,
		`minecraft-launcher`:                                          false,
		`flatpak install com.google.Chrome`:                           false,
	} {
		args, err := splitExec(exec)
		if err != nil {
			t.Fatal(err)
		}
		argv := make([]string, len(args))
		for i, a := range args {
			argv[i] = a.text
		}
		if got := execBrowser(argv); got != want {
			t.Errorf("execBrowser(%s) = %v, want %v", exec, got, want)
		}
	}
}

// TestBrowserBehindShellAndFlatpak: browsers behind shell command
// prefixes and flatpak options with separate values are found, under
// more of their names; other programs of a browser family are not
// browsers.
func TestBrowserBehindShellAndFlatpak(t *testing.T) {
	for ex, want := range map[string]bool{
		`sh -c "cd /tmp && google-chrome %U"`:                              true,
		`sh -c "cd /tmp; google-chrome %U"`:                                true,
		`sh -c "FOO=1 google-chrome %U"`:                                   true,
		`sh -c "FOO=1 BAR=2 exec google-chrome %U"`:                        true,
		`sh -c "exec firefox %u"`:                                          true,
		`sh -c "nice google-chrome %U"`:                                    true,
		`bash --norc -c "google-chrome %U"`:                                true,
		`env A=1 sh -c "google-chrome %U"`:                                 true,
		`flatpak run --branch stable --arch x86_64 com.google.Chrome %U`:   true,
		`flatpak run --command chrome com.google.Chrome %U`:                true,
		`flatpak run --env FOO=1 --filesystem home org.mozilla.firefox %u`: true,
		`flatpak run --devel org.mozilla.firefox %u`:                       true,
		`flatpak run --unknown-opt com.google.Chrome %U`:                   true,
		`flatpak run --runtime-version 23.08 --cwd /tmp com.brave.Browser`: true,
		`flatpak run app.zen_browser.zen %u`:                               true,
		`flatpak run one.ablaze.floorp %u`:                                 true,
		`flatpak run com.github.Eloston.UngoogledChromium %U`:              true,
		`flatpak run org.torproject.torbrowser-launcher %u`:                true,
		`flatpak run net.mullvad.MullvadBrowser %u`:                        true,
		`zen %u`:                                      true,
		`zen-browser %u`:                              true,
		`floorp %u`:                                   true,
		`mullvad-browser %u`:                          true,
		`tor-browser %u`:                              true,
		`torbrowser-launcher %u`:                      true,
		`chromium-freeworld %U`:                       true,
		`midori %f`:                                   true,
		`/snap/bin/chromium %U`:                       true,
		`/snap/bin/chromium.chromium %U`:              true,
		`opera-mail %U`:                               false,
		`vivaldi-snapshot-updater`:                    false,
		`google-chrome-remote-desktop %f`:             false,
		`microsoft-edge-updater`:                      false,
		`yandex-browser-helper %f`:                    false,
		`min %f`:                                      false,
		`/snap/bin/chromium.chromedriver %U`:          false,
		`/snap/bin/firefox.geckodriver`:               false,
		`firefox-voice-typing %f`:                     false,
		`brave-wallet-cli %f`:                         false,
		`sh -c "cd /tmp && myedit %f"`:                false,
		`flatpak run --branch stable org.x.Editor %f`: false,
		`distrobox enter fedora -- google-chrome %U`:  false,
		`/home/u/Apps/Brave-x86_64.AppImage %U`:       false,
		`toolbox run google-chrome %U`:                false,
		`sh -c "cd && google-chrome %U"`:              false,
		`flatpak run --branch=stable --arch=x86_64 com.google.Chrome @@u %U`: true,
	} {
		e := entry(t, ex)
		if got := execBrowser(argTexts(e.exec)); got != want {
			t.Errorf("execBrowser(%s) = %v, want %v", ex, got, want)
		}
	}
}

// TestBrowserBehindWrapperOptions: browsers behind combined wrapper
// options and flatpak's commit options are found.
func TestBrowserBehindWrapperOptions(t *testing.T) {
	for ex, want := range map[string]bool{
		`env -iu FOO firefox %u`:                                   true,
		`env -iC /tmp firefox %u`:                                  true,
		`stdbuf --output L google-chrome %U`:                       true,
		`ionice --classdata 4 chromium %U`:                         true,
		`nice -5 firefox %u`:                                       true,
		`sh -c "env -iu FOO firefox %u"`:                           true,
		`flatpak run --commit abc org.mozilla.firefox %u`:          true,
		`flatpak run --commit=abc org.mozilla.firefox %u`:          true,
		`flatpak run --runtime-commit abc org.mozilla.firefox %u`:  true,
		`flatpak run --runtime-commit=abc org.mozilla.firefox %u`:  true,
		`flatpak run --usb-list x com.google.Chrome %U`:            true,
		`flatpak run --a11y-own-name=org.x com.google.Chrome %U`:   true,
		`flatpak -v run org.mozilla.firefox %u`:                    true,
		`flatpak run --commit=abc org.x.Editor %f`:                 false,
		`flatpak run --command=ed --branch=stable org.x.Editor %f`: false,
		`env -iu FOO myedit %f`:                                    false,
	} {
		e := entry(t, ex)
		if got := execBrowser(argTexts(e.exec)); got != want {
			t.Errorf("execBrowser(%s) = %v, want %v", ex, got, want)
		}
	}
}

// TestOpenURLWrappedBrowser: a browser behind a wrapper, registered for
// a file type, never runs; its documents open in the session's
// browser, and a file it can't show is refused. VS Code runs, with the
// single-instance warning.
func TestOpenURLWrappedBrowser(t *testing.T) {
	h := newHandlerEnv(t)
	page := h.file(t, "doc.pdf", "", 0o600)
	notes := h.file(t, "notes.json", "{}", 0o600)
	h.desktop(t, "wrapped.desktop", "Exec=env GDK_SCALE=2 google-chrome %U\nMimeType=application/pdf;application/json;\n")
	h.desktop(t, "fp.desktop", "Exec=/usr/bin/flatpak run --branch=stable --arch=x86_64 --command=/app/bin/chrome --file-forwarding com.google.Chrome @@u %U @@\nMimeType=application/pdf;\n")
	h.desktop(t, "shc.desktop", "Exec=sh -c \"google-chrome %U\"\nMimeType=application/pdf;\n")
	for _, id := range []string{"wrapped.desktop", "fp.desktop", "shc.desktop"} {
		n := len(h.fs.requests())
		if code, msg := h.handler(id, page); code != 0 || h.execd != nil || len(h.fs.requests()) != n+1 {
			t.Errorf("%s with a pdf: exit %d, exec %q, %q", id, code, h.execd, msg)
		}
	}
	if code, _ := h.handler("wrapped.desktop", notes); code != exitOpenRefused || h.execd != nil {
		t.Errorf("wrapped browser with json: exit %d, exec %q", code, h.execd)
	}

	os.WriteFile(filepath.Join(h.bin, "code"), []byte("#!/bin/sh\n"), 0o755)
	h.desktop(t, "code.desktop", "Exec=code %F\nMimeType=application/json;\n")
	code, msg := h.handler("code.desktop", notes)
	if code == 0 || !slices.Equal(h.execd, []string{filepath.Join(h.bin, "code"), "code", notes}) || !strings.Contains(msg, "warning: code without --user-data-dir") {
		t.Errorf("VS Code: exit %d, exec %q, %q", code, h.execd, msg)
	}
}

// TestSnapName checks snap detection, with fake files.
func TestSnapName(t *testing.T) {
	root := testutil.TempDir(t)
	swap(t, &snapRoot, filepath.Join(root, "snap"))
	ff := filepath.Join(snapRoot, "firefox", "current", "usr", "lib", "firefox", "firefox")
	os.MkdirAll(filepath.Dir(ff), 0o755)
	os.WriteFile(ff, []byte("\x7fELF"), 0o755)
	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0o755)
	os.Symlink(ff, filepath.Join(bin, "linked-firefox"))
	os.WriteFile(filepath.Join(bin, "firefox"), []byte("#!/bin/sh\n# Ubuntu's transitional wrapper\nexec /snap/bin/firefox \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "chromium-browser"), []byte("#!/bin/sh\nexec /snap/bin/chromium.chromedriver \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "late"), []byte("#!/bin/sh\n"+strings.Repeat("#\n", 4096)+"exec /snap/bin/firefox\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "chrome"), []byte("#!/bin/bash\nexec /opt/google/chrome/chrome \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "elf"), []byte("\x7fELF /snap/bin/firefox"), 0o755)
	for p, want := range map[string]string{
		filepath.Join(snapRoot, "bin", "firefox"):  "firefox",
		filepath.Join(snapRoot, "bin", "Bad_Name"): "",
		filepath.Join(bin, "linked-firefox"):       "firefox",
		filepath.Join(bin, "firefox"):              "firefox",
		filepath.Join(bin, "chromium-browser"):     "chromium",
		filepath.Join(bin, "late"):                 "",
		filepath.Join(bin, "chrome"):               "",
		filepath.Join(bin, "elf"):                  "",
		filepath.Join(bin, "missing"):              "",
	} {
		if got := snapName(p); got != want {
			t.Errorf("snapName(%s) = %q, want %q", p, got, want)
		}
	}
}

// TestOpenURLSnapProfile: a snap browser gets its profile under
// ~/snap/NAME/common, recorded for removal, and the stderr line says so.
func TestOpenURLSnapProfile(t *testing.T) {
	o := newOpenURLEnv(t)
	bin := fakeBrowsers(t, "chromium")
	os.WriteFile(filepath.Join(bin, "chromium"), []byte("#!/bin/sh\nexec /snap/bin/chromium \"$@\"\n"), 0o755)
	code, msg := o.run("", "xdg-open", "https://example.invalid/")
	want := filepath.Join(o.e.vars["HOME"], "snap", "chromium", "common", "agent-display", "demo")
	reqs := o.fs.requests()
	if code != 0 || len(reqs) != 1 || !slices.Contains(reqs[0].Argv, "--user-data-dir="+want) || !strings.Contains(msg, "snap chromium, profile "+want) {
		t.Fatalf("exit %d, %q, %v", code, msg, reqs)
	}
	if fi, err := os.Stat(want); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("profile dir: %v %v", fi, err)
	}
	if b, err := os.ReadFile(o.e.p.BrowserProfilesRecord("demo")); err != nil || !strings.Contains(string(b), want) {
		t.Errorf("record: %q %v", b, err)
	}
}

// TestDesktopOpeners: each desktop's opener routes like xdg-open for
// links, and only its link-opening forms.
func TestDesktopOpeners(t *testing.T) {
	o := newOpenURLEnv(t)
	const u = "https://example.invalid/"
	n := 0
	for _, c := range []struct {
		as   string
		args []string
		ok   bool
	}{
		{"kde-open", []string{u}, true},
		{"kde-open5", []string{u}, true},
		{"kde-open6", []string{u}, true},
		{"kfmclient", []string{"exec", u}, true},
		{"kfmclient", []string{"openURL", u}, true},
		{"kfmclient", []string{"newTab", u, "text/html"}, true},
		{"kfmclient", []string{"copy", u, "/tmp/x"}, false},
		{"kfmclient", []string{"exec"}, false},
		{"kfmclient", []string{"exec", "mailto:a@b"}, false},
		{"exo-open", []string{u}, true},
		{"exo-open", []string{"--launch", "WebBrowser", u}, true},
		{"exo-open", []string{"--launch=WebBrowser", u}, true},
		{"exo-open", []string{"--launch", "MailReader", "mailto:a@b"}, false},
		{"exo-open", []string{"--launch", "TerminalEmulator"}, false},
		{"exo-open", []string{"--launch", "WebBrowser"}, false},
		{"exo-open", []string{"--working-directory", "/tmp", u}, true},
		{"qtxdg-mat", []string{"open", u}, true},
		{"qtxdg-mat", []string{"def-app", "text/plain", "evil.desktop"}, false},
		{"qtxdg-mat", nil, false},
		{"enlightenment_open", []string{u}, true},
		{"dde-open", []string{u}, true},
		{"mate-open", []string{u}, true},
		{"gvfs-open", []string{u}, true},
		{"gnome-open", []string{u}, true},
		{"pcmanfm", []string{u}, true},
		{"pcmanfm-qt", []string{u}, true},
		{"kde-open", []string{"slack:x"}, false},
	} {
		code, msg := o.run("", c.as, c.args...)
		if c.ok {
			n++
		}
		if c.ok && code != 0 || !c.ok && code != exitOpenRefused || len(o.fs.requests()) != n || o.execd != nil {
			t.Errorf("%s %q: exit %d, %d requests, exec %q, %q", c.as, c.args, code, len(o.fs.requests()), o.execd, msg)
			n = len(o.fs.requests())
		}
	}
	// xdg-open's checks that an opener is installed are answered here.
	for _, c := range [][]string{{"pcmanfm", "--help"}, {"pcmanfm-qt", "--version"}, {"exo-open", "--help"}, {"dde-open", "-version"},
		{"gvfs-open", "--help"}, {"gnome-open", "--help"}, {"mate-open", "--help"}, {"enlightenment_open", "--help"},
		{"qtxdg-mat", "open", "--help"}, {"kde-open", "--version"}} {
		if code, msg := o.run("", c[0], c[1:]...); code != 0 || o.execd != nil || len(o.fs.requests()) != n {
			t.Errorf("probe %q: exit %d, exec %q, %q", c, code, o.execd, msg)
		}
	}
	if code, _ := o.run("", "xdg-open", "--help"); code != exitOpenRefused {
		t.Errorf("xdg-open --help: exit %d", code)
	}
	// pcmanfm with no file runs the real one, found outside the shims,
	// or refuses when there is none.
	real := t.TempDir()
	o.e.vars["PATH"] = fakeShimDir(t) + ":" + real
	if code, msg := o.run("", "pcmanfm", "--desktop"); code != exitOpenRefused || o.execd != nil {
		t.Errorf("pcmanfm without a real one: exit %d, exec %q, %q", code, o.execd, msg)
	}
	os.WriteFile(filepath.Join(real, "pcmanfm"), []byte("#!/bin/sh\n"), 0o755)
	if code, msg := o.run("", "pcmanfm", "--desktop"); code == 0 || !slices.Equal(o.execd, []string{filepath.Join(real, "pcmanfm"), "pcmanfm", "--desktop"}) {
		t.Errorf("pcmanfm: exit %d, exec %q, %q", code, o.execd, msg)
	}
}

// TestGeneralOpenerLocalFiles: xdg-open and gio open take a local file
// to the app the real xdg-mime names, by the same decision as the other
// routes; the browser names refuse files a browser can't show; an ended
// session refuses before anything is looked up.
func TestGeneralOpenerLocalFiles(t *testing.T) {
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	doc := h.file(t, "doc.pdf", "", 0o600)
	odd := h.file(t, "x.odd", "", 0o600)
	asked := fakeMime(t, map[string]string{
		"query filetype " + notes:       "text/plain",
		"query filetype " + doc:         "application/pdf",
		"query filetype " + odd:         "application/x-odd",
		"query default text/plain":      "myedit.desktop",
		"query default application/pdf": "fakebrowser.desktop",
	})
	editor := filepath.Join(h.bin, "myedit")
	for _, as := range []string{"xdg-open", "gnome-open", "kde-open"} {
		if code, msg := h.run("", as, notes); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new", notes}) {
			t.Errorf("%s notes.txt: exit %d, exec %q, %q", as, code, h.execd, msg)
		}
	}
	if code, msg := h.run("", "gio", "open", notes); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new", notes}) {
		t.Errorf("gio open notes.txt: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.run("", "xdg-open", doc); code != 0 || h.execd != nil || len(h.fs.requests()) != 1 {
		t.Errorf("xdg-open doc.pdf: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.run("", "xdg-open", odd); code != exitOpenRefused || h.execd != nil {
		t.Errorf("xdg-open with no handler: exit %d, exec %q, %q", code, h.execd, msg)
	}
	for _, as := range []string{"x-www-browser", "sensible-browser", "gnome-www-browser", "www-browser"} {
		if code, msg := h.run("", as, notes); code != exitOpenRefused || h.execd != nil {
			t.Errorf("%s notes.txt: exit %d, exec %q, %q", as, code, h.execd, msg)
		}
	}
	// An earlier session's shim: refused before xdg-mime is asked.
	*asked = nil
	a, _, errb := h.e.app()
	if code := a.main([]string{"open-url", "--as", "xdg-open", "--session-id", "4242-98", "--", notes}); code != exitOpenRefused || !strings.Contains(errb.String(), "has ended") || len(*asked) != 0 {
		t.Errorf("ended session: exit %d, %q, asked %q", code, errb, *asked)
	}
	if e, _ := os.ReadDir(h.marks); len(e) != 0 {
		t.Errorf("a fake handler ran: %v", e)
	}
}

// TestOpenerOptions: the openers' own options are skipped, with their
// values; any other option is refused.
func TestOpenerOptions(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	fakeMime(t, map[string]string{"query filetype " + notes: "text/plain", "query default text/plain": "myedit.desktop"})
	editor := filepath.Join(h.bin, "myedit")
	for _, c := range [][]string{
		{"pcmanfm", "-p", "lxde", notes}, {"pcmanfm", "--profile", "lxde", notes}, {"pcmanfm", "--profile=lxde", notes},
		{"pcmanfm", "-n", notes}, {"pcmanfm-qt", "--new-window", "-p", "x", notes}, {"kde-open5", "--noninteractive", notes},
		{"kfmclient", "--noninteractive", "exec", notes}, {"exo-open", "--working-directory", h.dir, "notes.txt"},
		{"exo-open", "--working-directory=" + h.dir, "notes.txt"},
	} {
		if code, msg := h.run("", c[0], c[1:]...); code == 0 || !slices.Equal(h.execd, []string{editor, "myedit", "--new", notes}) {
			t.Errorf("%q: exit %d, exec %q, %q", c, code, h.execd, msg)
		}
	}
	for _, c := range [][]string{{"pcmanfm", "-w", notes}, {"pcmanfm", "-p"}, {"exo-open", "--working-directory", "/nonexistent", notes}, {"xdg-open", "-p", "x", notes}} {
		if code, msg := h.run("", c[0], c[1:]...); code != exitOpenRefused || h.execd != nil {
			t.Errorf("%q: exit %d, exec %q, %q", c, code, h.execd, msg)
		}
	}
	// pcmanfm with only a profile is the file manager itself, with its
	// arguments as given.
	real := t.TempDir()
	os.WriteFile(filepath.Join(real, "pcmanfm"), []byte("#!/bin/sh\n"), 0o755)
	h.e.vars["PATH"] = fakeShimDir(t) + ":" + real
	if code, msg := h.run("", "pcmanfm", "-p", "lxde"); code == 0 || !slices.Equal(h.execd, []string{filepath.Join(real, "pcmanfm"), "pcmanfm", "-p", "lxde"}) {
		t.Errorf("pcmanfm -p lxde: exit %d, exec %q, %q", code, h.execd, msg)
	}
}
