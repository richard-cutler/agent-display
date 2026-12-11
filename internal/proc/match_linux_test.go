package proc_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"golang.org/x/sys/unix"
)

func TestSameExe(t *testing.T) {
	exe, _ := os.Executable()
	if !proc.SameExe(os.Getpid(), exe) {
		t.Error("the test binary is not its own exe")
	}
	if proc.SameExe(os.Getpid(), "/bin/sh") || proc.SameExe(os.Getpid(), "") {
		t.Error("SameExe matched another file")
	}
	// A copy with the same name is a different file.
	cp := filepath.Join(t.TempDir(), filepath.Base(exe))
	b, _ := os.ReadFile(exe)
	os.WriteFile(cp, b, 0o755)
	if proc.SameExe(os.Getpid(), cp) {
		t.Error("a copy matched")
	}
}

func TestHoldsFlock(t *testing.T) {
	dir := t.TempDir()
	lock := filepath.Join(dir, "dashboard.lock")
	other := filepath.Join(dir, "other.lock")
	os.WriteFile(lock, nil, 0o600)
	os.WriteFile(other, nil, 0o600)
	// flock(1) holds the lock while sleep runs; its pid is the holder.
	holder := exec.Command("flock", "-x", lock, "sleep", "30")
	opener := exec.Command("sh", "-c", "exec 3<"+lock+"; sleep 30")
	for _, c := range []*exec.Cmd{holder, opener} {
		if err := c.Start(); err != nil {
			t.Skip("flock:", err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := proc.HoldsFlock(holder.Process.Pid, "dashboard.lock"); ok || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if p, ok := proc.HoldsFlock(holder.Process.Pid, "dashboard.lock"); !ok || p != lock {
		t.Errorf("holder: %q %v", p, ok)
	}
	if _, ok := proc.HoldsFlock(holder.Process.Pid, "other.lock"); ok {
		t.Error("holder holds other.lock")
	}
	// Having the file open is not holding the lock.
	time.Sleep(100 * time.Millisecond)
	if _, ok := proc.HoldsFlock(opener.Process.Pid, "dashboard.lock"); ok {
		t.Error("a process with the file open but no lock counts as the holder")
	}
}

func TestWithEnv(t *testing.T) {
	c := exec.Command("sleep", "30")
	c.Env = []string{"PATH=/bin:/usr/bin", "AGENT_DISPLAY_TEST_MARK=xyz:1"}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	found := func(v string) bool {
		for _, id := range proc.WithEnv("AGENT_DISPLAY_TEST_MARK", map[string]bool{v: true}) {
			if id.PID == c.Process.Pid {
				return true
			}
		}
		return false
	}
	if !found("xyz:1") {
		t.Error("marked process not found")
	}
	if found("xyz:2") || found("xyz") {
		t.Error("found with another value")
	}
}

// envHomeFS makes TestHoldsFlockFileSystems also test a directory under
// the real $HOME/.cache when it is set to 1.
const envHomeFS = "AGENT_DISPLAY_TEST_HOME_FS"

// lockDirs are directories on the file systems the lock check must work
// on: TMPDIR (often tmpfs, overlayfs in the test image) and /dev/shm
// (tmpfs). With AGENT_DISPLAY_TEST_HOME_FS=1 there is also one under
// $HOME/.cache, for a home on a file system such as btrfs, where
// /proc/locks names files by another device number than stat. That one
// is opt-in because it writes outside the test's temporary directories.
func lockDirs(t *testing.T) []string {
	dirs := []string{t.TempDir()}
	if d, err := os.MkdirTemp("/dev/shm", "adlk"); err == nil {
		t.Cleanup(func() { os.RemoveAll(d) })
		dirs = append(dirs, d)
	}
	if os.Getenv(envHomeFS) != "1" {
		return dirs
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("%s=1: %v", envHomeFS, err)
	}
	d, err := os.MkdirTemp(filepath.Join(home, ".cache"), "adlk")
	if err != nil {
		t.Fatalf("%s=1: %v", envHomeFS, err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return append(dirs, d)
}

func fsName(dir string) string {
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) != nil {
		return "?"
	}
	switch st.Type {
	case unix.TMPFS_MAGIC:
		return "tmpfs"
	case unix.BTRFS_SUPER_MAGIC:
		return "btrfs"
	case unix.OVERLAYFS_SUPER_MAGIC:
		return "overlayfs"
	case unix.EXT4_SUPER_MAGIC:
		return "ext4"
	}
	return "other"
}

func TestHoldsFlockFileSystems(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock(1)")
	}
	for _, dir := range lockDirs(t) {
		t.Run(fsName(dir), func(t *testing.T) {
			lock := filepath.Join(dir, "dashboard.lock")
			os.WriteFile(lock, nil, 0o600)
			holder := exec.Command("flock", "-x", lock, "sleep", "30")
			opener := exec.Command("sh", "-c", "exec 3<"+lock+"; sleep 30")
			for _, c := range []*exec.Cmd{holder, opener} {
				if err := c.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { c.Process.Kill(); c.Wait() })
			}
			deadline := time.Now().Add(5 * time.Second)
			for !proc.HoldsFlockOn(holder.Process.Pid, lock) && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if p, ok := proc.HoldsFlock(holder.Process.Pid, "dashboard.lock"); !ok || p != lock {
				t.Errorf("HoldsFlock(holder) = %q, %v", p, ok)
			}
			if !proc.HoldsFlockOn(holder.Process.Pid, lock) {
				t.Error("HoldsFlockOn(holder) is false")
			}
			// Another file with the same name is not the lock file.
			other := filepath.Join(t.TempDir(), "dashboard.lock")
			os.WriteFile(other, nil, 0o600)
			if proc.HoldsFlockOn(holder.Process.Pid, other) {
				t.Error("HoldsFlockOn matched another file")
			}
			time.Sleep(50 * time.Millisecond)
			if _, ok := proc.HoldsFlock(opener.Process.Pid, "dashboard.lock"); ok {
				t.Error("an open file without the lock counts")
			}
			if proc.HoldsFlockOn(opener.Process.Pid, lock) {
				t.Error("HoldsFlockOn: an open file without the lock counts")
			}
			// A process blocked waiting for the lock doesn't hold it.
			waiter := exec.Command("flock", "-x", lock, "true")
			if err := waiter.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { waiter.Process.Kill(); waiter.Wait() })
			time.Sleep(100 * time.Millisecond)
			if _, ok := proc.HoldsFlock(waiter.Process.Pid, "dashboard.lock"); ok {
				t.Error("a blocked waiter counts as the holder")
			}
		})
	}
}

func TestSameExeReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prog")
	b, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Skip(err)
	}
	if err := os.WriteFile(path, b, 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(path, "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	if !proc.SameExe(c.Process.Pid, path) {
		t.Fatal("SameExe before the replacement")
	}
	// An upgrade: a new file renamed over the old one.
	tmp := filepath.Join(dir, ".prog.new")
	os.WriteFile(tmp, append(b, 0), 0o755)
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if !proc.SameExe(c.Process.Pid, path) {
		t.Error("SameExe after the binary was replaced on disk")
	}
	if proc.SameExe(c.Process.Pid, filepath.Join(dir, "other")) {
		t.Error("matched another path")
	}
	if !proc.SameExeAsSelf(os.Getpid()) || proc.SameExeAsSelf(c.Process.Pid) {
		t.Error("SameExeAsSelf")
	}
}

func TestWithEnvValues(t *testing.T) {
	c := exec.Command("sleep", "30")
	c.Env = []string{"PATH=/bin:/usr/bin", "AGENT_DISPLAY_TEST_MARK=v:2"}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	ms, complete := proc.WithEnvValues("AGENT_DISPLAY_TEST_MARK", map[string]bool{"v:1": true, "v:2": true}, 10*time.Second)
	found := false
	for _, m := range ms {
		if m.PID == c.Process.Pid {
			found = m.Value == "v:2"
		}
	}
	if !found {
		t.Errorf("not found with its value: %v (complete %v)", ms, complete)
	}
	// A scan that runs out of time says so and returns promptly.
	start := time.Now()
	if _, complete := proc.WithEnvValues("AGENT_DISPLAY_TEST_MARK", map[string]bool{"v:2": true}, time.Nanosecond); complete {
		t.Log("the scan finished within a nanosecond")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("a timed-out scan took %v", d)
	}
	if ms, complete := proc.WithEnvValues("K", nil, time.Second); ms != nil || !complete {
		t.Error("no values")
	}
}
