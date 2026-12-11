package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

//go:fix inline
func intp(n int) *int { return new(n) }

func TestFormatAction(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 3, 4, 120e6, time.Local)
	who := &proto.ActionWho{PID: 4242, Name: "claude"}
	tests := []struct {
		e    proto.Action
		want string
	}{
		{proto.Action{Time: at, DurationMS: 12, Source: "agent", Command: "click", Args: []string{"640", "400"}, Exit: new(0), Who: who},
			"12:03:04.120  agent    click 640 400             12ms  pid 4242 claude"},
		{proto.Action{Time: at, DurationMS: 1500, Source: "agent", Command: "type", Args: []string{"a b", "", "x\x1b[2Jy", "‮evil"}, Exit: new(0), Who: who},
			`12:03:04.120  agent    type "a b" "" "x\x1b[2Jy" "\u202eevil"  1.5s  pid 4242 claude`},
		{proto.Action{Time: at, DurationMS: 3, Source: "agent", Command: "click", Args: []string{"1", "2"}, Exit: new(3), Error: "waiting\x1b for ‮human", Who: who},
			"12:03:04.120  agent    click 1 2                 3ms  pid 4242 claude  exit 3: waiting  for human"},
		{proto.Action{Time: at, DurationMS: 4, Source: "agent", Command: "exec", Args: []string{"--", "make"}, Exec: true, Who: &proto.ActionWho{PID: 9}},
			"12:03:04.120  agent    exec -- make              4ms  pid 9  became the program, so its exit status is not known"},
		{proto.Action{Time: at, DurationMS: 8400, Source: "person", Event: "desktop"},
			"12:03:04.120  person   used the desktop for 8.4s"},
		{proto.Action{Time: at, Source: "person", Event: "desktop"},
			"12:03:04.120  person   used the desktop for under a second"},
		{proto.Action{Time: at, DurationMS: 125000, Source: "person", Event: "answered", Detail: "Done\nnow"},
			`12:03:04.120  person   answered "Done now" after 2m5s`},
		{proto.Action{Time: at, DurationMS: 30000, Source: "person", Event: "declined"},
			"12:03:04.120  person   declined after 30s"},
		{proto.Action{Time: at, DurationMS: 4200, Source: "agent", Event: "answered", Detail: "Approve", Who: &proto.ActionWho{PID: 4250, Name: "bash"}},
			`12:03:04.120  agent    answered "Approve" for the person after 4.2s  pid 4250 bash`},
		{proto.Action{Time: at, DurationMS: 30000, Source: "agent", Event: "declined"},
			"12:03:04.120  agent    declined for the person after 30s"},
		{proto.Action{Time: at, DurationMS: 30000, Source: "session", Event: "withdrawn", Detail: proto.ActionWithdrawnAsker, Who: who},
			"12:03:04.120  session  ask withdrawn after 30s: the asker stopped waiting; asked by pid 4242 claude"},
		{proto.Action{Time: at, DurationMS: 130000, Source: "session", Event: "withdrawn", Detail: proto.ActionWithdrawnStopped},
			"12:03:04.120  session  ask withdrawn after 2m10s: the session stopped"},
		{proto.Action{Time: at, Source: "agent", DurationMS: 130000, Command: "ask", Args: []string{"--timeout", "5m", "Log in,\nthen press Done"}, Exit: new(0), Who: who},
			`12:03:04.120  agent    ask --timeout 5m "Log in,\nthen press Done"  2m10s  pid 4242 claude`},
		{proto.Action{Time: at, Source: "agent", DurationMS: 3, Command: "answer", Args: []string{"--text", "(6 characters, hidden)", "Done"}, Exit: new(0), Who: who},
			`12:03:04.120  agent    answer --text "(6 characters, hidden)" Done  3ms  pid 4242 claude`},
		{proto.Action{Time: at, Source: "session", Event: "started", Detail: "1600x900 on :101", Who: who},
			"12:03:04.120  session  started, 1600x900 on :101, owner pid 4242 claude"},
		{proto.Action{Time: at, Source: "session", Event: "stopping", Detail: "agent-display stop from pid 4242 claude"},
			"12:03:04.120  session  stopping: agent-display stop from pid 4242 claude"},
		{proto.Action{Time: at, DurationMS: 62000, Source: "session", Event: "exited", PID: 4300, Exit: new(0), Args: []string{"xterm", "-T", "my term"}},
			`12:03:04.120  session  pid 4300 exited with status 0 after 1m2s: xterm -T "my term"`},
		{proto.Action{Time: at, DurationMS: 7200000, Source: "session", Event: "exited", PID: 4300, Signal: "SIGTERM"},
			"12:03:04.120  session  pid 4300 killed by SIGTERM after 2h0m"},
		{proto.Action{Time: at, Source: "session", Event: "new\nthing"},
			"12:03:04.120  session  new thing"},
	}
	for _, tt := range tests {
		if got := formatAction(tt.e); got != tt.want {
			t.Errorf("got\n%s\nwant\n%s", got, tt.want)
		}
	}
}

// actionsSession is a live fake session whose actions op serves the
// entries in log, as the session does.
type actionsSession struct {
	mu  sync.Mutex
	log []proto.Action
	// id is the session identity the replies carry, if set.
	id *proto.Identity
}

// replace makes the session look like a new one of the same name: id
// as its identity and a log of its own.
func (s *actionsSession) replace(id *proto.Identity, cmds ...string) {
	s.mu.Lock()
	s.id, s.log = id, nil
	s.mu.Unlock()
	for _, c := range cmds {
		s.add(c)
	}
}

func (s *actionsSession) add(cmd string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, proto.Action{Seq: int64(len(s.log) + 1), Time: time.Now(), Source: "agent", Command: cmd, Exit: new(0)})
}

func (s *actionsSession) handle(_ context.Context, req proto.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := req.Limit
	if limit == 0 {
		limit = proto.MaxActions
	}
	var out []proto.Action
	for _, a := range s.log {
		if a.Seq > req.After {
			out = append(out, a)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return proto.ActionsReply{Actions: out, Session: s.id}, nil
}

func TestActionsCommand(t *testing.T) {
	te := newTestEnv(t)
	liveSession(t, te, te.session("demo"))
	as := &actionsSession{}
	for _, c := range []string{"click", "move", "key"} {
		as.add(c)
	}
	fs := te.serve(t, "demo", as.handle)

	code, out, _ := runEnv(te, "actions", "-s", "demo", "-n", "2")
	if lines := strings.Split(strings.TrimSpace(out), "\n"); code != 0 || len(lines) != 2 || !strings.Contains(lines[0], "agent    move") || !strings.Contains(lines[1], "agent    key") {
		t.Errorf("text: %d %q", code, out)
	}
	code, out, _ = runEnv(te, "-s", "demo", "actions", "--json")
	var e proto.Action
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if code != 0 || len(lines) != 3 || json.Unmarshal([]byte(lines[2]), &e) != nil || e.Command != "key" || e.Seq != 3 {
		t.Errorf("json: %d %q", code, out)
	}
	if r := fs.requests(); r[0].Limit != 2 || r[1].Limit != defaultActions {
		t.Errorf("limits %d %d", r[0].Limit, r[1].Limit)
	}
	for _, bad := range [][]string{{"-n", "501"}, {"-n", "-1"}, {"extra"}} {
		if code, _, _ := runEnv(te, append([]string{"actions", "-s", "demo"}, bad...)...); code != proto.ExitUsage {
			t.Errorf("%q: exit %d", bad, code)
		}
	}
}

func TestActionsFollow(t *testing.T) {
	swap(t, &actionsPoll, 10*time.Millisecond)
	te := newTestEnv(t)
	liveSession(t, te, te.session("demo"))
	as := &actionsSession{}
	as.add("click")
	te.serve(t, "demo", as.handle)

	a, out, _ := te.app()
	ctx, cancel := context.WithCancel(context.Background())
	a.ctx = ctx
	done := make(chan int)
	go func() { done <- a.main([]string{"actions", "-s", "demo", "-n", "0", "--follow"}) }()
	time.Sleep(50 * time.Millisecond)
	as.add("move")
	as.add("type")
	// Long enough for many polls; the buffer is read once main returns.
	time.Sleep(300 * time.Millisecond)
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("exit %d", code)
	}
	got := out.String()
	if strings.Contains(got, "click") || !strings.Contains(got, "agent    move") || !strings.Contains(got, "agent    type") || strings.Count(got, "\n") != 2 {
		t.Errorf("follow printed %q", got)
	}
}

// A new session of the same name answers on the same socket path;
// follow notices, by the identity in the reply or, for a reply without
// one, by the first session's process being gone, and ends as for a
// session that ended.
func TestActionsFollowNewSession(t *testing.T) {
	swap(t, &actionsPoll, 10*time.Millisecond)
	for _, byIdentity := range []bool{true, false} {
		t.Run(fmt.Sprint("identity=", byIdentity), func(t *testing.T) {
			te := newTestEnv(t)
			s := liveSession(t, te, te.session("demo"))
			as := &actionsSession{}
			if byIdentity {
				as.id = new(s.ID())
			}
			var gone atomic.Bool
			swap(t, &processAlive, func(id proto.Identity) bool { return !gone.Load() })
			as.add("click")
			as.add("move")
			te.serve(t, "demo", as.handle)
			a, out, errb := te.app()
			done := make(chan int)
			go func() { done <- a.main([]string{"actions", "-s", "demo", "--follow"}) }()
			time.Sleep(50 * time.Millisecond)
			// The new session has three entries, so its seq 3 is after
			// the 2 already printed.
			if byIdentity {
				as.replace(&proto.Identity{PID: s.PID + 1, Start: s.Start}, "focus", "scroll", "resize")
			} else {
				gone.Store(true)
				as.replace(nil, "focus", "scroll", "resize")
			}
			select {
			case code := <-done:
				if code != 0 || !strings.Contains(errb.String(), `session "demo" ended`) {
					t.Errorf("exit %d, stderr %q", code, errb.String())
				}
				if got := out.String(); strings.Contains(got, "resize") || !strings.Contains(got, "move") {
					t.Errorf("printed %q", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("follow went on with the new session")
			}
		})
	}
}

func TestActionsFollowEnds(t *testing.T) {
	swap(t, &actionsPoll, 10*time.Millisecond)
	te := newTestEnv(t)
	liveSession(t, te, te.session("demo"))
	as := &actionsSession{}
	var mu sync.Mutex
	stopping := false
	te.serve(t, "demo", func(ctx context.Context, req proto.Request) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		if stopping {
			return nil, &proto.RemoteError{Code: proto.CodeStopping, Message: "the session is stopping"}
		}
		return as.handle(ctx, req)
	})
	a, _, errb := te.app()
	done := make(chan int)
	go func() { done <- a.main([]string{"actions", "-s", "demo", "--follow"}) }()
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	stopping = true
	mu.Unlock()
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(errb.String(), `session "demo" ended`) {
			t.Errorf("exit %d, stderr %q", code, errb.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("follow did not end with the session")
	}
}
