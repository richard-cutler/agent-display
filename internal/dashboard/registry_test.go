package dashboard

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// rawReg is a registration connection driven by hand.
type rawReg struct {
	t  *testing.T
	c  net.Conn
	lr *proto.LineReader
}

func dialRaw(t *testing.T, e *env) *rawReg {
	t.Helper()
	c, err := net.Dial("unix", e.p.DashboardSock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &rawReg{t: t, c: c, lr: proto.NewLineReader(c, proto.MaxRegLine)}
}

func (r *rawReg) send(v any) {
	r.t.Helper()
	if err := proto.WriteLine(r.c, v); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rawReg) sendRaw(s string) {
	r.t.Helper()
	if _, err := r.c.Write([]byte(s + "\n")); err != nil {
		r.t.Fatal(err)
	}
}

// next reads the next message, or returns the error.
func (r *rawReg) next(timeout time.Duration) (proto.RegMsg, error) {
	_ = r.c.SetReadDeadline(time.Now().Add(timeout))
	line, err := r.lr.Next()
	if err != nil {
		return proto.RegMsg{}, err
	}
	var m proto.RegMsg
	if err := json.Unmarshal(line, &m); err != nil {
		r.t.Fatalf("bad line %q", line)
	}
	return m, nil
}

func TestRegistrationProtocol(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	e.newSession("demo")
	info := e.sessionInfo("demo")

	// The first message must be register.
	r := dialRaw(t, e)
	r.send(proto.RegMsg{Type: proto.RegUpdate, Session: &info})
	if _, err := r.next(2 * time.Second); err == nil {
		t.Fatal("dashboard answered a connection that didn't register")
	}

	r = dialRaw(t, e)
	r.sendRaw(`{"type":"register","session":` + mustJSON(info) + `,"future_field":true}`)
	m, err := r.next(2 * time.Second)
	if err != nil || m.Type != proto.RegViewers || m.Viewers == nil || *m.Viewers != 0 {
		t.Fatalf("first message %+v %v", m, err)
	}
	// Unknown types and fields are ignored.
	r.sendRaw(`{"type":"from-the-future","x":[1,2]}`)
	r.sendRaw(`{"type":"update","session":` + mustJSON(func() proto.SessionInfo { i := info; i.Width = 1024; return i }()) + `,"extra":{}}`)
	r.sendRaw(`not json`)
	eventually(t, 2*time.Second, "update applied", func() bool { return sessionsOf(t, d)["demo"].Width == 1024 })

	// Pings arrive; answering them keeps the registration.
	for range 4 {
		m, err := r.next(2 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if m.Type == proto.RegPing {
			r.send(proto.RegMsg{Type: proto.RegPong})
		}
	}
	if !sessionsOf(t, d)["demo"].Registered {
		t.Fatal("answered pings but not registered")
	}

	// Stop pong-ing: after 3 missed pings the dashboard drops the
	// connection. The session is still alive, so it stays listed,
	// unregistered.
	began := time.Now()
	pings := 0
	for {
		m, err := r.next(5 * time.Second)
		if err != nil {
			if !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "reset") {
				t.Logf("connection ended with %v", err)
			}
			break
		}
		if m.Type == proto.RegPing {
			pings++
		}
	}
	if pings != proto.MissedPings {
		t.Errorf("dropped after %d unanswered pings", pings)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("dropping took %v", took)
	}
	eventually(t, 2*time.Second, "unregistered", func() bool {
		s, ok := sessionsOf(t, d)["demo"]
		return ok && !s.Registered
	})

	// A new registration for the same name replaces an older one.
	r1 := dialRaw(t, e)
	r1.send(proto.RegMsg{Type: proto.RegRegister, Session: &info})
	if _, err := r1.next(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	r2 := dialRaw(t, e)
	r2.send(proto.RegMsg{Type: proto.RegRegister, Session: &info})
	if _, err := r2.next(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := r1.next(2 * time.Second); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("old registration not closed")
			}
			break
		}
	}
	if !sessionsOf(t, d)["demo"].Registered {
		t.Error("replacement not registered")
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
