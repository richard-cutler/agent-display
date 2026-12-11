package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// askSession is a fake session for ask and answer: its ask op holds the
// connection until a value arrives on answers (written as the result
// line; nil closes without one) or the client closes it.
type askSession struct {
	answers chan any
	// closed is closed when a client closed its ask connection first.
	closed chan struct{}

	mu      sync.Mutex
	asks    []proto.Request
	open    *proto.Ask
	answerd []proto.Request
	// answerErr answers the answer op.
	answerErr error
	// openDelay holds back the reply to the ask op.
	openDelay time.Duration
}

func newAskSession(t *testing.T, e *testEnv) *askSession {
	s := &askSession{answers: make(chan any, 1), closed: make(chan struct{})}
	e.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch req.Op {
		case proto.OpInfo:
			return proto.InfoReply{SessionInfo: proto.SessionInfo{Name: "demo", Ask: s.open}}, nil
		case proto.OpAnswer:
			s.answerd = append(s.answerd, req)
			if s.answerErr != nil {
				return nil, s.answerErr
			}
			return proto.Empty{}, nil
		case proto.OpAsk:
			s.asks = append(s.asks, req)
			time.Sleep(s.openDelay)
			a := proto.Ask{ID: "abc123", Message: req.Message, Choices: proto.AskChoices(req.Choices), Input: req.Input, Since: time.Now()}
			return proto.Hold(proto.AskReply{Ask: a}, func(c net.Conn) {
				eof := make(chan struct{})
				go func() {
					io.Copy(io.Discard, c)
					close(eof)
				}()
				select {
				case v := <-s.answers:
					if v != nil {
						proto.WriteLine(c, v)
					}
				case <-eof:
					close(s.closed)
				}
			}), nil
		}
		return nil, &proto.RemoteError{Code: proto.CodeUnknownOp, Message: "unexpected op " + req.Op}
	})
	return s
}

func (s *askSession) askReqs() []proto.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asks)
}

func (s *askSession) waitClosed(t *testing.T) {
	t.Helper()
	select {
	case <-s.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the ask connection was not closed")
	}
}

func runAsk(e *testEnv, ctx context.Context, args ...string) (int, string, string) {
	a, out, errb := e.app()
	a.ctx = ctx
	code := a.main(append([]string{"ask"}, args...))
	return code, out.String(), errb.String()
}

func TestAskUsage(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "wrong number of arguments"},
		{[]string{"one", "two"}, "wrong number of arguments"},
		{[]string{""}, "the message is empty"},
		{[]string{"tab\there"}, "control character U+0009"},
		{[]string{strings.Repeat("x", proto.MaxAskMessage+1)}, "2001 characters"},
		{[]string{"m", "--choice", "A", "--choice", "A"}, `choice "A" is given twice`},
		{[]string{"m", "--choice", ""}, "choice 1 is empty"},
		{[]string{"m", "--choice", strings.Repeat("c", 65)}, "65 characters"},
		{[]string{"m", "--timeout", "-1s"}, "must not be negative"},
		{[]string{"m", "--timeout", "soon"}, "invalid value"},
		{[]string{"m", "--bogus"}, "flag provided but not defined"},
	} {
		code, out, errs := runAsk(e, context.Background(), c.args...)
		if code != proto.ExitUsage || out != "" || !strings.Contains(errs, c.want) {
			t.Errorf("%q: exit %d %q %q, want %q", c.args, code, out, errs, c.want)
		}
	}
	nine := []string{"m"}
	for i := range 9 {
		nine = append(nine, "--choice", string(rune('A'+i)))
	}
	if code, _, errs := runAsk(e, context.Background(), nine...); code != proto.ExitUsage || !strings.Contains(errs, "9 choices") {
		t.Errorf("nine choices: %d %q", code, errs)
	}
}

func TestAskAnswered(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	s.answers <- proto.AskResult{Choice: "Can't", Text: "the password\nis expired"}
	code, out, errs := runAsk(e, context.Background(), "-s", "demo", "Log in\nthen press Done", "--choice", "Done", "--choice", "Can't", "--input")
	if code != 0 || out != "Can't\nthe password\nis expired\n" {
		t.Errorf("exit %d, %q %q", code, out, errs)
	}
	if errs != "agent-display: asked a person on session \"demo\"; waiting for an answer in the dashboard\n" {
		t.Errorf("stderr %q", errs)
	}
	r := s.askReqs()[0]
	if r.Message != "Log in\nthen press Done" || !slices.Equal(r.Choices, []string{"Done", "Can't"}) || !r.Input {
		t.Errorf("request %+v", r)
	}

	// Without text, only the label.
	s.answers <- proto.AskResult{Choice: "Done"}
	if code, out, _ := runAsk(e, context.Background(), "Done yet?"); code != 0 || out != "Done\n" {
		t.Errorf("label only: %d %q", code, out)
	}
	if c := s.askReqs()[1].Choices; len(c) != 0 {
		t.Errorf("default choices sent: %q", c)
	}

	// --json.
	s.answers <- proto.AskResult{Choice: "Done", Text: "ok"}
	code, out, _ = runAsk(e, context.Background(), "--json", "Ready?", "--input")
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); code != 0 || err != nil {
		t.Fatalf("json: %d %q %v", code, out, err)
	}
	if got["id"] != "abc123" || got["choice"] != "Done" || got["text"] != "ok" || got["declined"] != false || got["timed_out"] != false {
		t.Errorf("json %v", got)
	}
	if _, ok := got["waited_ms"].(float64); !ok || len(got) != 6 {
		t.Errorf("json %v", got)
	}
}

func TestAskDeclined(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	s.answers <- proto.AskResult{Declined: true, Text: "not now"}
	code, out, errs := runAsk(e, context.Background(), "Approve?")
	if code != proto.ExitDeclined || out != "not now\n" || !strings.HasSuffix(errs, "agent-display: the person declined\n") {
		t.Errorf("exit %d, %q %q", code, out, errs)
	}
	s.answers <- proto.AskResult{Declined: true}
	code, out, _ = runAsk(e, context.Background(), "--json", "Approve?")
	if code != proto.ExitDeclined || !strings.Contains(out, `"declined":true`) || !strings.Contains(out, `"choice":""`) {
		t.Errorf("json: exit %d, %q", code, out)
	}
}

func TestAskTimeout(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	start := time.Now()
	code, out, errs := runAsk(e, context.Background(), "--timeout", "100ms", "--json", "Anyone?")
	if code != proto.ExitTimeout || !strings.Contains(errs, "ask: no answer after 100ms; the question was withdrawn") {
		t.Errorf("exit %d, %q", code, errs)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Error("returned before the timeout")
	}
	var got askOutput
	if err := json.Unmarshal([]byte(out), &got); err != nil || !got.TimedOut || got.ID != "abc123" || got.WaitedMS < 100 {
		t.Errorf("json %q %v", out, err)
	}
	s.waitClosed(t)
}

func TestAskInterrupted(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	code, out, errs := runAsk(e, ctx, "Anyone?")
	if code != proto.ExitFailure || out != "" || !strings.Contains(errs, "ask: interrupted; the question was withdrawn") {
		t.Errorf("exit %d, %q %q", code, out, errs)
	}
	s.waitClosed(t)
}

// A signal that lands while the ask is still opening reads the same.
func TestAskInterruptedWhileOpening(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	s.mu.Lock()
	s.openDelay = 500 * time.Millisecond
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	code, out, errs := runAsk(e, ctx, "Anyone?")
	if code != proto.ExitFailure || out != "" || !strings.Contains(errs, "ask: interrupted; the question was withdrawn") {
		t.Errorf("exit %d, %q %q", code, out, errs)
	}
}

func TestAskSessionEnds(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	s.answers <- proto.ErrorReply{Error: "the session is stopping", Code: proto.CodeStopping}
	if code, out, errs := runAsk(e, context.Background(), "Anyone?"); code != proto.ExitFailure || out != "" ||
		!strings.Contains(errs, `ask: session "demo" ended before the person answered`) {
		t.Errorf("stopping: exit %d, %q %q", code, out, errs)
	}
	s.answers <- nil
	if code, _, errs := runAsk(e, context.Background(), "Anyone?"); code != proto.ExitFailure || !strings.Contains(errs, "ended before the person answered") {
		t.Errorf("closed: exit %d, %q", code, errs)
	}
}

func TestAskRefused(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	msg := `another ask is open on this session: "Log in", asked by claude (pid 4242) 3s ago; wait for it to close`
	e.serve(t, "demo", func(context.Context, proto.Request) (any, error) {
		return nil, &proto.RemoteError{Code: proto.CodeAskOpen, Message: msg}
	})
	if code, _, errs := runAsk(e, context.Background(), "Mine?"); code != proto.ExitFailure || errs != "agent-display: ask: session \"demo\": "+msg+"\n" {
		t.Errorf("exit %d, %q", code, errs)
	}
}

func TestAnswer(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	s := newAskSession(t, e)
	run := func(args ...string) (int, string, string) {
		a, out, errb := e.app()
		code := a.main(append([]string{"answer"}, args...))
		return code, out.String(), errb.String()
	}
	if code, _, errs := run(); code != proto.ExitFailure || !strings.Contains(errs, `no ask is open on session "demo"`) {
		t.Errorf("no ask: %d %q", code, errs)
	}
	s.mu.Lock()
	s.open = &proto.Ask{ID: "q1", Message: "Which?", Choices: []string{"Left", "Right"}, Input: true}
	s.mu.Unlock()
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, `the ask has 2 choices; give one of "Left", "Right"`},
		{[]string{"Up"}, `"Up" is not one of the ask's choices`},
		{[]string{"Left", "--decline"}, "not both"},
		{[]string{"Left", "Right"}, "wrong number of arguments"},
		{[]string{"Left", "--text", strings.Repeat("x", proto.MaxAskReply+1)}, "4097 bytes"},
	} {
		if code, _, errs := run(c.args...); code != proto.ExitUsage || !strings.Contains(errs, c.want) {
			t.Errorf("%q: %d %q, want %q", c.args, code, errs, c.want)
		}
	}
	if code, out, errs := run("Right", "--text", "the second one"); code != 0 || out != "" || errs != "" {
		t.Errorf("answer: %d %q %q", code, out, errs)
	}
	if code, _, errs := run("--decline", "--text", "no"); code != 0 {
		t.Errorf("decline: %d %q", code, errs)
	}
	s.mu.Lock()
	got := slices.Clone(s.answerd)
	s.open = &proto.Ask{ID: "q2", Message: "Done?", Choices: []string{"Done"}}
	s.mu.Unlock()
	if len(got) != 2 || got[0].ID != "q1" || got[0].Choice != "Right" || got[0].Text != "the second one" || got[0].Decline ||
		got[1].ID != "q1" || got[1].Choice != "" || !got[1].Decline || got[1].Text != "no" {
		t.Errorf("answers %+v", got)
	}

	// One choice: CHOICE may be left out; no text field.
	if code, _, errs := run("-s", "demo"); code != 0 {
		t.Errorf("default choice: %d %q", code, errs)
	}
	if code, _, errs := run("--text", "x"); code != proto.ExitUsage || !strings.Contains(errs, "no text field") {
		t.Errorf("text without input: %d %q", code, errs)
	}
	s.mu.Lock()
	if last := s.answerd[len(s.answerd)-1]; last.ID != "q2" || last.Choice != "Done" {
		t.Errorf("default choice answer %+v", last)
	}
	s.answerErr = &proto.RemoteError{Code: proto.CodeNoAsk, Message: "ask q2 is no longer open"}
	s.mu.Unlock()
	if code, _, errs := run(); code != proto.ExitFailure || !strings.Contains(errs, `the ask on session "demo" closed before the answer arrived`) {
		t.Errorf("no_ask: %d %q", code, errs)
	}
}

// While an ask is open, input commands are refused with exit 3 and a
// message quoting the ask; reading still works.
func TestInputRefusedWhileAsking(t *testing.T) {
	e := newControlEnv(t)
	e.mu.Lock()
	e.ask = &proto.Ask{ID: "q", Message: "Please log in\nwith the test account", Choices: []string{"Done"}}
	e.mu.Unlock()
	want := "agent-display: waiting for a person to answer \"Please log in with the test account\"; input is refused until then (--force overrides)\n"
	for _, args := range [][]string{
		{"click", "1", "2"}, {"type", "x"}, {"key", "Return"}, {"clip", "--set", "x"}, {"focus", "0x1"},
	} {
		if code, out, errs := runCLI("", args...); code != proto.ExitHumanActive || out != "" || errs != want {
			t.Errorf("%q: exit %d, %q %q", args, code, out, errs)
		}
	}
	if got := e.calls(); len(got) != 0 {
		t.Errorf("tools ran while asking: %q", got)
	}
	for _, args := range [][]string{{"windows"}, {"clip"}, {"shot", "-o", filepath.Join(t.TempDir(), "a.png")}, {"click", "1", "2", "--force"}} {
		if code, _, errs := runCLI("", args...); code != 0 {
			t.Errorf("%q while asking: %d %q", args, code, errs)
		}
	}
}
