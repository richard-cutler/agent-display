package dashboard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"golang.org/x/sys/unix"
)

// The pending restore is on disk while a viewer has the desktop
// resized, and gone after the restore.
func TestRestoreFileWritten(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	var rec restoreRecord
	eventually(t, 5*time.Second, "the restore file", func() bool {
		r, err := readRestore(path)
		rec = r
		return err == nil
	})
	if rec.Name != "demo" || rec.From != [2]int{fs.info.Width, fs.info.Height} || len(rec.Asked) != 1 || rec.Asked[0] != [2]int{800, 600} ||
		rec.PID != fs.info.PID || rec.Start != fs.info.Start {
		t.Errorf("record %+v", rec)
	}
	st, err := os.Lstat(path)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v %v", st.Mode(), err)
	}
	if dst, err := os.Lstat(RestoreDir(e.p.Runtime)); err != nil || dst.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v %v", dst.Mode(), err)
	}
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	eventually(t, 5*time.Second, "the restore file removed", func() bool {
		_, err := os.Lstat(path)
		return os.IsNotExist(err)
	})
}

// A restore left by a dashboard that was killed runs in the next
// one once no viewer has come back within the grace period.
func TestRestoreAfterRestart(t *testing.T) {
	old := restoreGrace
	restoreGrace = 500 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.liveSize = &[2]int{800, 600}
	path := writeRestoreFile(t, e, restoreRecord{Name: "demo", PID: fs.info.PID, Start: fs.info.Start,
		From: [2]int{640, 480}, Asked: [][2]int{{800, 600}}})
	e.start()
	fs.register()
	noResizeOp(t, fs, 300*time.Millisecond)
	wantResizeOp(t, fs, 640, 480)
	eventually(t, 5*time.Second, "the restore file removed", func() bool {
		_, err := os.Lstat(path)
		return os.IsNotExist(err)
	})
}

// A viewer that reconnects and resizes within the grace period
// keeps the original size; closing it restores that size.
func TestRestoreAfterRestartViewerBack(t *testing.T) {
	old := restoreGrace
	restoreGrace = 300 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.liveSize = &[2]int{800, 600}
	writeRestoreFile(t, e, restoreRecord{Name: "demo", PID: fs.info.PID, Start: fs.info.Start,
		From: [2]int{640, 480}, Asked: [][2]int{{800, 600}}})
	d := e.start()
	fs.register()
	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	noResizeOp(t, fs, 600*time.Millisecond)
	c.CloseNow()
	wantResizeOp(t, fs, 640, 480)
}

// An interactive viewer that came back without resizing (its
// window already fits) holds the restore until it closes.
func TestRestoreAfterRestartInteractiveOpen(t *testing.T) {
	old := restoreGrace
	restoreGrace = 300 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.liveSize = &[2]int{800, 600}
	writeRestoreFile(t, e, restoreRecord{Name: "demo", PID: fs.info.PID, Start: fs.info.Start,
		From: [2]int{640, 480}, Asked: [][2]int{{800, 600}}})
	d := e.start()
	fs.register()
	vo, _ := viewer(t, d, "demo", "?view_only=1")
	c, _ := viewer(t, d, "demo", "")
	noResizeOp(t, fs, 700*time.Millisecond)
	vo.CloseNow()
	noResizeOp(t, fs, 300*time.Millisecond)
	c.CloseNow()
	wantResizeOp(t, fs, 640, 480)
}

// Restore files that don't belong to a live session, or that
// aren't valid, are removed and change nothing.
func TestRestoreFilesRefused(t *testing.T) {
	old := restoreGrace
	restoreGrace = 200 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.liveSize = &[2]int{800, 600}
	dir := RestoreDir(e.p.Runtime)
	// Another process of the same name.
	stale := writeRestoreFile(t, e, restoreRecord{Name: "demo", PID: fs.info.PID, Start: fs.info.Start + 1,
		From: [2]int{640, 480}, Asked: [][2]int{{800, 600}}})
	// No such session.
	other := writeRestoreFile(t, e, restoreRecord{Name: "other", PID: 1, Start: 1, From: [2]int{640, 480}})
	// Not JSON, out of range, a symlink, a FIFO, a wrong name.
	bad := filepath.Join(dir, "bad.json")
	os.WriteFile(bad, []byte("{"), 0o600)
	tiny := writeRestoreFile(t, e, restoreRecord{Name: "tiny", PID: 1, Start: 1, From: [2]int{10, 10}})
	target := filepath.Join(e.dir, "target.json")
	b, _ := json.Marshal(restoreRecord{Name: "link", PID: fs.info.PID, Start: fs.info.Start, From: [2]int{640, 480}})
	os.WriteFile(target, b, 0o600)
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.json")
	if err := mkfifo(fifo); err != nil {
		t.Fatal(err)
	}
	wrong := filepath.Join(dir, "Not A Name.json")
	os.WriteFile(wrong, b, 0o600)

	e.start()
	fs.register()
	noResizeOp(t, fs, 800*time.Millisecond)
	for _, p := range []string{stale, other, bad, tiny, link, fifo, wrong} {
		eventually(t, 5*time.Second, "removed "+p, func() bool {
			_, err := os.Lstat(p)
			return os.IsNotExist(err)
		})
	}
	if _, err := os.Stat(target); err != nil {
		t.Errorf("symlink target touched: %v", err)
	}
}

// A group-writable restore directory is ignored.
func TestRestoreDirNotPrivate(t *testing.T) {
	old := restoreGrace
	restoreGrace = 200 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.liveSize = &[2]int{800, 600}
	writeRestoreFile(t, e, restoreRecord{Name: "demo", PID: fs.info.PID, Start: fs.info.Start,
		From: [2]int{640, 480}, Asked: [][2]int{{800, 600}}})
	if err := os.Chmod(RestoreDir(e.p.Runtime), 0o770); err != nil {
		t.Fatal(err)
	}
	e.start()
	fs.register()
	noResizeOp(t, fs, 700*time.Millisecond)
}

func mkfifo(path string) error { return unix.Mkfifo(path, 0o600) }

// A restore the session answers busy, or doesn't answer in time, is
// kept with its file and tried again until it goes through.
func TestRestoreRetriedWhenBusy(t *testing.T) {
	shortRetries(t)
	e := newEnv(t)
	fs := e.newSession("demo")
	busy := func() error {
		return &proto.RemoteError{Code: proto.CodeBusy, Message: "an input command is using the desktop"}
	}
	slow := func() error { time.Sleep(time.Second); return nil }
	fs.resizeHooks = []func() error{busy, slow, busy}
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	eventually(t, 5*time.Second, "the restore file", func() bool {
		_, err := readRestore(path)
		return err == nil
	})
	c.CloseNow()
	for i := range 3 {
		wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
		if _, err := readRestore(path); err != nil {
			t.Errorf("attempt %d: restore file: %v", i+1, err)
		}
	}
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	eventually(t, 5*time.Second, "the restore file removed", func() bool {
		_, err := os.Lstat(path)
		return os.IsNotExist(err)
	})
	select {
	case r := <-fs.resizes:
		t.Errorf("resize op %v after the restore went through", r)
	case <-time.After(time.Second):
	}
}

// A viewer that resizes while a restore waits to be retried takes it
// over: no retry runs, and its close restores the original size.
func TestRestoreRetryTakenOver(t *testing.T) {
	shortRetries(t)
	restoreRetryFirst = time.Second
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.resizeHooks = []func() error{func() error {
		return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"}
	}}
	d := e.start()
	fs.register()

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	c, rc = viewer(t, d, "demo", "")
	rc.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	select {
	case r := <-fs.resizes:
		t.Errorf("resize op %v while a viewer has the desktop resized", r)
	case <-time.After(1500 * time.Millisecond):
	}
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
}

// Retries stop when the session ends, and its file goes.
func TestRestoreRetryStopsWithSession(t *testing.T) {
	shortRetries(t)
	e := newEnv(t)
	fs := e.newSession("demo")
	busy := func() error { return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"} }
	fs.resizeHooks = []func() error{busy, busy, busy, busy, busy, busy, busy, busy}
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")
	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	fs.end()
	eventually(t, 5*time.Second, "the restore file removed", func() bool {
		_, err := os.Lstat(path)
		return os.IsNotExist(err)
	})
	for len(fs.resizes) > 0 {
		<-fs.resizes
	}
	select {
	case r := <-fs.resizes:
		t.Errorf("resize op %v after the session ended", r)
	case <-time.After(time.Second):
	}
}

// A restore file naming another session is logged with the reason. The
// dashboard waits for restore file writes and leaves no empty restore
// directory behind.
func TestRestoreDirCleanedOnExit(t *testing.T) {
	old := restoreGrace
	restoreGrace = 200 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	path := writeRestoreFile(t, e, restoreRecord{Name: "other", PID: fs.info.PID, Start: fs.info.Start, From: [2]int{640, 480}})
	if err := os.Rename(path, filepath.Join(filepath.Dir(path), "demo.json")); err != nil {
		t.Fatal(err)
	}
	d := e.start()
	fs.register()
	eventually(t, 5*time.Second, "the mismatch logged", func() bool {
		return strings.Contains(e.log.String(), `names session \"other\"`)
	})
	if strings.Contains(e.log.String(), "err=<nil>") {
		t.Errorf("log has err=<nil>:\n%s", e.log.String())
	}
	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	eventually(t, 5*time.Second, "the restore file", func() bool {
		_, err := readRestore(filepath.Join(RestoreDir(e.p.Runtime), "demo.json"))
		return err == nil
	})
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	d.cancel()
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(RestoreDir(e.p.Runtime)); !os.IsNotExist(err) {
		ents, _ := os.ReadDir(RestoreDir(e.p.Runtime))
		t.Errorf("restore directory left: %v %v", err, ents)
	}
}

// A viewer that enters Resize desktop at the size the desktop already
// has, while a restore waits to be retried, takes the restore over: the
// frontend sends that SetDesktopSize although it changes nothing, no
// retry runs under the viewer, and its close restores the original
// size.
func TestRestoreRetryTakenOverAtSameSize(t *testing.T) {
	shortRetries(t)
	restoreRetryFirst = time.Second
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.resizeHooks = []func() error{func() error {
		return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"}
	}}
	d := e.start()
	fs.register()

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	c, rc = viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	select {
	case r := <-fs.resizes:
		t.Errorf("resize op %v while a viewer is in Resize desktop", r)
	case <-time.After(2500 * time.Millisecond):
	}
	if w, h := fs.vnc.Size(); w != 800 || h != 600 {
		t.Errorf("desktop is %dx%d under the viewer, want 800x600", w, h)
	}
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
}

// A viewer that enters Resize desktop while a restore is being tried
// (the session holds the call and then answers busy) keeps the size from
// before the first resize, in memory and in the restore file, so a
// dashboard killed then leaves the right size to the next one.
func TestResizeDuringRestoreKeepsFrom(t *testing.T) {
	shortRetries(t)
	restoreTimeout = 5 * time.Second
	old := restoreGrace
	restoreGrace = 300 * time.Millisecond
	t.Cleanup(func() { restoreGrace = old })
	e := newEnv(t)
	fs := e.newSession("demo")
	orig := [2]int{fs.info.Width, fs.info.Height}
	held := make(chan struct{})
	release := make(chan struct{})
	busy := func() error { return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"} }
	fs.resizeHooks = []func() error{func() error {
		close(held)
		<-release
		return busy()
	}, busy, busy, busy, busy, busy, busy, busy}
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	// The session's size poll reports the new size.
	resized := fs.info
	resized.Width, resized.Height = 800, 600
	fs.reg.Update(resized)
	eventually(t, 5*time.Second, "the session reports 800x600", func() bool {
		return sessionsOf(t, d)["demo"].Width == 800
	})
	c.CloseNow()
	wantResizeOp(t, fs, orig[0], orig[1])
	<-held
	// The restore call is in flight: a new viewer resizes.
	c2, rc2 := viewer(t, d, "demo", "")
	rc2.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	var rec restoreRecord
	eventually(t, 5*time.Second, "the restore file names 900x700", func() bool {
		var err error
		rec, err = readRestore(path)
		if err != nil {
			return false
		}
		return slices.Contains(rec.Asked, [2]int{900, 700})
	})
	if rec.From != orig {
		t.Errorf("restore file has from %v while the restore was tried, want %v", rec.From, orig)
	}
	// In memory: what the session's detail says the restore goes to.
	if got := restoreHeader(t, d, "demo"); got != sizeString(size{orig[0], orig[1]}) {
		t.Errorf("%s is %q, want %dx%d", HeaderRestore, got, orig[0], orig[1])
	}

	// Killed now: the next dashboard gets what is on disk.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	_ = c2
	d.cancel()
	if err := d.wait(t, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// The stream closed on the way out and its restore was tried once
	// more (busy); waiting for it also orders that attempt before the
	// test's cleanup.
	wantResizeOp(t, fs, orig[0], orig[1])
	fs.mu.Lock()
	fs.resizeHooks = nil
	fs.liveSize = &[2]int{900, 700}
	fs.mu.Unlock()
	e.start()
	fs.register()
	wantResizeOp(t, fs, orig[0], orig[1])
}

// The session's detail names the size a pending restore goes back to,
// and nothing when there is none.
func TestRestoreHeader(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	if got := restoreHeader(t, d, "demo"); got != "" {
		t.Errorf("%s is %q before any resize", HeaderRestore, got)
	}
	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	want := sizeString(size{fs.info.Width, fs.info.Height})
	eventually(t, 5*time.Second, "the header", func() bool { return restoreHeader(t, d, "demo") == want })
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	eventually(t, 5*time.Second, "no header after the restore", func() bool { return restoreHeader(t, d, "demo") == "" })
}

// A viewer that leaves Resize desktop in the page asks for the size
// from before the first resize. That ends its part in the restore: the
// header goes, the file goes, and its close restores nothing.
func TestLeaveResizeEndsRestore(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")
	from := sizeString(size{fs.info.Width, fs.info.Height})

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	eventually(t, 5*time.Second, "the header", func() bool { return restoreHeader(t, d, "demo") == from })
	rc.setDesktopSize(fs.info.Width, fs.info.Height)
	waitFakeSize(t, fs, fs.info.Width, fs.info.Height)
	eventually(t, 5*time.Second, "no header after leaving Resize", func() bool { return restoreHeader(t, d, "demo") == "" })
	restoreFileGone(t, path)
	c.CloseNow()
	noResizeOp(t, fs, 500*time.Millisecond)
}

// With two viewers in Resize desktop, one leaving keeps the restore
// for the other, whose close restores.
func TestLeaveResizeKeepsOthers(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	from := sizeString(size{fs.info.Width, fs.info.Height})

	c1, rc1 := viewer(t, d, "demo", "")
	c2, rc2 := viewer(t, d, "demo", "")
	rc1.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	rc2.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	rc1.setDesktopSize(fs.info.Width, fs.info.Height)
	waitFakeSize(t, fs, fs.info.Width, fs.info.Height)
	rc2.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	if got := restoreHeader(t, d, "demo"); got != from {
		t.Errorf("%s is %q with one viewer still in Resize desktop, want %s", HeaderRestore, got, from)
	}
	c1.CloseNow()
	noResizeOp(t, fs, 300*time.Millisecond)
	c2.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
}

// A viewer leaves Resize desktop, the agent resizes the desktop, the
// viewer enters Resize desktop again. Its restore goes to the agent's
// size, not to the one from before the viewer's first resize.
func TestResizeAgainAfterAgentResize(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	rc.setDesktopSize(fs.info.Width, fs.info.Height)
	waitFakeSize(t, fs, fs.info.Width, fs.info.Height)
	eventually(t, 5*time.Second, "no header after leaving Resize", func() bool { return restoreHeader(t, d, "demo") == "" })
	// The agent's own resize, as the session's size poll reports it.
	agent := fs.info
	agent.Width, agent.Height = 1024, 768
	fs.reg.Update(agent)
	eventually(t, 5*time.Second, "1024x768", func() bool { return sessionsOf(t, d)["demo"].Width == 1024 })
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	eventually(t, 5*time.Second, "the header names the agent's size", func() bool { return restoreHeader(t, d, "demo") == "1024x768" })
	c.CloseNow()
	wantResizeOp(t, fs, 1024, 768)
}

// A restore waiting to be retried (no viewer in Resize desktop) ends
// when the session reports a size no viewer asked for: the agent resized
// the desktop.
func TestAgentResizeEndsPendingRestore(t *testing.T) {
	shortRetries(t)
	restoreRetryFirst = time.Second
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.resizeHooks = []func() error{func() error {
		return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"}
	}}
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")
	from := sizeString(size{fs.info.Width, fs.info.Height})

	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	c.CloseNow()
	wantResizeOp(t, fs, fs.info.Width, fs.info.Height)
	eventually(t, 5*time.Second, "the pending restore", func() bool { return restoreHeader(t, d, "demo") == from })
	// The session reports a size a viewer asked for: still pending.
	resized := fs.info
	resized.Width, resized.Height = 800, 600
	fs.reg.Update(resized)
	eventually(t, 5*time.Second, "800x600", func() bool { return sessionsOf(t, d)["demo"].Width == 800 })
	if got := restoreHeader(t, d, "demo"); got != from {
		t.Errorf("%s is %q after a size a viewer asked for, want %s", HeaderRestore, got, from)
	}
	resized.Width, resized.Height = 1024, 768
	fs.reg.Update(resized)
	eventually(t, 5*time.Second, "no header after the agent's resize", func() bool { return restoreHeader(t, d, "demo") == "" })
	restoreFileGone(t, path)
	noResizeOp(t, fs, 1500*time.Millisecond)
}

// Two restores in flight at once. The first (r1) succeeds after the
// second (r2, from a viewer that resized and closed while r1 was tried)
// started; r2 then answers busy. r2 stays on disk, so a dashboard killed
// now leaves it to the next one.
func TestOverlappingRestoresKeepFile(t *testing.T) {
	shortRetries(t)
	restoreRetryFirst, restoreRetryMax = 5*time.Second, 5*time.Second // keep r2 pending while we look
	restoreTimeout = 5 * time.Second
	e := newEnv(t)
	fs := e.newSession("demo")
	orig := [2]int{fs.info.Width, fs.info.Height}
	held1, rel1 := make(chan struct{}), make(chan struct{})
	held2, rel2 := make(chan struct{}), make(chan struct{})
	fs.resizeHooks = []func() error{
		func() error { close(held1); <-rel1; return nil },
		func() error { close(held2); <-rel2; return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"} },
	}
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")
	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	resized := fs.info
	resized.Width, resized.Height = 800, 600
	fs.reg.Update(resized)
	eventually(t, 5*time.Second, "800x600", func() bool { return sessionsOf(t, d)["demo"].Width == 800 })
	c.CloseNow()
	<-held1
	c2, rc2 := viewer(t, d, "demo", "")
	rc2.setDesktopSize(900, 700)
	waitFakeSize(t, fs, 900, 700)
	fs.mu.Lock()
	fs.liveSize = &[2]int{900, 700}
	fs.mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	c2.CloseNow()
	<-held2
	close(rel1)
	time.Sleep(500 * time.Millisecond)
	if _, err := readRestore(path); err != nil {
		t.Errorf("restore file with r2 in flight: %v", err)
	}
	close(rel2)
	eventually(t, 5*time.Second, "r2 pending", func() bool { return restoreHeader(t, d, "demo") != "" })
	time.Sleep(300 * time.Millisecond)
	rec, err := readRestore(path)
	if err != nil {
		t.Fatalf("restore file gone while a restore to %v is still pending: %v", orig, err)
	}
	if rec.From != orig {
		t.Errorf("restore file has from %v, want %v", rec.From, orig)
	}
}

// A restore that answers busy is saved again when it goes back to
// pending, whatever happened to its file meanwhile.
func TestBusyRestoreSavedAgain(t *testing.T) {
	shortRetries(t)
	restoreRetryFirst, restoreRetryMax = 5*time.Second, 5*time.Second
	restoreTimeout = 5 * time.Second
	e := newEnv(t)
	fs := e.newSession("demo")
	held, rel := make(chan struct{}), make(chan struct{})
	fs.resizeHooks = []func() error{func() error {
		close(held)
		<-rel
		return &proto.RemoteError{Code: proto.CodeBusy, Message: "busy"}
	}}
	d := e.start()
	fs.register()
	path := filepath.Join(RestoreDir(e.p.Runtime), "demo.json")
	c, rc := viewer(t, d, "demo", "")
	rc.setDesktopSize(800, 600)
	waitFakeSize(t, fs, 800, 600)
	eventually(t, 5*time.Second, "the restore file", func() bool {
		_, err := readRestore(path)
		return err == nil
	})
	c.CloseNow()
	<-held
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	close(rel)
	eventually(t, 5*time.Second, "the restore file saved again", func() bool {
		rec, err := readRestore(path)
		return err == nil && rec.From == [2]int{fs.info.Width, fs.info.Height}
	})
	_ = d
}
