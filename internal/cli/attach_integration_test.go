//go:build integration

package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/deps"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// attach end to end: a real session owned by a sleep, an attach whose
// co-owner is this test process, the lookup from here through the
// co-owner, the session outliving its owner, and a SIGKILLed attach
// stopping it with exit 0.
func TestAttachEndToEnd(t *testing.T) {
	if err := deps.Check(); err != nil {
		t.Skipf("runtime packages missing: %v", err)
	}
	bin := testutil.BuildBinary(t)
	root := testutil.ShortTempDir(t)
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + root, "XDG_RUNTIME_DIR=" + filepath.Join(root, "rt"),
		"XDG_STATE_HOME=" + filepath.Join(root, "state"), "XDG_CONFIG_HOME=" + filepath.Join(root, "cfg"),
		"AGENT_DISPLAY_LISTEN=" + testutil.FreeAddr(t), "LANG=C.UTF-8"}
	if err := os.Mkdir(filepath.Join(root, "rt"), 0o700); err != nil {
		t.Fatal(err)
	}
	owner := exec.Command("sleep", "1000")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	ownerDone := make(chan struct{})
	go func() { owner.Wait(); close(ownerDone) }()
	t.Cleanup(func() { owner.Process.Kill(); <-ownerDone })

	sess := exec.Command(bin, "session", "--name", "shared", "--owner-pid", strconv.Itoa(owner.Process.Pid))
	sess.Env = env
	var serr bytes.Buffer
	sess.Stderr = &serr
	sout, _ := sess.StdoutPipe()
	if err := sess.Start(); err != nil {
		t.Fatal(err)
	}
	sessDone := make(chan error, 1)
	ready := make(chan bool, 1)
	go func() {
		sc := bufio.NewScanner(sout)
		ready <- sc.Scan() && strings.Contains(sc.Text(), "ready")
		for sc.Scan() {
		}
		sessDone <- sess.Wait()
	}()
	t.Cleanup(func() { sess.Process.Signal(syscall.SIGTERM) })
	select {
	case ok := <-ready:
		if !ok {
			t.Fatalf("no ready line; stderr:\n%s", serr.String())
		}
	case <-time.After(40 * time.Second):
		t.Fatalf("no ready line; stderr:\n%s", serr.String())
	}

	att := exec.Command(bin, "attach", "-s", "shared")
	att.Env = env
	aout, _ := att.StdoutPipe()
	if err := att.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { att.Process.Kill(); att.Wait() })
	sc := bufio.NewScanner(aout)
	if !sc.Scan() || !strings.Contains(sc.Text(), "attached to session \"shared\" as co-owner") {
		t.Fatalf("attach printed %q", sc.Text())
	}
	if !strings.Contains(sc.Text(), " "+strconv.Itoa(os.Getpid())+";") {
		t.Fatalf("co-owner is not this test (pid %d): %q", os.Getpid(), sc.Text())
	}

	run := func(args ...string) []byte {
		t.Helper()
		c := exec.Command(bin, args...)
		c.Env = env
		out, err := c.Output()
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	// This process finds the session without -s, through the co-owner.
	var who whoamiJSON
	if err := json.Unmarshal(run("whoami", "--json"), &who); err != nil {
		t.Fatal(err)
	}
	if who.Found == nil || *who.Found != "shared" || who.FoundCoOwner == nil || who.FoundCoOwner.PID != os.Getpid() {
		t.Fatalf("whoami %+v", who)
	}

	owner.Process.Kill()
	<-ownerDone
	testutil.Eventually(t, 10*time.Second, 50*time.Millisecond, "owner_exited in list", func() bool {
		var l []listEntry
		json.Unmarshal(run("list", "--json"), &l)
		return len(l) == 1 && l[0].OwnerExited && len(l[0].CoOwners) == 1 && l[0].CoOwners[0].PID == os.Getpid()
	})
	select {
	case err := <-sessDone:
		t.Fatalf("the session stopped with its owner: %v\n%s", err, serr.String())
	case <-time.After(500 * time.Millisecond):
	}

	att.Process.Kill()
	select {
	case err := <-sessDone:
		if err != nil {
			t.Fatalf("session exit: %v\n%s", err, serr.String())
		}
	case <-time.After(40 * time.Second):
		t.Fatalf("the session didn't stop after its last attach died:\n%s", serr.String())
	}
	if !strings.Contains(serr.String(), "the last attach process") {
		t.Errorf("log:\n%s", serr.String())
	}
}
