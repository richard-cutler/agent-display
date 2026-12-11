package session

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// The shims are written before the desktop starts.
func TestShimsWritten(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Exe = "/opt/ad/agent-display" })
	h.waitReady()
	info := h.sessionJSON()
	for _, n := range append(append([]string(nil), sessenv.ShimNames...), sessenv.LaunchShim) {
		b, err := os.ReadFile(filepath.Join(h.p.ShimDir(h.name, info.PID, info.Start), n))
		if err != nil || !strings.Contains(string(b), "'/opt/ad/agent-display' open-url --as "+n) {
			t.Errorf("%s: %v %q", n, err, b)
		}
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// The shim directory outlives the session as a tombstone; the browser
// profile goes at teardown even with session.keep_logs.
func TestShimTombstoneAndProfile(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.Exe = "/opt/ad/agent-display"
		o.Config.Session.KeepLogs = true
	})
	h.waitReady()
	info := h.sessionJSON()
	root := h.p.ShimRoot(h.name, info.PID, info.Start)
	if _, err := os.Stat(filepath.Join(h.p.ShimDir(h.name, info.PID, info.Start), "xdg-open")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(h.p.ShimData(h.name, info.PID, info.Start), "applications", sessenv.OpenDesktopID)); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(root, h.p.SessionDir(h.name)) {
		t.Fatalf("shim root %s is in the session directory", root)
	}
	profile := h.p.BrowserProfile(h.name)
	if err := os.MkdirAll(filepath.Join(profile, "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
	if _, err := os.Stat(filepath.Join(root, "bin", "xdg-open")); err != nil {
		t.Errorf("the shim tombstone is gone: %v", err)
	}
	if _, err := os.Stat(h.p.SessionDir(h.name)); err == nil {
		t.Error("the session directory is still there")
	}
	if _, err := os.Stat(profile); err == nil {
		t.Error("the browser profile survived teardown")
	}
	if _, err := os.Stat(h.p.SessionLog(h.name)); err != nil {
		t.Errorf("keep_logs: session.log is gone: %v", err)
	}
}

// A starting session prunes tombstones of sessions that are gone and
// weren't touched for a day, and nothing else.
func TestPruneShimTombstones(t *testing.T) {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	dir := s.o.Paths.ShimsDir()
	dead, deadDone := startProc(t, "true")
	<-deadDone
	dp := dead.Process.Pid
	oldT := time.Now().Add(-25 * time.Hour)
	mk := func(name string, mtime time.Time) string {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Join(p, "bin"), 0o700)
		os.Chtimes(p, mtime, mtime)
		return p
	}
	parent, _ := procSys{}.Read(os.Getppid())
	gone := mk(fmt.Sprintf("old-name-%d-123", dp), oldT)
	fresh := mk(fmt.Sprintf("fresh-%d-124", dp), time.Now())
	live := mk(fmt.Sprintf("live-%d-%d", parent.PID, parent.Start), oldT)
	junk := mk("junk", oldT)
	s.pruneShims(time.Now())
	if _, err := os.Stat(gone); err == nil {
		t.Error("an old tombstone of a gone session was kept")
	}
	for _, p := range []string{fresh, live, junk} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed", filepath.Base(p))
		}
	}
	if id, ok := shimRootID("a-b-c-12-34"); !ok || id != (proc.Identity{PID: 12, Start: 34}) {
		t.Errorf("shimRootID: %v %v", id, ok)
	}
}

// A failed start removes the shim root it made.
func TestFailedStartRemovesShims(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Backend.(*fakeBackend).err = errors.New("no desktop") })
	if c := h.wait(); c == 0 {
		t.Fatal("start did not fail")
	}
	ents, _ := os.ReadDir(h.p.ShimsDir())
	if len(ents) != 0 {
		t.Errorf("shim roots left after a failed start: %d", len(ents))
	}
}

// A tombstone keeps only the shim scripts and the xdg-open desktop file,
// and each script names the session it belongs to.
func TestTombstoneKeepsOnlyScripts(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.Exe = "/opt/ad/agent-display" })
	h.waitReady()
	info := h.sessionJSON()
	root := h.p.ShimRoot(h.name, info.PID, info.Start)
	b, err := os.ReadFile(filepath.Join(root, "bin", sessenv.HandlerShim))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("open-url --as handler --session-id %d-%d -- ", info.PID, info.Start)
	if !strings.Contains(string(b), want) {
		t.Errorf("handler shim:\n%s\nlacks %q", b, want)
	}
	if _, err := os.Stat(filepath.Join(root, "share", "applications", sessenv.OpenDesktopID)); err != nil {
		t.Fatal(err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
	if _, err := os.Stat(filepath.Join(root, "bin", "xdg-open")); err != nil {
		t.Errorf("the shim scripts are gone: %v", err)
	}
	ents, _ := os.ReadDir(filepath.Join(root, "share", "applications"))
	if len(ents) != 1 || ents[0].Name() != sessenv.OpenDesktopID {
		t.Errorf("the tombstone's share/applications: %v", ents)
	}
}

// Beyond the newest shimTombstonesKept tombstones of gone sessions the
// rest go whatever their age; a live session's root never does.
func TestPruneShimTombstonesCount(t *testing.T) {
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults()})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	dir := s.o.Paths.ShimsDir()
	dead, deadDone := startProc(t, "true")
	<-deadDone
	dp := dead.Process.Pid
	base := time.Now().Add(-time.Hour)
	var names []string
	for i := range shimTombstonesKept + 10 {
		name := fmt.Sprintf("s%d-%d-%d", i, dp, 1000+i)
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Join(p, "bin"), 0o700)
		mt := base.Add(time.Duration(i) * time.Second)
		os.Chtimes(p, mt, mt)
		names = append(names, name)
	}
	parent, _ := procSys{}.Read(os.Getppid())
	live := filepath.Join(dir, fmt.Sprintf("live-%d-%d", parent.PID, parent.Start))
	os.MkdirAll(live, 0o700)
	old := base.Add(-time.Minute)
	os.Chtimes(live, old, old)
	s.pruneShims(time.Now())
	for i, n := range names {
		_, err := os.Stat(filepath.Join(dir, n))
		if kept := err == nil; kept != (i >= 10) {
			t.Errorf("%s (age rank %d): kept=%v", n, len(names)-i, kept)
		}
	}
	if _, err := os.Stat(live); err != nil {
		t.Error("a live session's shim root was pruned")
	}
}

// Shadow files that take too long (a list on a hung mount, say) never
// hold up or fail the start.
func TestShimDataBudget(t *testing.T) {
	oldW, oldB := writeShimData, shimDataBudget
	release := make(chan struct{})
	writeShimData = func(string, string, []string, time.Time) (sessenv.ShimDataReport, error) {
		<-release
		return sessenv.ShimDataReport{}, nil
	}
	shimDataBudget = 100 * time.Millisecond
	t.Cleanup(func() { close(release); writeShimData, shimDataBudget = oldW, oldB })
	start := time.Now()
	h := newHarness(t, nil)
	h.waitReady()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("ready after %v", d)
	}
	if !strings.Contains(h.stderr.String(), "did not finish in time") {
		t.Errorf("no warning:\n%s", h.stderr.String())
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// Teardown removes the snap profiles of the session's name and the
// recorded ones, and nothing a record names outside the profile
// directories.
func TestSnapProfilesRemoved(t *testing.T) {
	home := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	os.MkdirAll(victim, 0o700)
	var p paths.Paths
	h := newHarness(t, func(o *Options) {
		o.Paths.Home = home
		p = o.Paths
	})
	h.waitReady()
	ff := p.SnapBrowserProfile("firefox", h.name)
	cr := p.SnapBrowserProfile("chromium", h.name)
	other := p.SnapBrowserProfile("firefox", h.name+"x")
	for _, d := range []string{ff, cr, other} {
		os.MkdirAll(filepath.Join(d, "Default"), 0o700)
	}
	for _, d := range []string{ff, victim} {
		if err := paths.RecordBrowserProfile(p, h.name, d); err != nil {
			t.Fatal(err)
		}
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
	for _, d := range []string{ff, cr} {
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("%s survived teardown: %v", d, err)
		}
	}
	for _, d := range []string{other, victim} {
		if _, err := os.Stat(d); err != nil {
			t.Errorf("%s was removed: %v", d, err)
		}
	}
	if !strings.Contains(h.stderr.String(), "not removing a recorded browser profile") {
		t.Errorf("no warning for the planted record:\n%s", h.stderr.String())
	}
}

// A FIFO at the user's mimeapps.list doesn't hold up the start,
// and a symlinked list still gets its handlers shadowed.
func TestStartWithOddMimeLists(t *testing.T) {
	root := t.TempDir()
	cfg, sys := filepath.Join(root, "cfg"), filepath.Join(root, "sys")
	os.MkdirAll(cfg, 0o700)
	os.MkdirAll(filepath.Join(sys, "applications"), 0o700)
	if err := syscall.Mkfifo(filepath.Join(cfg, "mimeapps.list"), 0o600); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(root, "dotfiles.list")
	os.WriteFile(list, []byte("[Default Applications]\ntext/plain=myedit.desktop\n"), 0o600)
	os.Symlink(list, filepath.Join(cfg, "openbox-mimeapps.list"))
	os.WriteFile(filepath.Join(sys, "applications", "myedit.desktop"), []byte("[Desktop Entry]\nType=Application\nName=e\nExec=e %F\nMimeType=text/plain;\n"), 0o600)
	start := time.Now()
	h := newHarness(t, func(o *Options) {
		o.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + root, "XDG_CONFIG_HOME=" + cfg, "XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"),
			"XDG_DATA_HOME=" + filepath.Join(root, "dh"), "XDG_DATA_DIRS=" + sys}
	})
	h.waitReady()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("ready after %v", d)
	}
	info := h.sessionJSON()
	if _, err := os.Stat(filepath.Join(h.p.ShimData(h.name, info.PID, info.Start), "applications", "myedit.desktop")); err != nil {
		t.Errorf("no shadow from the symlinked list: %v", err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// endShims keeps bin/ and share/applications/agent-display-open.desktop,
// whose Exec runs the tombstone's xdg-open shim, and removes the per-app
// shadows, their aliases and anything else in share/.
func TestEndShimsKeepsOpener(t *testing.T) {
	root := t.TempDir()
	cfg, sys := filepath.Join(root, "cfg"), filepath.Join(root, "sys")
	os.MkdirAll(cfg, 0o700)
	os.MkdirAll(filepath.Join(sys, "applications"), 0o700)
	os.WriteFile(filepath.Join(cfg, "mimeapps.list"), []byte("[Default Applications]\ntext/plain=myedit.desktop\n"), 0o600)
	os.WriteFile(filepath.Join(sys, "applications", "myedit.desktop"), []byte("[Desktop Entry]\nType=Application\nName=Ed\nExec=/opt/ed %F\n"), 0o600)
	env := []string{"HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + cfg, "XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"),
		"XDG_DATA_HOME=" + filepath.Join(root, "home/.local/share"), "XDG_DATA_DIRS=" + sys}

	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults(), Env: env})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	s.name, s.exe = "s1", "/opt/ad/agent-display"
	if err := s.writeShims(); err != nil {
		t.Fatal(err)
	}
	apps := filepath.Join(s.shimData(), "applications")
	if _, err := os.Stat(filepath.Join(apps, "myedit.desktop")); err != nil {
		t.Fatalf("no shadow written: %v", err)
	}
	if _, err := sessenv.WriteShadow(s.shimData(), s.shimDir(), "myedit.desktop", filepath.Join(sys, "applications", "myedit.desktop")); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(s.shimData(), "mime"), 0o700)
	os.WriteFile(filepath.Join(s.shimData(), "mime", "x"), nil, 0o600)

	s.endShims()

	ents, err := os.ReadDir(s.shimData())
	if err != nil || len(ents) != 1 || ents[0].Name() != "applications" {
		t.Fatalf("share/ after the end: %v %v", ents, err)
	}
	ents, _ = os.ReadDir(apps)
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{sessenv.OpenDesktopID}) {
		t.Errorf("share/applications after the end: %v", names)
	}
	b, err := os.ReadFile(filepath.Join(apps, sessenv.OpenDesktopID))
	if err != nil {
		t.Fatal(err)
	}
	if want := "Exec=" + filepath.Join(s.shimDir(), "xdg-open") + " %u\n"; !bytes.Contains(b, []byte(want)) {
		t.Errorf("%s:\n%s\nlacks %q", sessenv.OpenDesktopID, b, want)
	}
	if _, err := os.Stat(filepath.Join(s.shimDir(), "xdg-open")); err != nil {
		t.Errorf("the shim scripts are gone: %v", err)
	}
	// Running it twice (or on a root whose share/ is already gone) is fine.
	os.RemoveAll(s.shimData())
	s.endShims()
}

// A mime list over the size cap is skipped with a warning.
func TestShimDataWarnsTooLarge(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "cfg")
	os.MkdirAll(cfg, 0o700)
	big := "[Default Applications]\n" + strings.Repeat("# filler line\n", (1<<20)/14+10)
	os.WriteFile(filepath.Join(cfg, "mimeapps.list"), []byte(big), 0o600)
	env := []string{"HOME=" + filepath.Join(root, "home"), "XDG_CONFIG_HOME=" + cfg, "XDG_CONFIG_DIRS=" + filepath.Join(root, "etc"),
		"XDG_DATA_HOME=" + filepath.Join(root, "home/.local/share"), "XDG_DATA_DIRS=" + filepath.Join(root, "sys")}
	var log lockedBuffer
	s := newServer(Options{Paths: testPaths(t), Config: config.Defaults(), Env: env, Stderr: &log})
	s.sys = procSys{}
	s.self, _ = procSys{}.Self()
	s.name, s.exe = "s1", "/opt/ad/agent-display"
	old := shimDataBudget
	shimDataBudget = 10 * time.Second
	t.Cleanup(func() { shimDataBudget = old })
	if err := s.writeShims(); err != nil {
		t.Fatal(err)
	}
	out := log.String()
	if !strings.Contains(out, "over the size cap") || !strings.Contains(out, filepath.Join(cfg, "mimeapps.list")) {
		t.Errorf("no warning for the large list:\n%s", out)
	}
}
