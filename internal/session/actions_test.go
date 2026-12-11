package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// readActionLog parses actions.log.
func readActionLog(t *testing.T, path string) []proto.Action {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []proto.Action
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var a proto.Action
		if err := json.Unmarshal(sc.Bytes(), &a); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		out = append(out, a)
	}
	return out
}

func (h *harness) actions(req proto.Request) []proto.Action {
	h.t.Helper()
	req.Op = proto.OpActions
	var r proto.ActionsReply
	if err := h.call(req, &r); err != nil {
		h.t.Fatal(err)
	}
	return r.Actions
}

func (r *fakeReg) sentActions() []proto.Action {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]proto.Action(nil), r.actions...)
}

// askEntries are the ask entries sent to the dashboard so far.
func (r *fakeReg) askEntries() []proto.Action {
	var out []proto.Action
	for _, a := range r.sentActions() {
		switch a.Event {
		case proto.ActionEventAnswered, proto.ActionEventDeclined, proto.ActionEventWithdrawn:
			out = append(out, a)
		}
	}
	return out
}

func TestActionLog(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.Config.Session.KeepLogs = true
		o.Config.Session.HumanIdle.Duration = 300 * time.Millisecond
	})
	h.waitReady()

	// The session's own first entry names its owner.
	got := h.actions(proto.Request{})
	if len(got) != 1 || got[0].Seq != 1 || got[0].Source != proto.ActionSession || got[0].Event != proto.ActionEventStarted ||
		got[0].Who == nil || got[0].Who.PID != h.owner.Process.Pid || got[0].Who.Name != "sleep" || got[0].Detail != "1600x900 on :42" {
		t.Fatalf("first entries %+v", got)
	}

	// An agent entry: the session sets who sent it, numbers it and caps
	// its texts.
	zero := 0
	start := time.Now().Add(-time.Second).Round(0)
	e := proto.Action{Time: start, DurationMS: 12, Source: proto.ActionAgent, Command: "click", Args: []string{"640", "400"}, Exit: &zero,
		Seq: 99, Detail: "ignored", PID: 7, Who: &proto.ActionWho{PID: 1, Name: "forged"}}
	if err := h.call(proto.Request{Op: proto.OpAction, Action: &e}, nil); err != nil {
		t.Fatal(err)
	}
	long := proto.Action{Source: proto.ActionAgent, Command: "type", Args: []string{strings.Repeat("a", 5000)}, Error: strings.Repeat("e", 300)}
	if err := h.call(proto.Request{Op: proto.OpAction, Action: &long}, nil); err != nil {
		t.Fatal(err)
	}
	got = h.actions(proto.Request{After: 1})
	if len(got) != 2 {
		t.Fatalf("entries %+v", got)
	}
	a := got[0]
	if a.Seq != 2 || a.Command != "click" || !a.Time.Equal(start) || a.Detail != "" || a.PID != 0 || a.Who == nil || a.Who.PID <= 1 || a.Who.Name == "forged" || a.Who.Name == "" {
		t.Errorf("agent entry %+v who %+v", a, a.Who)
	}
	if b := got[1]; len(b.Args[0]) != proto.MaxActionArgBytes+len(proto.TruncatedMark) || len([]rune(b.Error)) != proto.MaxActionText || b.Time.IsZero() {
		t.Errorf("caps: %d %d", len(b.Args[0]), len(b.Error))
	}

	// Refused: anything but an agent entry with a command.
	for _, bad := range []proto.Action{
		{Source: proto.ActionPerson, Command: "click"},
		{Source: proto.ActionAgent},
		{Source: proto.ActionAgent, Command: "Click"},
		{Source: proto.ActionAgent, Command: "click", Event: "desktop"},
	} {
		var re *proto.RemoteError
		if err := h.call(proto.Request{Op: proto.OpAction, Action: &bad}, nil); !errors.As(err, &re) || re.Code != proto.CodeBadRequest {
			t.Errorf("%+v: %v", bad, err)
		}
	}

	// A person's span of input: one entry once human_idle has passed.
	t0 := time.Now()
	h.reg.opts.OnInput(t0)
	h.reg.opts.OnInput(t0.Add(200 * time.Millisecond))
	eventually(t, "the span entry", func() bool { return len(h.actions(proto.Request{After: 3})) == 1 })
	p := h.actions(proto.Request{After: 3})[0]
	if p.Source != proto.ActionPerson || p.Event != proto.ActionEventDesktop || !p.Time.Equal(t0) || p.DurationMS != 200 {
		t.Errorf("span %+v", p)
	}
	// Input after a pause closes the span before at once.
	t1 := time.Now()
	h.reg.opts.OnInput(t1)
	h.reg.opts.OnInput(t1.Add(time.Second))
	got = h.actions(proto.Request{After: 4})
	if len(got) != 1 || !got[0].Time.Equal(t1) || got[0].DurationMS != 0 {
		t.Errorf("span after a pause %+v", got)
	}

	// A detached program exiting, and one killed by a signal.
	var rr proto.RunReply
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "exit 3"}, Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, &rr); err != nil {
		t.Fatal(err)
	}
	var rr2 proto.RunReply
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "kill -TERM $$"}, Cwd: "/", Env: []string{"PATH=/usr/bin:/bin"}}, &rr2); err != nil {
		t.Fatal(err)
	}
	exited := func() []proto.Action {
		var out []proto.Action
		for _, a := range h.actions(proto.Request{}) {
			if a.Event == proto.ActionEventExited {
				out = append(out, a)
			}
		}
		return out
	}
	eventually(t, "two exit entries", func() bool { return len(exited()) == 2 })
	for _, x := range exited() {
		switch x.PID {
		case rr.PID:
			if x.Exit == nil || *x.Exit != 3 || x.Signal != "" || len(x.Args) != 3 || x.Args[2] != "exit 3" {
				t.Errorf("exit entry %+v", x)
			}
		case rr2.PID:
			if x.Exit != nil || x.Signal != "SIGTERM" {
				t.Errorf("signal entry %+v", x)
			}
		default:
			t.Errorf("entry for pid %d", x.PID)
		}
	}

	// Stop: an open span, then the stopping entry with the reason.
	h.reg.opts.OnInput(time.Now())
	if err := h.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if c := h.wait(); c != 0 {
		t.Fatalf("exit %d", c)
	}
	file := readActionLog(t, h.p.ActionLog(h.name))
	n := len(file)
	if n < 9 || file[n-2].Source != proto.ActionPerson || file[n-1].Event != proto.ActionEventStopping || !strings.HasPrefix(file[n-1].Detail, "agent-display stop from pid ") {
		t.Errorf("end of actions.log: %+v", file[max(0, n-3):])
	}
	for i, a := range file {
		if a.Seq != int64(i+1) {
			t.Errorf("line %d has seq %d", i, a.Seq)
		}
	}
	// The dashboard got every entry, in order.
	sent := h.reg.sentActions()
	if len(sent) != n {
		t.Errorf("sent %d entries, wrote %d", len(sent), n)
	}
	for i := range sent {
		if sent[i].Seq != int64(i+1) {
			t.Errorf("sent entry %d has seq %d", i, sent[i].Seq)
		}
	}
}

func TestActionLogRemovedWithLogs(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	if _, err := os.Stat(h.p.ActionLog(h.name)); err != nil {
		t.Fatal(err)
	}
	if err := h.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	h.wait()
	if _, err := os.Stat(filepath.Dir(h.p.ActionLog(h.name))); !os.IsNotExist(err) {
		t.Errorf("log directory left: %v", err)
	}
}

// actionServer is a server with only what addAction needs, writing
// actions.log under a temporary directory.
func actionServer(t *testing.T) (*server, string) {
	t.Helper()
	s := newServer(Options{Paths: testPaths(t)})
	s.name = "demo"
	if err := os.MkdirAll(s.o.Paths.SessionLogDir("demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.openActionLog()
	t.Cleanup(s.closeActionLog)
	return s, s.o.Paths.ActionLog("demo")
}

func TestActionLogRotationAndRing(t *testing.T) {
	s, path := actionServer(t)
	arg := strings.Repeat("x", proto.MaxActionArgBytes)
	total := MaxLogBytes/proto.MaxActionArgBytes + 100
	for range total {
		s.addAction(proto.Action{Source: proto.ActionAgent, Command: "type", Args: []string{arg}})
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() > MaxLogBytes {
		t.Errorf("actions.log %v %v", fi, err)
	}
	if fi1, err := os.Stat(path + ".1"); err != nil || fi1.Size() > MaxLogBytes || fi1.Size() < MaxLogBytes/2 {
		t.Errorf("actions.log.1 %v %v", fi1, err)
	}
	file := readActionLog(t, path)
	if file[len(file)-1].Seq != int64(total) {
		t.Errorf("last seq %d", file[len(file)-1].Seq)
	}
	r, _ := s.actionsOp(proto.Request{})
	got := r.(proto.ActionsReply).Actions
	if len(got) != proto.MaxActions || got[0].Seq != int64(total-proto.MaxActions+1) || got[len(got)-1].Seq != int64(total) {
		t.Errorf("ring: %d entries, %d..%d", len(got), got[0].Seq, got[len(got)-1].Seq)
	}
	r, _ = s.actionsOp(proto.Request{Limit: 3, After: int64(total - 5)})
	if got := r.(proto.ActionsReply).Actions; len(got) != 3 || got[0].Seq != int64(total-2) {
		t.Errorf("limit 3: %+v", got)
	}
	r, _ = s.actionsOp(proto.Request{After: int64(total)})
	if got := r.(proto.ActionsReply).Actions; got == nil || len(got) != 0 {
		t.Errorf("nothing new: %+v", got)
	}
}

func TestActionsReplyBudget(t *testing.T) {
	s, _ := actionServer(t)
	// Control characters grow sixfold as JSON.
	arg := strings.Repeat("\x01", proto.MaxActionArgBytes)
	for range proto.MaxActions {
		s.addAction(proto.Action{Source: proto.ActionAgent, Command: "type", Args: []string{arg}})
	}
	r, _ := s.actionsOp(proto.Request{})
	got := r.(proto.ActionsReply).Actions
	b, _ := json.Marshal(r)
	if len(got) == 0 || len(got) == proto.MaxActions || len(b) > proto.MaxActionsReplyBytes+1024 || got[len(got)-1].Seq != proto.MaxActions {
		t.Errorf("%d entries, %d bytes", len(got), len(b))
	}
}

func TestActionLogAfterEnd(t *testing.T) {
	s, path := actionServer(t)
	s.addAction(proto.Action{Source: proto.ActionSession, Event: proto.ActionEventStopping})
	// Once the session has ended, nothing recreates the log directory.
	s.logsEnded.Store(true)
	os.RemoveAll(filepath.Dir(path))
	s.addAction(proto.Action{Source: proto.ActionSession, Event: proto.ActionEventExited})
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Errorf("log directory came back: %v", err)
	}
	s.self = proto.Identity{PID: 4321, Start: 99}
	r, _ := s.actionsOp(proto.Request{})
	if len(r.(proto.ActionsReply).Actions) != 2 {
		t.Error("entries after the end are still kept in memory")
	}
	// The reply names the session process, for actions --follow.
	if id := r.(proto.ActionsReply).Session; id == nil || *id != s.self {
		t.Errorf("reply session %v, want %v", id, s.self)
	}
}

func TestLogAsk(t *testing.T) {
	s, path := actionServer(t)
	since := time.Now().Add(-2 * time.Second).UTC()
	a := proto.Ask{ID: "0123456789abcdef", Message: "Log in", Choices: []string{"Done"}, Since: since, Asker: proto.Asker{PID: 4242, Name: "claude"}}
	by := &proto.ActionWho{PID: 777, Name: "ssh-script"}
	s.askEnded(a, askAnswered, &proto.AskResult{Choice: "Done", Text: "hunter2"}, nil)
	s.askEnded(a, askDeclined, &proto.AskResult{Declined: true, Text: "hunter2"}, nil)
	s.askEnded(a, askAnswered, &proto.AskResult{Choice: "Done", Text: "hunter2"}, by)
	s.askEnded(a, askDeclined, &proto.AskResult{Declined: true}, &proto.ActionWho{})
	s.askEnded(a, askWithdrawn, nil, nil)
	s.askEnded(a, askStopped, nil, nil)
	s.askEnded(proto.Ask{Since: since}, askWithdrawn, nil, nil)
	file := readActionLog(t, path)
	want := []proto.Action{
		{Source: proto.ActionPerson, Event: proto.ActionEventAnswered, Detail: "Done"},
		{Source: proto.ActionPerson, Event: proto.ActionEventDeclined},
		{Source: proto.ActionAgent, Event: proto.ActionEventAnswered, Detail: "Done", Who: by},
		{Source: proto.ActionAgent, Event: proto.ActionEventDeclined},
		{Source: proto.ActionSession, Event: proto.ActionEventWithdrawn, Detail: proto.ActionWithdrawnAsker, Who: &proto.ActionWho{PID: 4242, Name: "claude"}},
		{Source: proto.ActionSession, Event: proto.ActionEventWithdrawn, Detail: proto.ActionWithdrawnStopped, Who: &proto.ActionWho{PID: 4242, Name: "claude"}},
		{Source: proto.ActionSession, Event: proto.ActionEventWithdrawn, Detail: proto.ActionWithdrawnAsker},
	}
	if len(file) != len(want) {
		t.Fatalf("%d entries: %+v", len(file), file)
	}
	for i, w := range want {
		g := file[i]
		if g.Source != w.Source || g.Event != w.Event || g.Detail != w.Detail || !reflect.DeepEqual(g.Who, w.Who) ||
			!g.Time.Equal(since) || g.DurationMS < 2000 || g.DurationMS > 60000 || g.Command != "" || len(g.Args) != 0 {
			t.Errorf("entry %d: %+v, want %+v", i, g, w)
		}
	}
	// The reply text never reaches the log.
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "hunter2") {
		t.Errorf("reply text logged:\n%s", b)
	}
}
