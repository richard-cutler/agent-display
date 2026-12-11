//go:build integration

package itest

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The image has what the backend and ctl need, and StartX gives a
// display the X tools can use with the cookie.
func TestStartX(t *testing.T) {
	x := StartX(t, Options{Width: 800, Height: 600, Openbox: true})
	env := append(os.Environ(), x.Env()...)
	out, err := run(env, "/usr/bin/xdotool", "getdisplaygeometry")
	if err != nil || strings.TrimSpace(out) != "800 600" {
		t.Fatalf("xdotool: %q %v\n%s", out, err, x.Log())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		out, err = run(env, "/usr/bin/wmctrl", "-m")
		if err == nil && strings.Contains(out, "Openbox") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("wmctrl -m: %q %v\n%s", out, err, x.Log())
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Without the cookie the server refuses clients.
	if _, err := run(append(os.Environ(), "DISPLAY="+x.Display, "XAUTHORITY=/nonexistent"), "/usr/bin/xdotool", "getdisplaygeometry"); err == nil {
		t.Error("connected without the cookie")
	}
}

func run(env []string, prog string, args ...string) (string, error) {
	cmd := exec.Command(prog, args...)
	cmd.Env = env
	b, err := cmd.CombinedOutput()
	return string(b), err
}
