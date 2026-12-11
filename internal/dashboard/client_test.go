package dashboard

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestRotateDashboardLog(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "dashboard.log")
	os.WriteFile(p, make([]byte, 100), 0o600)
	rotateLog(p, 100)
	if _, err := os.Stat(p + ".1"); err == nil {
		t.Fatal("rotated at the cap")
	}
	os.WriteFile(p+".1", []byte("old"), 0o600)
	os.WriteFile(p, make([]byte, 101), 0o600)
	rotateLog(p, 100)
	if _, err := os.Stat(p); err == nil {
		t.Error("the log is still there")
	}
	if fi, err := os.Stat(p + ".1"); err != nil || fi.Size() != 101 {
		t.Errorf("rotated file: %v %v", fi, err)
	}
	// A link is never followed or renamed.
	os.Symlink("/etc/hostname", filepath.Join(dir, "l.log"))
	rotateLog(filepath.Join(dir, "l.log"), 0)
	if _, err := os.Lstat(filepath.Join(dir, "l.log")); err != nil {
		t.Error("a link was rotated")
	}
}

func TestDashboardEnv(t *testing.T) {
	got := dashboardEnv([]string{"A=1", "AGENT_DISPLAY_RUN=5:6", "AGENT_DISPLAY_RUNX=1", "B=2"})
	if !slices.Equal(got, []string{"A=1", "AGENT_DISPLAY_RUNX=1", "B=2"}) {
		t.Errorf("%q", got)
	}
}

// The session side: pong answers, callbacks, and a reconnect when the
// dashboard goes silent.
func TestClientAgainstFakeDashboard(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	l, err := net.Listen("unix", e.p.DashboardSock())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	conns := make(chan net.Conn, 10)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			conns <- c
		}
	}()
	fs := e.newSession("demo")
	done := make(chan error, 1)
	go func() {
		r, err := Register(t.Context(), fs.info, []proto.RunInfo{{ID: 3, Argv: []string{"x"}}}, fs.clientOptions())
		fs.reg = r
		done <- err
	}()
	c := <-conns
	lr := proto.NewLineReader(c, proto.MaxRegLine)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := lr.Next()
	if err != nil {
		t.Fatal(err)
	}
	var m proto.RegMsg
	json.Unmarshal(line, &m)
	if m.Type != proto.RegRegister || m.Session.Name != "demo" || len(m.Runs) != 1 {
		t.Fatalf("register %s", line)
	}
	n := 2
	proto.WriteLine(c, proto.RegMsg{Type: proto.RegViewers, Viewers: &n})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The dashboard is the process at the other end: this test.
	self, err := proc.Self()
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := fs.reg.Dashboard(); !ok || id != self {
		t.Errorf("dashboard %+v %v, want %+v", id, ok, self)
	}
	waitViewers(t, fs, 2)
	now := time.Now().Round(0)
	proto.WriteLine(c, proto.RegMsg{Type: proto.RegInput, At: &now})
	select {
	case in := <-fs.inputs:
		if !in[0].Equal(now) {
			t.Errorf("input at %v", in[0])
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no input callback")
	}
	proto.WriteLine(c, proto.RegMsg{Type: proto.RegStop})
	select {
	case <-fs.stops:
	case <-time.After(2 * time.Second):
		t.Fatal("no stop callback")
	}
	proto.WriteLine(c, proto.RegMsg{Type: proto.RegPing})
	line, err = lr.Next()
	if err != nil || !strings.Contains(string(line), `"pong"`) {
		t.Fatalf("pong %s %v", line, err)
	}
	fs.reg.Run(proto.RunInfo{ID: 4, Argv: []string{"y"}})
	fs.reg.Stopping()
	for _, want := range []string{`"update"`, `"stopping"`} {
		line, err = lr.Next()
		if err != nil || !strings.Contains(string(line), want) {
			t.Fatalf("want %s, got %s %v", want, line, err)
		}
	}

	// Silence: the session gives up after MissedPings intervals and
	// reconnects, sending everything again.
	began := time.Now()
	select {
	case c2 := <-conns:
		if took := time.Since(began); took < time.Duration(proto.MissedPings)*pingInterval {
			t.Errorf("reconnected after %v", took)
		}
		lr2 := proto.NewLineReader(c2, proto.MaxRegLine)
		_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
		line, err := lr2.Next()
		if err != nil || !strings.Contains(string(line), `"register"`) || !strings.Contains(string(line), `"id":4`) {
			t.Fatalf("re-register %s %v", line, err)
		}
		line, err = lr2.Next()
		if err != nil || !strings.Contains(string(line), `"stopping"`) {
			t.Fatalf("stopping again: %s %v", line, err)
		}
		// Not registered again until the dashboard answers.
		if id, ok := fs.reg.Dashboard(); ok {
			t.Errorf("dashboard %+v before the new connection was answered", id)
		}
		c2.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("no reconnect")
	}
	fs.reg.Close()
	fs.reg.Close()
	if id, ok := fs.reg.Dashboard(); ok {
		t.Errorf("dashboard %+v after Close", id)
	}
}
