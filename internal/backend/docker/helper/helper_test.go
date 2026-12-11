package helper

import (
	"bytes"
	"crypto/des"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestObfuscatePassword(t *testing.T) {
	// vncpasswd -f <<< password writes these bytes.
	got, err := ObfuscatePassword("password")
	if err != nil {
		t.Fatal(err)
	}
	if h := hex.EncodeToString(got); h != "dbd83cfd727a1458" {
		t.Errorf("got %s", h)
	}
	for _, pw := range []string{"", "123456789"} {
		if _, err := ObfuscatePassword(pw); err == nil {
			t.Errorf("%q: no error", pw)
		}
	}
}

func TestAuthResponse(t *testing.T) {
	challenge := []byte("0123456789abcdef")
	resp, err := AuthResponse(challenge, "secret")
	if err != nil {
		t.Fatal(err)
	}
	// The server decrypts with the same bit-reversed key.
	c, err := des.NewCipher(vncKey([]byte("secret")))
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, 16)
	c.Decrypt(plain[:8], resp[:8])
	c.Decrypt(plain[8:], resp[8:])
	if !bytes.Equal(plain, challenge) {
		t.Errorf("decrypted %q", plain)
	}
	// Passwords longer than 8 bytes are cut.
	long, _ := AuthResponse(challenge, "secret12XYZ")
	short, _ := AuthResponse(challenge, "secret12")
	if !bytes.Equal(long, short) {
		t.Error("long password not cut at 8 bytes")
	}
	if _, err := AuthResponse(challenge[:8], "x"); err == nil {
		t.Error("short challenge accepted")
	}
}

func TestNewPassword(t *testing.T) {
	a, b := NewPassword(), NewPassword()
	if len(a) != MaxPassword || a == b {
		t.Errorf("%q %q", a, b)
	}
	for _, c := range a {
		if !strings.ContainsRune(passwordChars, c) {
			t.Errorf("char %q", c)
		}
	}
}

func TestKeysAndConfig(t *testing.T) {
	if !ValidKey("0123456789abcdef") || ValidKey("0123456789ABCDEF") || ValidKey("../../etc") || ValidKey("abc") {
		t.Error("ValidKey")
	}
	if !ValidRunID("deadbeef") || ValidRunID("dead") || ValidRunID("dead/beef") {
		t.Error("ValidRunID")
	}
	ok := DisplayConfig{Key: "0123456789abcdef", Width: 800, Height: 600, Password: "abcdefgh", VNCPortBase: 5900, CDPPortBase: 9222}
	if err := ok.check(); err != nil {
		t.Errorf("good config: %v", err)
	}
	for name, mod := range map[string]func(*DisplayConfig){
		"key":      func(c *DisplayConfig) { c.Key = "x" },
		"size":     func(c *DisplayConfig) { c.Width = 0 },
		"password": func(c *DisplayConfig) { c.Password = "123456789" },
		"ports":    func(c *DisplayConfig) { c.VNCPortBase = 0 },
		"profile":  func(c *DisplayConfig) { c.Profile = "rel/dir" },
	} {
		c := ok
		mod(&c)
		if c.check() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestReaper(t *testing.T) {
	l := layout{root: filepath.Join(t.TempDir(), "root")}
	t0 := time.Unix(1000, 0)
	idle := idleState{since: t0}
	const grace = 10 * time.Second

	a, err := l.register("aaaaaaaaaaaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.register("bbbbbbbbbbbbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.register("aaaaaaaaaaaaaaaa"); err == nil {
		t.Error("registered the same key twice")
	}
	// A display that died without cleaning up leaves an unlocked dir.
	stale := l.display("cccccccccccccccc")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	if st := l.status(); st.Displays != 2 || st.Closing {
		t.Errorf("status %+v", st)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale dir left: %v", err)
	}

	if l.reapOnce(&idle, grace, t0.Add(time.Hour)) {
		t.Fatal("reaped with displays live")
	}
	if !idle.since.Equal(t0.Add(time.Hour)) || !idle.seen {
		t.Errorf("idle %+v", idle)
	}
	a.Unlock()
	b.Unlock()
	now := idle.since.Add(grace / 2)
	if l.reapOnce(&idle, grace, now) {
		t.Fatal("reaped inside the grace period")
	}
	if !l.reapOnce(&idle, grace, idle.since.Add(grace)) {
		t.Fatal("not reaped after the grace period")
	}
	if !l.status().Closing {
		t.Error("closing file missing")
	}
	if _, err := l.register("dddddddddddddddd"); !errors.Is(err, errClosing) {
		t.Errorf("register while closing: %v", err)
	}
}

func TestReaperStartAllowance(t *testing.T) {
	// With grace 0, a container that never had a display waits
	// StartAllowance for the display of the session that created it.
	l := layout{root: filepath.Join(t.TempDir(), "root")}
	if err := l.ensure(); err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1000, 0)
	idle := idleState{since: t0}
	if l.reapOnce(&idle, 0, t0.Add(time.Second)) {
		t.Fatal("reaped before the first display, inside the start allowance")
	}
	if l.reapOnce(&idle, 0, t0.Add(StartAllowance-time.Second)) {
		t.Fatal("reaped before the first display, inside the start allowance")
	}
	live, err := l.register("ffffffffffffffff")
	if err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(StartAllowance - time.Millisecond)
	if l.reapOnce(&idle, 0, t1) {
		t.Fatal("reaped with a display live")
	}
	live.Unlock()
	// Once a display came and went, grace 0 stops it at the next poll.
	if !l.reapOnce(&idle, 0, t1.Add(time.Millisecond)) {
		t.Fatal("not reaped after the display ended with grace 0")
	}

	// A container that never gets a display stops after the allowance.
	l2 := layout{root: filepath.Join(t.TempDir(), "root")}
	if err := l2.ensure(); err != nil {
		t.Fatal(err)
	}
	idle2 := idleState{since: t0}
	if !l2.reapOnce(&idle2, 0, t0.Add(StartAllowance)) {
		t.Fatal("not reaped after the start allowance")
	}
}

func TestUnpackEnv(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte("F=() {\n}\x00CR=x\r\x00PLAIN=over"))
	t.Setenv("PLAIN", "before")
	t.Setenv(proto.EnvPacked+"0", enc[:5])
	t.Setenv(proto.EnvPacked+"1", enc[5:])
	if err := unpackEnv(); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"F": "() {\n}", "CR": "x\r", "PLAIN": "over"} {
		if got := os.Getenv(k); got != v {
			t.Errorf("%s=%q, want %q", k, got, v)
		}
	}
	if _, ok := os.LookupEnv(proto.EnvPacked + "0"); ok {
		t.Error("chunk left in the environment")
	}
	os.Unsetenv("F")
	os.Unsetenv("CR")
	t.Setenv(proto.EnvPacked+"0", "not base64!")
	if err := unpackEnv(); err == nil {
		t.Error("bad chunk accepted")
	}
}

func TestReaperLockedLiveFile(t *testing.T) {
	// The live lock is a flock, so another open file description of the
	// same file (like the reaper's in another process) sees it held.
	l := layout{root: filepath.Join(t.TempDir(), "root")}
	live, err := l.register("eeeeeeeeeeeeeeee")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Unlock()
	if _, err := paths.TryLock(filepath.Join(l.display("eeeeeeeeeeeeeeee"), liveFile)); !errors.Is(err, paths.ErrLocked) {
		t.Errorf("TryLock: %v", err)
	}
}

func TestParseSignal(t *testing.T) {
	for in, want := range map[string]syscall.Signal{
		"TERM": syscall.SIGTERM, "SIGTERM": syscall.SIGTERM, "sigint": syscall.SIGINT, "9": syscall.SIGKILL, "hup": syscall.SIGHUP,
	} {
		got, err := ParseSignal(in)
		if err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"", "NOPE", "0", "99"} {
		if _, err := ParseSignal(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestRunRecords(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("aaaaaaaa", "123\n")
	write("bbbbbbbb", "1\n")
	write("cccccccc", "junk")
	write("dddddddd", "456")
	got := runGroups(dir)
	slices.Sort(got)
	if !slices.Equal(got, []int{123, 456}) {
		t.Errorf("runGroups %v", got)
	}
	if err := os.Symlink(filepath.Join(dir, "aaaaaaaa"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if _, ok := readRun(filepath.Join(dir, "link")); ok {
		t.Error("readRun followed a symlink")
	}
}

func TestMarked(t *testing.T) {
	proc := t.TempDir()
	env := func(pid, s string) {
		d := filepath.Join(proc, pid)
		os.MkdirAll(d, 0o700)
		if err := os.WriteFile(filepath.Join(d, "environ"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const key = "0123456789abcdef"
	env("100", EnvRunKey+"="+key+"\x00PATH=/bin\x00")
	env("101", "PATH=/bin\x00"+EnvRunKey+"="+key+"\x00")
	env("102", "PATH=/bin\x00"+EnvRunKey+"="+key+"00\x00")
	env("103", "X"+EnvRunKey+"="+key+"\x00")
	env("1", EnvRunKey+"="+key+"\x00")
	env("self", EnvRunKey+"="+key+"\x00")
	got := marked(proc, key)
	slices.Sort(got)
	if !slices.Equal(got, []int{100, 101}) {
		t.Errorf("marked %v", got)
	}
}

func TestStatusOf(t *testing.T) {
	c := exec.Command("sh", "-c", "exit 3")
	err := c.Run()
	if got := statusOf(c.ProcessState, err); got != 3 {
		t.Errorf("exit 3: %d", got)
	}
	c = exec.Command("sh", "-c", "kill -TERM $$")
	err = c.Run()
	if got := statusOf(c.ProcessState, err); got != 128+int(syscall.SIGTERM) {
		t.Errorf("TERM: %d", got)
	}
	if got := statusOf(nil, errors.New("x")); got != 127 {
		t.Errorf("nil: %d", got)
	}
}

func TestLinks(t *testing.T) {
	f := filepath.Join(t.TempDir(), "page.html")
	os.WriteFile(f, nil, 0o600)
	for s, want := range map[string]bool{
		"https://example.com/x": true,
		"http://localhost:3000": true,
		"file:///tmp/x.html":    true,
		f:                       true,
		f + ".missing":          false,
		"data:text/html,hi":     false,
		"javascript:alert(1)":   false,
		"https://":              false,
		"relative/path":         false,
	} {
		if got := browserTarget(s); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
	s := ShimScript("/opt/it's", "0123456789abcdef", "xdg-open")
	if !strings.Contains(s, `'/opt/it'\''s' helper open --key 0123456789abcdef --as xdg-open -- "$@"`) {
		t.Errorf("shim %q", s)
	}
}
