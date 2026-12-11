//go:build integration

package sessenv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// These tests run copies of xdg-open and GIO launches, so only in the
// test container: a mistake would start the host user's real browser.
// The shims run this test binary as a fake agent-display (fakeAD),
// which logs each call and, as the xdg-mime shim, answers queries the
// way open-url does: the real answer, then OpenDesktopID for a browser,
// or the alias of a shadow it writes with WriteShadow for any other
// handler.

const (
	envFakeLog   = "SESSENV_FAKE_AD_LOG"
	envFakeData  = "SESSENV_FAKE_AD_DATA"
	envFakeShims = "SESSENV_FAKE_AD_SHIMS"
)

func init() {
	if logf := os.Getenv(envFakeLog); logf != "" && len(os.Args) > 1 && os.Args[1] == "open-url" {
		os.Exit(fakeAD(logf, os.Args[2:]))
	}
}

// fakeAD is `open-url --as AS --session-id ID -- ARGS...`.
func fakeAD(logf string, args []string) int {
	f, err := os.OpenFile(logf, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err == nil {
		fmt.Fprintf(f, "AD open-url %s | launched=%s\n", strings.Join(args, " "), os.Getenv("GIO_LAUNCHED_DESKTOP_FILE"))
		f.Close()
	}
	if len(args) < 4 || args[0] != "--as" || args[2] != SessionIDFlag {
		return 2
	}
	as, rest := args[1], args[4:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if as != "xdg-mime" {
		return 0
	}
	// The image has neither file(1) nor mimetype(1), which the real
	// `xdg-mime query filetype` needs; answer by extension instead.
	if len(rest) == 3 && rest[0] == "query" && rest[1] == "filetype" {
		switch filepath.Ext(rest[2]) {
		case ".txt":
			fmt.Println("text/plain")
		case ".html":
			fmt.Println("text/html")
		}
		return 0
	}
	if len(rest) != 3 || rest[0] != "query" || rest[1] != "default" {
		cmd := exec.Command("/usr/bin/xdg-mime", rest...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	out, _ := exec.Command("/usr/bin/xdg-mime", rest...).Output()
	id := strings.TrimSpace(string(out))
	if id == "" {
		return 0
	}
	real, err := FindDesktopFile(os.Environ(), id)
	if err != nil {
		fmt.Println(OpenDesktopID)
		return 0
	}
	b, _ := ReadDesktopFile(real)
	mt := ";" + ParseDesktopEntry(b)["MimeType"]
	for _, w := range webTypes {
		if strings.Contains(mt, ";"+w+";") {
			fmt.Println(OpenDesktopID)
			return 0
		}
	}
	alias, err := WriteShadow(os.Getenv(envFakeData), os.Getenv(envFakeShims), id, real)
	if err == nil {
		fmt.Println(alias)
	}
	return 0
}

func inContainer(t *testing.T) {
	t.Helper()
	if !testutil.InContainer() {
		t.Skip("runs only in the test container (scripts/itest.sh)")
	}
}

// xdgSetup is a fake user whose handlers log what they are given:
// mimeapps.list in XDG_CONFIG_HOME names fakebrowser.desktop for web
// links, fakeslack.desktop for slack: and myedit.desktop (an editor
// that also handles org-protocol:, as Emacs does) for text/plain. Their
// desktop files are in a system data directory, or in XDG_DATA_HOME
// with userData.
type xdgSetup struct {
	root       string
	base       []string
	handlerLog string
	openLog    string
	shims      string
	data       string
	notes      string
}

func newXDGSetup(t *testing.T, userData bool, shimRoot string) xdgSetup {
	t.Helper()
	root := t.TempDir()
	s := xdgSetup{root: root}
	cfg := filepath.Join(root, "config")
	sys := filepath.Join(root, "sys")
	home := filepath.Join(root, "home")
	dataHome := filepath.Join(home, ".local/share")
	apps := filepath.Join(sys, "applications")
	if userData {
		apps = filepath.Join(dataHome, "applications")
	}
	for _, d := range []string{cfg, apps, filepath.Join(sys, "applications"), dataHome} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.handlerLog = filepath.Join(root, "handler.log")
	h := filepath.Join(root, "handler")
	os.WriteFile(h, []byte("#!/bin/sh\necho \"handler $*\" >> "+shQuote(s.handlerLog)+"\n"), 0o700)
	os.WriteFile(filepath.Join(cfg, "mimeapps.list"), []byte("[Default Applications]\n"+
		"x-scheme-handler/http=fakebrowser.desktop\nx-scheme-handler/https=fakebrowser.desktop\n"+
		"text/html=fakebrowser.desktop\nx-scheme-handler/slack=fakeslack.desktop\n"+
		"text/plain=myedit.desktop\nx-scheme-handler/org-protocol=myedit.desktop\n"), 0o600)
	files := map[string]string{
		"fakebrowser": "MimeType=x-scheme-handler/http;x-scheme-handler/https;text/html;\nExec=" + h + " %u\n",
		"fakeslack":   "MimeType=x-scheme-handler/slack;\nExec=" + h + " %u\n",
		"myedit":      "MimeType=text/plain;x-scheme-handler/org-protocol;\nExec=" + h + " --editor %F\n",
	}
	for n, body := range files {
		os.WriteFile(filepath.Join(apps, n+".desktop"), []byte("[Desktop Entry]\nType=Application\nName="+n+"\n"+body), 0o600)
	}
	s.notes = filepath.Join(root, "notes.txt")
	os.WriteFile(s.notes, []byte("plain text notes\n"), 0o600)
	s.openLog = filepath.Join(root, "open-url.log")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if shimRoot == "" {
		shimRoot = filepath.Join(root, "shim")
	}
	s.shims = filepath.Join(shimRoot, "bin")
	s.data = filepath.Join(shimRoot, "share")
	if err := WriteShims(s.shims, exe, "11-22"); err != nil {
		t.Fatal(err)
	}
	s.base = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + cfg, "XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"),
		"XDG_DATA_HOME=" + dataHome, "XDG_DATA_DIRS=" + sys, "PATH=/usr/bin:/bin", "LANG=C.UTF-8",
		envFakeLog + "=" + s.openLog, envFakeData + "=" + s.data, envFakeShims + "=" + s.shims}
	if _, err := WriteShimData(s.data, s.shims, s.base, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s xdgSetup) sessionEnv(extra ...string) []string {
	return Build(append(slices.Clone(s.base), extra...), Display{Name: "demo", Display: ":1999", XAuthority: "/nonexistent", Shims: s.shims, Data: s.data})
}

func runOpener(t *testing.T, env []string, argv ...string) {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	t.Logf("%q: %v %s", argv, err, out)
}

func readSoon(path string) string {
	time.Sleep(150 * time.Millisecond)
	b, _ := os.ReadFile(path)
	return string(b)
}

func openers() map[string]string {
	npm, _ := filepath.Abs("testdata/npm-open-11.0.4-xdg-open")
	return map[string]string{"system": "/usr/bin/xdg-open", "npm open": npm}
}

// Copies of xdg-open run by absolute path, /usr/bin/xdg-open and the one
// Node's `open` package bundles (testdata), end at a session shim and
// never run the user's handler: web links at the xdg-open shim, every
// other handler at the handler shim with its real id, wherever the real
// desktop file is.
func TestXDGOpenCopiesReachShim(t *testing.T) {
	inContainer(t)
	page := filepath.Join(t.TempDir(), "page.html")
	os.WriteFile(page, []byte("<!DOCTYPE html>\n<html><head><title>x</title></head><body>x</body></html>\n"), 0o600)
	for name, opener := range openers() {
		for _, userData := range []bool{false, true} {
			// No "=" in the name: xdg-open runs handlers through env(1),
			// which would take a temp path with "=" for an assignment.
			t.Run(fmt.Sprintf("%s user-data %v", name, userData), func(t *testing.T) {
				s := newXDGSetup(t, userData, "")
				// Control: with the plain environment (and a display) the
				// user's handler runs, so the fake setup is what xdg-open
				// picks.
				runOpener(t, append(slices.Clone(s.base), "DISPLAY=:1999"), "sh", opener, "https://example.invalid/control")
				if !strings.Contains(readSoon(s.handlerLog), "example.invalid/control") {
					t.Fatalf("control: the fake handler did not run: %q", readSoon(s.handlerLog))
				}
				os.Remove(s.handlerLog)
				links := map[string]string{
					"https://example.invalid/a":  "--as xdg-open --session-id 11-22 -- https://example.invalid/a",
					"slack://open?team=x":        "--as handler --session-id 11-22 -- --id fakeslack.desktop -- slack://open?team=x",
					page:                         "--as xdg-open --session-id 11-22 -- " + page,
					s.notes:                      "--as handler --session-id 11-22 -- --id myedit.desktop -- " + s.notes,
					"org-protocol://capture?u=x": "--as handler --session-id 11-22 -- --id myedit.desktop -- org-protocol://capture?u=x",
				}
				for link, want := range links {
					runOpener(t, s.sessionEnv(), "sh", opener, link)
					if got := readSoon(s.openLog); !strings.Contains(got, want) {
						t.Errorf("%s: no %q in:\n%s", link, want, got)
					}
				}
				if h := readSoon(s.handlerLog); h != "" {
					t.Errorf("the user's handler ran:\n%s", h)
				}
			})
		}
	}
}

// A shim path with a space: the shadows name the shims by bare name,
// and copies of xdg-open still end at them rather than falling through
// to the real desktop file.
func TestXDGOpenShimPathWithSpace(t *testing.T) {
	inContainer(t)
	for name, opener := range openers() {
		t.Run(name, func(t *testing.T) {
			s := newXDGSetup(t, false, filepath.Join(t.TempDir(), "my rt", "demo-11-22"))
			b, _ := os.ReadFile(filepath.Join(s.data, "applications", "myedit.desktop"))
			if !strings.Contains(string(b), "\nExec=agent-display-handler --id myedit.desktop -- %U\n") {
				t.Fatalf("myedit.desktop:\n%s", b)
			}
			for _, link := range []string{"https://example.invalid/sp", s.notes, "slack://sp"} {
				runOpener(t, s.sessionEnv(), "sh", opener, link)
				if got := readSoon(s.openLog); !strings.Contains(got, " -- "+link) && !strings.Contains(got, "-- "+link+" ") {
					t.Errorf("%s did not reach a shim:\n%s", link, got)
				}
			}
			if h := readSoon(s.handlerLog); h != "" {
				t.Errorf("the user's handler ran:\n%s", h)
			}
		})
	}
}

// Whatever desktop the caller's environment names, every copy of
// xdg-open takes its generic path on the session and no desktop opener
// runs. Fake openers for every desktop xdg-open knows sit in PATH after
// the shims and leave a marker when run.
func TestXDGOpenIgnoresHostDesktop(t *testing.T) {
	inContainer(t)
	s := newXDGSetup(t, false, "")
	fakes := filepath.Join(s.root, "fakes")
	os.Mkdir(fakes, 0o700)
	marker := filepath.Join(s.root, "openers.log")
	for _, n := range []string{"exo-open", "kfmclient", "kde-open", "kde-open5", "kde-open6", "qtxdg-mat", "enlightenment_open",
		"gio", "gvfs-open", "gnome-open", "pcmanfm", "mate-open", "dde-open", "cinnamon-open", "gdbus", "explorer.exe", "firefox", "x-www-browser"} {
		os.WriteFile(filepath.Join(fakes, n), []byte("#!/bin/sh\necho \""+n+" $*\" >> "+shQuote(marker)+"\nexit 0\n"), 0o700)
	}
	path := "PATH=" + fakes + ":/usr/bin:/bin"
	// Control: without the session's environment DE=xfce sends the link
	// to exo-open.
	runOpener(t, []string{path, "DE=xfce", "DISPLAY=:1999", "HOME=" + s.root}, "/usr/bin/xdg-open", "https://example.invalid/control")
	if !strings.Contains(readSoon(marker), "exo-open") {
		t.Fatalf("control: exo-open did not run: %q", readSoon(marker))
	}
	os.Remove(marker)
	variants := [][]string{
		{"DE=kde"}, {"DE=xfce"}, {"DE=lxqt"}, {"DE=lxde"}, {"DE=enlightenment"}, {"DE=gnome"}, {"DE=gnome3"}, {"DE=mate"},
		{"DE=cinnamon"}, {"DE=deepin"}, {"DE=generic"}, {"DE=flatpak"}, {"DE=wsl"},
		{"KDE_FULL_SESSION=true", "KDE_SESSION_VERSION=5"}, {"GNOME_DESKTOP_SESSION_ID=this-is-deprecated"},
		{"MATE_DESKTOP_SESSION_ID=x"}, {"LXQT_SESSION_CONFIG=session"}, {"DESKTOP=Enlightenment-0.25"},
		{"XDG_CURRENT_DESKTOP=KDE"}, {"XDG_CURRENT_DESKTOP=XFCE"}, {"XDG_CURRENT_DESKTOP=GNOME"}, {"XDG_CURRENT_DESKTOP=LXQt"},
		{"XDG_CURRENT_DESKTOP=X-Cinnamon"}, {"XDG_CURRENT_DESKTOP=ENLIGHTENMENT"}, {"XDG_CURRENT_DESKTOP=MATE"},
		{"DESKTOP_SESSION=gnome"}, {"DESKTOP_SESSION=xfce"}, {"DESKTOP_SESSION=LXDE"}, {"DESKTOP_SESSION=MATE"},
		{"BROWSER=firefox"},
	}
	for name, opener := range openers() {
		for _, v := range variants {
			env := s.sessionEnv(v...)
			// The fakes go after the shim directory, where the caller's
			// own PATH entries end up.
			p, _ := Get(env, "PATH")
			env = Merge(env, []string{"PATH=" + strings.Replace(p, ":/usr/bin", ":"+fakes+":/usr/bin", 1)})
			for _, link := range []string{"https://example.invalid/de", "slack://de", s.notes} {
				runOpener(t, env, "sh", opener, link)
			}
			if m := readSoon(marker); m != "" {
				t.Errorf("%s with %v ran a desktop opener:\n%s", name, v, m)
				os.Remove(marker)
			}
		}
	}
	if h := readSoon(s.handlerLog); h != "" {
		t.Errorf("the user's handler ran:\n%s", h)
	}
}

// The editor's shadow keeps text/plain, so GIO still picks it for a
// text file; an app start and its custom scheme reach the handler shim
// with the editor's real id. The editor itself never runs from these
// launches (open-url decides that).
func TestGIOEditorShadow(t *testing.T) {
	inContainer(t)
	if exec.Command("python3", "-c", "import gi; gi.require_version('Gio', '2.0'); from gi.repository import Gio").Run() != nil {
		t.Skip("no python3-gi")
	}
	for _, spaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("spaced %v", spaced), func(t *testing.T) {
			shimRoot := ""
			if spaced {
				shimRoot = filepath.Join(t.TempDir(), "my rt", "demo-11-22")
			}
			s := newXDGSetup(t, false, shimRoot)
			shadow := filepath.Join(s.data, "applications", "myedit.desktop")
			// Control: GIO with the plain environment runs the editor.
			runOpener(t, s.base, "/usr/bin/gio", "open", s.notes)
			if !strings.Contains(readSoon(s.handlerLog), "--editor "+s.notes) {
				t.Fatalf("control: the editor did not run: %q", readSoon(s.handlerLog))
			}
			os.Remove(s.handlerLog)
			env := s.sessionEnv()
			py := `import sys, gi
gi.require_version("Gio", "2.0")
from gi.repository import Gio
d = Gio.AppInfo.get_default_for_type("text/plain", False)
print("default", d.get_id(), d.get_filename())
a = Gio.DesktopAppInfo.new("myedit.desktop")
print("types", ";".join(a.get_supported_types()))
a.launch([], None)
`
			cmd := exec.Command("python3", "-I", "-c", py)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("python: %v %s", err, out)
			}
			if !strings.Contains(string(out), "default myedit.desktop "+shadow+"\n") || !strings.Contains(string(out), "types text/plain;x-scheme-handler/org-protocol") {
				t.Errorf("GIO does not see a faithful shadow:\n%s", out)
			}
			runOpener(t, env, "/usr/bin/gio", "open", s.notes)
			runOpener(t, env, "/usr/bin/gio", "open", "org-protocol://capture?u=x")
			got := readSoon(s.openLog)
			for _, want := range []string{
				"agent-display-handler --id myedit.desktop -- | launched=" + shadow,
				"agent-display-handler --id myedit.desktop -- " + s.notes + " | launched=" + shadow,
				"agent-display-handler --id myedit.desktop -- org-protocol://capture?u=x | launched=" + shadow,
			} {
				if !strings.Contains(got, want) {
					t.Errorf("no %q in:\n%s", want, got)
				}
			}
			if h := readSoon(s.handlerLog); h != "" {
				t.Errorf("the editor ran:\n%s", h)
			}
		})
	}
}
