package x11

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

func TestXvncArgs(t *testing.T) {
	got := XvncArgs(101, backend.StartOptions{Name: "demo", Dir: "/run/s/demo", Width: 1600, Height: 900})
	want := strings.Fields(`:101 -rfbunixpath /run/s/demo/vnc.sock -rfbunixmode 0600 -rfbport -1
		-SecurityTypes None -nolisten tcp -auth /run/s/demo/Xauthority
		-geometry 1600x900 -depth 24 -AlwaysShared -AcceptSetDesktopSize=1
		-SendPrimary=0 -SetPrimary=0 -UseBlacklist=0 -MaxCutText=4194304 -FrameRate 30 -desktop demo -Log *:stderr:0`)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestXvncTCPArgs(t *testing.T) {
	tcp := TCP{PortBase: 5900, PasswordFile: "/d/vncpasswd"}
	got := XvncTCPArgs(101, backend.StartOptions{Name: "demo", Dir: "/d", Width: 800, Height: 600}, tcp)
	want := strings.Fields(`:101 -rfbport 6001 -localhost -SecurityTypes VncAuth -PasswordFile /d/vncpasswd
		-nolisten tcp -auth /d/Xauthority
		-geometry 800x600 -depth 24 -AlwaysShared -AcceptSetDesktopSize=1
		-SendPrimary=0 -SetPrimary=0 -UseBlacklist=0 -MaxCutText=4194304 -FrameRate 30 -desktop demo -Log *:stderr:0`)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

// parseXauth reads entries of the binary Xauthority format.
func parseXauth(t *testing.T, b []byte) [][]string {
	t.Helper()
	var out [][]string
	r := bytes.NewReader(b)
	u16 := func() int {
		var v uint16
		if err := binary.Read(r, binary.BigEndian, &v); err != nil {
			t.Fatal(err)
		}
		return int(v)
	}
	for r.Len() > 0 {
		e := []string{strconv.Itoa(u16())}
		for range 4 {
			f := make([]byte, u16())
			if _, err := io.ReadFull(r, f); err != nil {
				t.Fatal(err)
			}
			e = append(e, string(f))
		}
		out = append(out, e)
	}
	return out
}

func TestWriteXauthority(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "Xauthority")
	cookie := []byte("0123456789abcdef")
	if err := writeXauthority(p, 123, cookie); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi, err)
	}
	b, _ := os.ReadFile(p)
	got := parseXauth(t, b)
	want := [][]string{{"65535", "", "123", "MIT-MAGIC-COOKIE-1", string(cookie)}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("entries %q", got)
	}
	// A planted symlink is not followed.
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	os.Symlink(target, link)
	if err := writeXauthority(link, 1, cookie); err == nil {
		t.Error("followed a symlink")
	}
	if _, err := os.Stat(target); err == nil {
		t.Error("created the symlink's target")
	}
}

const netUnix = `Num       RefCount Protocol Flags    Type St Inode Path
0000000000000000: 00000002 00000000 00010000 0001 01 1001 /tmp/.X11-unix/X100
0000000000000000: 00000002 00000000 00010000 0001 01 1002 @/tmp/.X11-unix/X100
0000000000000000: 00000002 00000000 00000000 0001 03 1003 /tmp/.X11-unix/X101
0000000000000000: 00000002 00000000 00010000 0001 01 1004 @/tmp/.X11-unix/X102
0000000000000000: 00000002 00000000 00010000 0001 01 1005
`

func TestUnixListeners(t *testing.T) {
	l := unixListeners(strings.NewReader(netUnix))
	want := map[string]bool{"/tmp/.X11-unix/X100": true, "@/tmp/.X11-unix/X100": true, "@/tmp/.X11-unix/X102": true}
	if !reflect.DeepEqual(l, want) {
		t.Errorf("%v", l)
	}
	ino := listenerInodes(strings.NewReader(netUnix), "/tmp/.X11-unix/X100", "@/tmp/.X11-unix/X100")
	if !reflect.DeepEqual(ino, []string{"1001", "1002"}) {
		t.Errorf("inodes %v", ino)
	}
	if ino := listenerInodes(strings.NewReader(netUnix), "/tmp/.X11-unix/X101"); len(ino) != 0 {
		t.Errorf("a connected socket counted as a listener: %v", ino)
	}
}

func TestCheckListenerInodes(t *testing.T) {
	fd := t.TempDir()
	os.Symlink("socket:[1001]", filepath.Join(fd, "3"))
	os.Symlink("socket:[1002]", filepath.Join(fd, "4"))
	os.Symlink("/dev/null", filepath.Join(fd, "0"))
	if err := checkListenerInodes([]string{"1001", "1002"}, fd, "X"); err != nil {
		t.Errorf("own sockets refused: %v", err)
	}
	err := checkListenerInodes([]string{"1001", "1009"}, fd, "X")
	if err == nil || !strings.Contains(err.Error(), "another process holds the display") {
		t.Errorf("impostor: %v", err)
	}
	if err := checkListenerInodes(nil, fd, "X"); err == nil {
		t.Error("no listener passed")
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(testutil.True(t))
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestAllocate(t *testing.T) {
	tmp := t.TempDir()
	x11 := filepath.Join(tmp, ".X11-unix")
	os.Mkdir(x11, 0o700)
	listen := map[string]bool{}
	a := &allocator{tmpDir: tmp, x11Dir: x11, listeners: func() map[string]bool { return listen }, alive: pidAlive}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pick := func(skip map[int]bool) int {
		t.Helper()
		n, err := a.pick(100, skip)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := pick(nil); n != 100 {
		t.Errorf("empty: %d", n)
	}
	// A live lock file, a socket without a lock, a listener on the
	// abstract name and a lock file without a pid all take a number.
	write(a.lockPath(100), "      "+strconv.Itoa(os.Getpid())+"\n")
	write(a.sockPath(101), "")
	listen["@"+a.sockPath(102)] = true
	write(a.lockPath(103), "garbage\n")
	os.Symlink("/nonexistent", a.lockPath(104))
	if n := pick(nil); n != 105 {
		t.Errorf("taken numbers: got %d, want 105", n)
	}
	if n := pick(map[int]bool{105: true}); n != 106 {
		t.Errorf("skip: %d", n)
	}
	// A lock whose pid is dead is stale: it and its socket are removed
	// and the number is used.
	write(a.lockPath(100), "      "+strconv.Itoa(deadPID(t))+"\n")
	write(a.sockPath(100), "")
	if n := pick(nil); n != 100 {
		t.Errorf("stale lock: got %d, want 100", n)
	}
	for _, p := range []string{a.lockPath(100), a.sockPath(100)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s not removed: %v", p, err)
		}
	}
	// A stale lock whose socket someone listens on stays.
	write(a.lockPath(100), strconv.Itoa(deadPID(t)))
	listen[a.sockPath(100)] = true
	if n := pick(nil); n == 100 {
		t.Error("used a number with a listener")
	}
	if _, err := a.pick(100, func() map[int]bool {
		m := map[int]bool{}
		for n := 100; n < 100+MaxDisplayTries; n++ {
			m[n] = true
		}
		return m
	}()); err == nil {
		t.Error("no error when every number is taken")
	}
	write(a.lockPath(107), strconv.Itoa(os.Getpid()))
	if !a.heldByOther(107, 1) || a.heldByOther(107, os.Getpid()) || a.heldByOther(100, 1) || a.heldByOther(103, 1) {
		t.Error("heldByOther")
	}
}

// fakeXServer answers one X connection setup with a screen of w by h,
// after checking the cookie.
func fakeXServer(t *testing.T, c net.Conn, cookie []byte, w, h int) {
	defer c.Close()
	var hdr [12]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		t.Error(err)
		return
	}
	nlen := int(binary.LittleEndian.Uint16(hdr[6:]))
	dlen := int(binary.LittleEndian.Uint16(hdr[8:]))
	rest := make([]byte, nlen+(4-nlen%4)%4+dlen+(4-dlen%4)%4)
	io.ReadFull(c, rest)
	name := string(rest[:nlen])
	data := rest[nlen+(4-nlen%4)%4:][:dlen]
	if hdr[0] != 'l' || name != cookieProto || !bytes.Equal(data, cookie) {
		reason := "bad auth"
		body := append([]byte(reason), 0, 0, 0, 0)[:8]
		out := []byte{0, byte(len(reason)), 11, 0, 0, 0, 2, 0}
		c.Write(append(out, body...))
		return
	}
	vendor := "Fake X"
	body := make([]byte, 32)
	binary.LittleEndian.PutUint16(body[16:], uint16(len(vendor)))
	body[20], body[21] = 1, 2
	body = append(body, vendor...)
	body = append(body, make([]byte, (4-len(vendor)%4)%4)...)
	body = append(body, make([]byte, 16)...) // 2 formats
	scr := make([]byte, 40)
	binary.LittleEndian.PutUint16(scr[20:], uint16(w))
	binary.LittleEndian.PutUint16(scr[22:], uint16(h))
	body = append(body, scr...)
	out := []byte{1, 0, 11, 0, 0, 0}
	out = binary.LittleEndian.AppendUint16(out, uint16(len(body)/4))
	c.Write(append(out, body...))
}

func TestXSetup(t *testing.T) {
	cookie := []byte("0123456789abcdef")
	a, b := net.Pipe()
	go fakeXServer(t, b, cookie, 1600, 900)
	w, h, err := xSetup(a, cookie)
	if err != nil || w != 1600 || h != 900 {
		t.Errorf("%d %d %v", w, h, err)
	}
	a, b = net.Pipe()
	go fakeXServer(t, b, cookie, 1600, 900)
	if _, _, err := xSetup(a, []byte("wrongwrongwrong!")); err == nil || !strings.Contains(err.Error(), "bad auth") {
		t.Errorf("wrong cookie: %v", err)
	}
}

// supervised builds a display whose X server never exits and whose
// window manager is prog, as Start leaves it.
func supervised(t *testing.T, prog string, now func() time.Time) *display {
	t.Helper()
	d := newDisplay(backend.StartOptions{Name: "t", Dir: t.TempDir()}, now)
	d.openboxPath = prog
	d.xvnc = &helper{done: make(chan struct{})}
	wm, err := d.startHelper("openbox", prog, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.wm = wm
	go d.superviseWM()
	t.Cleanup(func() { d.Stop(context.Background()) })
	return d
}

func TestOpenboxRestartLimit(t *testing.T) {
	d := supervised(t, testutil.False(t), time.Now)
	select {
	case <-d.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("still running after openbox kept failing")
	}
	if err := d.Err(); err == nil || errors.Is(err, backend.ErrDisplayDied) || !strings.Contains(err.Error(), "openbox exited 4 times") {
		t.Errorf("Err %v", err)
	}
}

func TestOpenboxRestartWindow(t *testing.T) {
	var mu sync.Mutex
	clock := time.Now()
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(25 * time.Second)
		return clock
	}
	// Exits 25 s apart: never more than 3 within a minute.
	d := supervised(t, testutil.False(t), now)
	select {
	case <-d.Done():
		t.Fatalf("gave up: %v", d.Err())
	case <-time.After(3 * time.Second):
	}
	d.Stop(context.Background())
	if d.Err() != nil {
		t.Errorf("Err after Stop: %v", d.Err())
	}
}

func TestStopIdempotent(t *testing.T) {
	d := supervised(t, "/bin/sleep", time.Now)
	_ = d // sleep without arguments exits at once; the restarts don't matter here
	d.Stop(context.Background())
	d.Stop(context.Background())
	select {
	case <-d.Done():
	default:
		t.Error("Done open after Stop")
	}
}

func TestCheckX11Dir(t *testing.T) {
	if err := CheckX11Dir(t.TempDir()); err == nil {
		t.Error("a user's directory passed")
	}
}
