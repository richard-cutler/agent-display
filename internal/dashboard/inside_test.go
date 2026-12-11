package dashboard

import (
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// The detail of a session says when the request came from inside it.
// The fake session's pid is this test process, which also makes the
// request; a session whose pid is an unrelated child process isn't.
func TestInsideHeader(t *testing.T) {
	if _, err := os.Stat("/proc/net/tcp"); err != nil {
		t.Skip("insideSession reads /proc, which this system doesn't have")
	}
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	res, b := do(t, "GET", d.url(proto.PathSessions+"/demo"), "")
	if res.StatusCode != 200 || res.Header.Get(HeaderInside) != "1" {
		t.Errorf("request from the session's own process: %d %q %s", res.StatusCode, res.Header.Get(HeaderInside), b)
	}

	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	fs2 := e.newSession("other")
	fs2.info.PID = other.Process.Pid
	fs2.writeInfo()
	fs2.register()
	eventually(t, 5*time.Second, "other registered", func() bool { return sessionsOf(t, d)["other"].Registered })
	res, _ = do(t, "GET", d.url(proto.PathSessions+"/other"), "")
	if res.StatusCode != 200 || res.Header.Get(HeaderInside) != "" {
		t.Errorf("request from outside the session: %d %q", res.StatusCode, res.Header.Get(HeaderInside))
	}

	// A foreground run isn't the session's child; its registered pid
	// counts. Here the running run is this test process.
	fs3 := e.newSession("fg")
	fs3.info.PID = other.Process.Pid
	fs3.writeInfo()
	fs3.register(proto.RunInfo{ID: 1, Argv: []string{"browser"}, PID: os.Getpid(), StartedAt: time.Now()})
	eventually(t, 5*time.Second, "fg registered", func() bool { return sessionsOf(t, d)["fg"].Registered })
	res, _ = do(t, "GET", d.url(proto.PathSessions+"/fg"), "")
	if res.Header.Get(HeaderInside) != "1" {
		t.Errorf("request from a foreground run: %q", res.Header.Get(HeaderInside))
	}
}
