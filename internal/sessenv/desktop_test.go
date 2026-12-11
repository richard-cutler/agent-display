package sessenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// xdgHome makes an empty fake user setup under a temporary directory
// and returns the environment that points at it, the XDG_CONFIG_HOME
// directory (for mimeapps.list) and the one system data directory (for
// the handlers' desktop files, in its applications subdirectory).
func xdgHome(t *testing.T) (env []string, cfg, sys string) {
	t.Helper()
	root := t.TempDir()
	cfg = filepath.Join(root, "config")
	sys = filepath.Join(root, "sys")
	for _, d := range []string{cfg, filepath.Join(sys, "applications"), filepath.Join(root, "home/.local/share")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env = []string{"HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + cfg, "XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"),
		"XDG_DATA_HOME=" + filepath.Join(root, "home/.local/share"), "XDG_DATA_DIRS=" + sys, "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	return env, cfg, sys
}

// mimeapps.list names handlers for web links, a custom scheme and a
// type that is not a link; only the ids whose desktop files exist get a
// shadow.
func TestWriteShimData(t *testing.T) {
	base, cfg, sys := xdgHome(t)
	os.WriteFile(filepath.Join(cfg, "mimeapps.list"), []byte("[Default Applications]\n"+
		"x-scheme-handler/http=fakebrowser.desktop\nx-scheme-handler/https=fakebrowser.desktop;other.desktop\n"+
		"text/html=fakebrowser.desktop\nx-scheme-handler/slack=fakeslack.desktop\ntext/plain=editor.desktop\n"+
		"x-scheme-handler/bad=../../evil.desktop\n"+
		"[Removed Associations]\nx-scheme-handler/http=removed.desktop\n"), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "fakebrowser.desktop"), []byte("[Desktop Entry]\nType=Application\nName=Fake Browser\nName[de]=Falsch\nIcon=fake-icon\nExec=/nonexistent/fakebrowser %u\n[Desktop Action new]\nName=New window\n"), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "mimeinfo.cache"), []byte("[MIME Cache]\nx-scheme-handler/mailto=mailer.desktop;\n"), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "mailer.desktop"), []byte("[Desktop Entry]\nType=Application\nName=Mailer\nExec=/nonexistent/mailer %u\nMimeType=x-scheme-handler/mailto;\n"), 0o600)
	root := t.TempDir()
	shims, data := filepath.Join(root, "bin"), filepath.Join(root, "share")
	rep, err := WriteShimData(data, shims, base, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Written != 2 || rep.Capped || rep.TimedOut || rep.BareExec {
		t.Errorf("report %+v", rep)
	}
	apps := filepath.Join(data, "applications")
	ents, _ := os.ReadDir(apps)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	// Ids whose real file is missing (other, fakeslack, editor) and
	// invalid or removed ones get no shadow.
	want := []string{OpenDesktopID, "fakebrowser.desktop", "mailer.desktop"}
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("shadow files %q, want %q", names, want)
	}
	b, _ := os.ReadFile(filepath.Join(apps, "fakebrowser.desktop"))
	wantFile := "[Desktop Entry]\nType=Application\nName=Fake Browser\nIcon=fake-icon\n" +
		"Exec=" + shims + "/agent-display-handler --id fakebrowser.desktop -- %U\n"
	if string(b) != wantFile {
		t.Errorf("fakebrowser.desktop:\n%s\nwant:\n%s", b, wantFile)
	}
	b, _ = os.ReadFile(filepath.Join(apps, OpenDesktopID))
	if !strings.Contains(string(b), "NoDisplay=true") || !strings.Contains(string(b), "Exec="+shims+"/xdg-open %u") {
		t.Errorf("%s:\n%s", OpenDesktopID, b)
	}
}

// editorHome is a user whose text editor also handles a custom scheme
// (org-protocol), as Emacs does, next to a browser.
func editorHome(t *testing.T) (env []string, sys string) {
	t.Helper()
	env, cfg, sys := xdgHome(t)
	os.WriteFile(filepath.Join(cfg, "mimeapps.list"), []byte("[Default Applications]\n"+
		"x-scheme-handler/http=mybrowser.desktop\nx-scheme-handler/org-protocol=myedit.desktop\ntext/plain=myedit.desktop\n"), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "myedit.desktop"), []byte("[Desktop Entry]\n"+
		"Type=Application\nName=My Editor\nName[de]=Mein Editor\nGenericName=Editor\nIcon=myedit\n"+
		"TryExec=/opt/myedit/bin/myedit\nExec=/opt/myedit/bin/myedit %F\nDBusActivatable=true\n"+
		"MimeType=text/plain;x-scheme-handler/org-protocol;\nTerminal=false\nCategories=Utility;TextEditor;\n"+
		"StartupWMClass=MyEdit\nStartupNotify=true\nActions=new-window;\n"+
		"\n[Desktop Action new-window]\nName=New Window\nExec=/opt/myedit/bin/myedit --new-window\n"), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "mybrowser.desktop"), []byte("[Desktop Entry]\nType=Application\n"+
		"Name=Caf\xe9 Browser\nExec=/opt/b/browser %u\nMimeType=x-scheme-handler/http;text/html;\n"), 0o600)
	return env, sys
}

// A shadow keeps everything a launcher decides on, so an editor that
// also handles a custom scheme still opens text files; only Exec is the
// hand-off, and nothing else that could run the real program survives.
func TestShadowIsFaithful(t *testing.T) {
	env, _ := editorHome(t)
	root := t.TempDir()
	shims, data := filepath.Join(root, "bin"), filepath.Join(root, "share")
	if _, err := WriteShimData(data, shims, env, time.Now().Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(data, "applications", "myedit.desktop"))
	if err != nil {
		t.Fatal(err)
	}
	want := "[Desktop Entry]\nType=Application\nName=My Editor\nTryExec=/opt/myedit/bin/myedit\nIcon=myedit\n" +
		"MimeType=text/plain;x-scheme-handler/org-protocol;\nTerminal=false\nCategories=Utility;TextEditor;\n" +
		"StartupWMClass=MyEdit\nStartupNotify=true\n" +
		"Exec=" + shims + "/agent-display-handler --id myedit.desktop -- %U\n"
	if string(b) != want {
		t.Errorf("myedit.desktop:\n%s\nwant:\n%s", b, want)
	}
	fi, _ := os.Stat(filepath.Join(data, "applications", "myedit.desktop"))
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	// A Name that is not UTF-8 (GKeyFile would refuse the whole file)
	// falls back to the id.
	b, _ = os.ReadFile(filepath.Join(data, "applications", "mybrowser.desktop"))
	if !strings.Contains(string(b), "Name=mybrowser\n") || !strings.Contains(string(b), "MimeType=x-scheme-handler/http;text/html;\n") {
		t.Errorf("mybrowser.desktop:\n%s", b)
	}
}

func TestWriteShadowRefuses(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o600)
		return p
	}
	data := filepath.Join(dir, "share")
	link := write("link.desktop", "[Desktop Entry]\nType=Link\nName=x\nURL=https://example.invalid/\n")
	if _, err := WriteShadow(data, "/s/bin", "link.desktop", link); err == nil {
		t.Error("a Type=Link file got a shadow")
	}
	ok := write("ok.desktop", "[Desktop Entry]\nType=Application\nName=ok\nExec=x\nIcon=a\rExec=evil\n")
	for _, id := range []string{"../x.desktop", "a/b.desktop", "x.desktop\nExec=y", "x", ".x.desktop", "-x.desktop", "a b.desktop", "a..b.desktop", "x$y.desktop", strings.Repeat("a", 250) + ".desktop"} {
		if _, err := WriteShadow(data, "/s/bin", id, ok); err == nil {
			t.Errorf("id %q was accepted", id)
		}
	}
	if _, err := WriteShadow(data, "/s/bin", "ok.desktop", filepath.Join(dir, "missing.desktop")); err == nil {
		t.Error("a missing real file got a shadow")
	}
	alias, err := WriteShadow(data, "/s/bin", "ok.desktop", ok)
	if err != nil || alias != "agent-display-as-ok.desktop" || ValidHandlerID(alias) == nil {
		t.Fatalf("WriteShadow = %q, %v", alias, err)
	}
	// The alias is the id the xdg-mime shim answers: it hands off the
	// same way but stays out of menus and type associations.
	mt := write("mt.desktop", "[Desktop Entry]\nType=Application\nName=mt\nExec=x\nMimeType=text/plain;\n")
	if a, err := WriteShadow(data, "/s/bin", "mt.desktop", mt); err != nil || a != ShadowAlias("mt.desktop") {
		t.Fatalf("%q %v", a, err)
	}
	b, _ := os.ReadFile(filepath.Join(data, "applications", ShadowAlias("mt.desktop")))
	if string(b) != "[Desktop Entry]\nType=Application\nName=mt\nNoDisplay=true\nExec=/s/bin/agent-display-handler --id mt.desktop -- %U\n" {
		t.Errorf("alias:\n%s", b)
	}
	b, _ = os.ReadFile(filepath.Join(data, "applications", "ok.desktop"))
	if strings.Count(string(b), "Exec=") != 1 || strings.Contains(string(b), "evil") || strings.Contains(string(b), "Icon=") {
		t.Errorf("a value with a control character was copied:\n%q", b)
	}
	for _, id := range []string{"firefox_firefox.desktop", "org.gnome.Evince.desktop", "kde4-okular.desktop", "émacs.desktop", "a+b@c.desktop"} {
		if err := ValidHandlerID(id); err != nil {
			t.Errorf("%q refused: %v", id, err)
		}
	}
}

// A shim path with a space can't be written in Exec for copies of
// xdg-open, which split on spaces and fall through to the next data
// directory when the first word isn't a command. The shadows then name
// the shim through PATH.
func TestShadowBareExecForOddPath(t *testing.T) {
	env, _ := editorHome(t)
	root := filepath.Join(t.TempDir(), "my rt", "x-1-2")
	rep, err := WriteShimData(filepath.Join(root, "share"), filepath.Join(root, "bin"), env, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !rep.BareExec || rep.Written != 2 {
		t.Errorf("report %+v", rep)
	}
	b, _ := os.ReadFile(filepath.Join(root, "share", "applications", "myedit.desktop"))
	if !strings.Contains(string(b), "\nExec=agent-display-handler --id myedit.desktop -- %U\n") {
		t.Errorf("myedit.desktop:\n%s", b)
	}
	b, _ = os.ReadFile(filepath.Join(root, "share", "applications", OpenDesktopID))
	if !strings.Contains(string(b), "\nExec=xdg-open %u\n") {
		t.Errorf("%s:\n%s", OpenDesktopID, b)
	}
}

func TestFindDesktopFile(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home/.local/share")
	sys := filepath.Join(root, "sys")
	outer := filepath.Join(root, "shims", "outer-1-2", "share")
	tomb := filepath.Join(root, "shims", "tomb-3-4", "share")
	for _, d := range []string{home + "/applications", sys + "/applications/kde4", outer + "/applications", tomb + "/applications", filepath.Join(root, "shims", "tomb-3-4", "bin")} {
		os.MkdirAll(d, 0o700)
	}
	entry := "[Desktop Entry]\nType=Application\nName=x\nExec=x\n"
	os.WriteFile(filepath.Join(sys, "applications", "app.desktop"), []byte(entry), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "kde4", "okular.desktop"), []byte(entry), 0o600)
	// An outer session's shim data (marked by OpenDesktopID) and a
	// tombstone's (marked by its launcher shim) are never the real file.
	os.WriteFile(filepath.Join(outer, "applications", OpenDesktopID), []byte(entry), 0o600)
	os.WriteFile(filepath.Join(outer, "applications", "app.desktop"), []byte(entry), 0o600)
	os.WriteFile(filepath.Join(tomb, "applications", "app.desktop"), []byte(entry), 0o600)
	os.WriteFile(filepath.Join(root, "shims", "tomb-3-4", "bin", LaunchShim), []byte(ShimScript("/x/agent-display", LaunchShim, "3-4")), 0o700)
	env := []string{"XDG_DATA_HOME=" + home, "XDG_DATA_DIRS=" + outer + ":" + tomb + ":" + sys}
	if p, err := FindDesktopFile(env, "app.desktop"); err != nil || p != filepath.Join(sys, "applications", "app.desktop") {
		t.Errorf("app.desktop: %q %v", p, err)
	}
	if p, err := FindDesktopFile(env, "kde4-okular.desktop"); err != nil || p != filepath.Join(sys, "applications", "kde4", "okular.desktop") {
		t.Errorf("kde4-okular.desktop: %q %v", p, err)
	}
	// XDG_DATA_HOME first; a symlink (Flatpak, NixOS) is followed.
	os.Symlink(filepath.Join(sys, "applications", "app.desktop"), filepath.Join(home, "applications", "app.desktop"))
	if p, err := FindDesktopFile(env, "app.desktop"); err != nil || p != filepath.Join(home, "applications", "app.desktop") {
		t.Errorf("app.desktop in XDG_DATA_HOME: %q %v", p, err)
	}
	// A FIFO is not a desktop file and never blocks the lookup.
	syscall.Mkfifo(filepath.Join(home, "applications", "fifo.desktop"), 0o600)
	if p, err := FindDesktopFile(env, "fifo.desktop"); err == nil {
		t.Errorf("fifo: %q", p)
	}
	if _, err := FindDesktopFile(env, "../app.desktop"); err == nil {
		t.Error("an invalid id was looked up")
	}
	if _, err := FindDesktopFile(env, "missing.desktop"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

// Nothing in the user's lists can block or fail the session start: a
// FIFO, a directory, a huge file or a dangling link at a list's path is
// skipped at once, and a symlinked list (home-manager, stow) is read.
func TestShimDataOddLists(t *testing.T) {
	env, sys := editorHome(t)
	cfg, _ := Get(env, "XDG_CONFIG_HOME")
	real := filepath.Join(t.TempDir(), "dotfiles-mimeapps.list")
	os.Rename(filepath.Join(cfg, "mimeapps.list"), real)
	os.Symlink(real, filepath.Join(cfg, "mimeapps.list"))
	syscall.Mkfifo(filepath.Join(cfg, "openbox-mimeapps.list"), 0o600)
	os.Mkdir(filepath.Join(sys, "applications", "mimeapps.list"), 0o700)
	huge := make([]byte, 2<<20)
	copy(huge, "[Default Applications]\ntext/x-huge=huge.desktop\n")
	os.WriteFile(filepath.Join(sys, "applications", "defaults.list"), huge, 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "huge.desktop"), []byte("[Desktop Entry]\nType=Application\nName=h\nExec=h\n"), 0o600)
	os.Symlink("/nonexistent/list", filepath.Join(sys, "applications", "mimeinfo.cache"))
	data := filepath.Join(t.TempDir(), "share")
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := WriteShimData(data, "/s/bin", env, time.Now().Add(5*time.Second))
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		f, _ := os.OpenFile(filepath.Join(cfg, "openbox-mimeapps.list"), os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if f != nil {
			f.Close()
		}
		t.Fatal("WriteShimData blocked")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
	for _, id := range []string{"myedit.desktop", "mybrowser.desktop"} {
		if _, err := os.Stat(filepath.Join(data, "applications", id)); err != nil {
			t.Errorf("no shadow for %s from the symlinked list: %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "applications", "huge.desktop")); err == nil {
		t.Error("a list over 1 MiB was read")
	}
}

func TestShimDataCapAndDeadline(t *testing.T) {
	root := t.TempDir()
	cfg, apps := filepath.Join(root, "cfg"), filepath.Join(root, "sys", "applications")
	os.MkdirAll(cfg, 0o700)
	os.MkdirAll(apps, 0o700)
	var list strings.Builder
	list.WriteString("[Default Applications]\n")
	for i := range MaxShadows + 40 {
		id := fmt.Sprintf("app%d.desktop", i)
		fmt.Fprintf(&list, "text/x-%d=%s\n", i, id)
		os.WriteFile(filepath.Join(apps, id), []byte("[Desktop Entry]\nType=Application\nName=a\nExec=a\n"), 0o600)
	}
	os.WriteFile(filepath.Join(cfg, "mimeapps.list"), []byte(list.String()), 0o600)
	env := []string{"XDG_CONFIG_HOME=" + cfg, "XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"), "XDG_DATA_HOME=" + filepath.Join(root, "dh"), "XDG_DATA_DIRS=" + filepath.Join(root, "sys")}
	rep, err := WriteShimData(filepath.Join(root, "share"), "/s/bin", env, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Written != MaxShadows || !rep.Capped {
		t.Errorf("report %+v", rep)
	}
	// A deadline already past still writes OpenDesktopID and stops.
	rep, err = WriteShimData(filepath.Join(root, "share2"), "/s/bin", env, time.Now().Add(-time.Second))
	if err != nil || !rep.TimedOut || rep.Written != 0 {
		t.Errorf("past deadline: %+v %v", rep, err)
	}
	if _, err := os.Stat(filepath.Join(root, "share2", "applications", OpenDesktopID)); err != nil {
		t.Error(err)
	}
}

func TestParseDesktopEntry(t *testing.T) {
	e := ParseDesktopEntry([]byte("# c\n[Other]\nExec=no\n[Desktop Entry]\n# Exec=commented\nExec = first %u\nExec=second\n Name=x\n[Desktop Action a]\nIcon=no\n"))
	if e["Exec"] != "first %u" || e["Name"] != "x" || e["Icon"] != "" || len(e) != 2 {
		t.Errorf("%q", e)
	}
}

// An id of the longest accepted length still gets its shadow and alias
// (the alias's temporary file name fits NAME_MAX); one byte more is
// refused.
func TestHandlerIDCap(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.desktop")
	os.WriteFile(real, []byte("[Desktop Entry]\nType=Application\nName=x\nExec=x\n"), 0o600)
	data := filepath.Join(dir, "share")
	id := strings.Repeat("a", maxHandlerID-len(".desktop")) + ".desktop"
	if len(id) != 200 {
		t.Fatalf("len %d", len(id))
	}
	alias, err := WriteShadow(data, "/s/bin", id, real)
	if err != nil {
		t.Fatalf("a %d-byte id: %v", len(id), err)
	}
	if _, err := os.Stat(filepath.Join(data, "applications", alias)); err != nil {
		t.Error(err)
	}
	if err := ValidHandlerID("a" + id); err == nil {
		t.Errorf("a %d-byte id was accepted", len(id)+1)
	}
}

// A shadow copies TryExec, so a launcher skips an uninstalled app's
// shadow as it would the real file.
func TestShadowCopiesTryExec(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "gone.desktop")
	os.WriteFile(real, []byte("[Desktop Entry]\nType=Application\nName=Gone\nTryExec=/nonexistent/gone\nExec=/nonexistent/gone %f\n"), 0o600)
	data := filepath.Join(dir, "share")
	alias, err := WriteShadow(data, "/s/bin", "gone.desktop", real)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"gone.desktop", alias} {
		b, _ := os.ReadFile(filepath.Join(data, "applications", f))
		if !strings.Contains(string(b), "\nTryExec=/nonexistent/gone\n") || strings.Count(string(b), "Exec=/nonexistent") != 1 {
			t.Errorf("%s:\n%s", f, b)
		}
	}
}

// A list over the size cap is reported, not read.
func TestShimDataReportsTooLarge(t *testing.T) {
	env, _ := editorHome(t)
	var cfg string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "XDG_CONFIG_HOME="); ok {
			cfg = v
		}
	}
	big := filepath.Join(cfg, "mimeapps.list")
	os.WriteFile(big, []byte("[Default Applications]\ntext/plain=myedit.desktop\n"+strings.Repeat("#\n", maxDesktopFile)), 0o600)
	root := t.TempDir()
	rep, err := WriteShimData(filepath.Join(root, "share"), filepath.Join(root, "bin"), env, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.TooLarge, []string{big}) || rep.Written != 0 {
		t.Errorf("report %+v", rep)
	}
}
