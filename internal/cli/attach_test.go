package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// syncBuffer is a bytes.Buffer safe to read while a command writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// attachSession serves a fake session whose attach op holds the
// connection until release is closed, and reports on closedByClient
// when the client closed it first.
func attachSession(t *testing.T, e *testEnv, reply proto.AttachReply) (release chan struct{}, closedByClient chan struct{}) {
	release, closedByClient = make(chan struct{}), make(chan struct{})
	e.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		if req.Op != proto.OpAttach {
			return nil, &proto.RemoteError{Code: proto.CodeUnknownOp, Message: "unexpected op " + req.Op}
		}
		return proto.Hold(reply, func(c net.Conn) {
			eof := make(chan struct{})
			go func() {
				io.Copy(io.Discard, c)
				close(eof)
			}()
			select {
			case <-release:
			case <-eof:
				close(closedByClient)
			}
		}), nil
	})
	return release, closedByClient
}

func runAttach(t *testing.T, e *testEnv, ctx context.Context, args ...string) (*syncBuffer, chan int) {
	a, _, _ := e.app()
	a.ctx = ctx
	out := &syncBuffer{}
	a.stdout = out
	code := make(chan int, 1)
	go func() { code <- a.main(append([]string{"attach"}, args...)) }()
	testutil.Eventually(t, 5*time.Second, 10*time.Millisecond, "the attached line", func() bool { return strings.Contains(out.String(), "attached") })
	return out, code
}

func waitCode(t *testing.T, code chan int) int {
	t.Helper()
	select {
	case c := <-code:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("attach did not return")
		return -1
	}
}

func TestAttachSessionEnds(t *testing.T) {
	e := newTestEnv(t)
	asked := useSession(t, e.session("demo"), nil)
	co := proto.CoOwner{Owner: proto.Owner{PID: 4100, Exe: "/usr/lib/codex/codex", Cmdline: []string{"codex"}}, Attaches: 1}
	release, _ := attachSession(t, e, proto.AttachReply{Name: "demo", CoOwner: co})
	out, code := runAttach(t, e, context.Background(), "-s", "demo")
	if got := out.String(); got != "agent-display: attached to session \"demo\" as co-owner codex 4100; the session stays up until this process ends\n" {
		t.Fatalf("attached line %q", got)
	}
	close(release)
	if c := waitCode(t, code); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if !strings.HasSuffix(out.String(), "agent-display: session \"demo\" ended\n") {
		t.Fatalf("output %q", out.String())
	}
	if len(*asked) != 1 || (*asked)[0] != "demo" {
		t.Fatalf("looked up %v", *asked)
	}
}

// A signal (the context ending) detaches: attach closes the connection,
// says so and exits 0.
func TestAttachDetachesOnSignal(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	_, closed := attachSession(t, e, proto.AttachReply{Name: "demo", IsOwner: true,
		CoOwner: proto.CoOwner{Owner: proto.Owner{PID: 4000, Exe: "/usr/bin/claude"}, Attaches: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	out, code := runAttach(t, e, ctx, "--json")
	cancel()
	if c := waitCode(t, code); c != 0 {
		t.Fatalf("exit %d", c)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the session didn't see the connection close")
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("output %q", out.String())
	}
	var first, last attachEvent
	json.Unmarshal([]byte(lines[0]), &first)
	json.Unmarshal([]byte(lines[1]), &last)
	if first.Event != "attached" || !first.IsOwner || first.CoOwner == nil || first.CoOwner.PID != 4000 || first.PID == 0 {
		t.Fatalf("first %+v", first)
	}
	if last.Event != "detached" || last.Name != "demo" || last.CoOwner != nil {
		t.Fatalf("last %+v", last)
	}
}

func TestAttachErrors(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, proto.SessionInfo{}, &resolve.LookupError{Reason: "no session belongs to this process tree"})
	a, _, errb := e.app()
	if c := a.main([]string{"attach"}); c != proto.ExitNoSession || !strings.Contains(errb.String(), "no session belongs") {
		t.Fatalf("lookup failure: exit %d %q", c, errb)
	}

	useSession(t, e.session("demo"), nil)
	e.serve(t, "demo", func(context.Context, proto.Request) (any, error) {
		return nil, &proto.RemoteError{Code: proto.CodeStopping, Message: "the session is stopping"}
	})
	a, _, errb = e.app()
	if c := a.main([]string{"attach"}); c != proto.ExitFailure || !strings.Contains(errb.String(), `session "demo" is stopping`) {
		t.Fatalf("stopping: exit %d %q", c, errb)
	}
	a, _, _ = e.app()
	if c := a.main([]string{"attach", "extra"}); c != proto.ExitUsage {
		t.Fatalf("extra arg: exit %d", c)
	}
}

func TestListCoOwners(t *testing.T) {
	s := proto.SessionInfo{Owner: proto.Owner{PID: 4000, Cmdline: []string{"claude"}}}
	co := []proto.CoOwner{
		{Owner: proto.Owner{PID: 4100, Cmdline: []string{"codex"}}, Attaches: 2},
		{Owner: proto.Owner{PID: 4200, Exe: "/usr/bin/aider"}},
		{Owner: proto.Owner{PID: 4300, Exe: "/usr/bin/x"}},
		{Owner: proto.Owner{PID: 4400, Exe: "/usr/bin/y"}},
	}
	for _, c := range []struct {
		exited bool
		co     []proto.CoOwner
		want   string
	}{
		{false, nil, "claude 4000"},
		{true, co[:1], "claude 4000 (exited), codex 4100"},
		{false, co[:2], "claude 4000, codex 4100, aider 4200"},
		{false, co, "claude 4000, codex 4100, aider 4200, +2"},
	} {
		s.OwnerExited = c.exited
		if got := ownersLabel(s, c.co); got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}

	// --json always has the array.
	b, _ := json.Marshal(listEntries(context.Background(), newTestEnv(t).p, []proto.SessionInfo{{Name: "a"}}, time.Now()))
	if !strings.Contains(string(b), `"co_owners":[]`) {
		t.Fatalf("%s", b)
	}
	s.Name, s.CoOwners = "b", co[:1]
	b, _ = json.Marshal(listEntries(context.Background(), newTestEnv(t).p, []proto.SessionInfo{s}, time.Now()))
	var got []map[string]any
	json.Unmarshal(b, &got)
	if arr, ok := got[0]["co_owners"].([]any); !ok || len(arr) != 1 || arr[0].(map[string]any)["attaches"] != 2.0 {
		t.Fatalf("%s", b)
	}
}
