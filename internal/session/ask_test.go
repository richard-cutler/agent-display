package session

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/resolve"
)

func (h *harness) openAsk(req proto.Request) (*proto.AskConn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return proto.OpenAsk(ctx, h.p.ControlSock(h.name), req)
}

// stop stops the session and waits for Run to return, so its teardown
// can't reach the next test's processes.
func (h *harness) stop() {
	h.t.Helper()
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

func (h *harness) info() proto.InfoReply {
	h.t.Helper()
	var ir proto.InfoReply
	if err := h.call(proto.Request{Op: proto.OpInfo}, &ir); err != nil {
		h.t.Fatal(err)
	}
	return ir
}

// result waits for the ask's result, at most 10 seconds.
func result(t *testing.T, ac *proto.AskConn) (proto.AskResult, error) {
	t.Helper()
	type res struct {
		r   proto.AskResult
		err error
	}
	ch := make(chan res, 1)
	go func() {
		r, err := ac.Result()
		ch <- res{r, err}
	}()
	select {
	case r := <-ch:
		return r.r, r.err
	case <-time.After(10 * time.Second):
		t.Fatal("no ask result")
		return proto.AskResult{}, nil
	}
}

func remoteCode(err error) string {
	if re, ok := errors.AsType[*proto.RemoteError](err); ok {
		return re.Code
	}
	return ""
}

func TestAskAnswer(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	defer h.stop()
	ac, err := h.openAsk(proto.Request{Message: "Log in to the test account,\nthen press Done", Choices: []string{"Done", "Can't"}, Input: true})
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	a := ac.Ask
	if len(a.ID) != 16 || !slices.Equal(a.Choices, []string{"Done", "Can't"}) || !a.Input || a.Since.IsZero() || a.Asker.PID <= 1 || a.Asker.Name == "" {
		t.Errorf("ask %+v", a)
	}
	// The asker is the test's computed owner, the process above it.
	if o, err := resolve.Owner(proc.Host, os.Getpid(), resolve.RulesFrom(config.Defaults().Owner)); err == nil && o.PID != a.Asker.PID {
		t.Errorf("asker pid %d, owner %d", a.Asker.PID, o.PID)
	}
	if ir := h.info(); ir.Ask == nil || ir.Ask.ID != a.ID || ir.Ask.Message != a.Message {
		t.Errorf("info ask %+v", ir.Ask)
	}
	if sj := h.sessionJSON(); sj.Ask == nil || sj.Ask.ID != a.ID {
		t.Errorf("session.json ask %+v", sj.Ask)
	}
	if _, infos, _ := h.reg.snapshot(); len(infos) == 0 || infos[len(infos)-1].Ask == nil {
		t.Error("the dashboard got no update with the ask")
	}

	// A second ask is refused, naming the open one.
	_, err = h.openAsk(proto.Request{Message: "another"})
	if remoteCode(err) != proto.CodeAskOpen || !strings.Contains(err.Error(), `"Log in to the test account, then press Done"`) ||
		!strings.Contains(err.Error(), "pid ") {
		t.Errorf("second ask: %v", err)
	}

	// Answers the session refuses.
	for _, c := range []struct {
		req  proto.Request
		code string
	}{
		{proto.Request{Op: proto.OpAnswer, ID: "0123456789abcdef", Choice: "Done"}, proto.CodeNoAsk},
		{proto.Request{Op: proto.OpAnswer, ID: a.ID, Choice: "Maybe"}, proto.CodeBadRequest},
		{proto.Request{Op: proto.OpAnswer, ID: a.ID}, proto.CodeBadRequest},
		{proto.Request{Op: proto.OpAnswer, ID: a.ID, Choice: "Done", Decline: true}, proto.CodeBadRequest},
		{proto.Request{Op: proto.OpAnswer, ID: a.ID, Choice: "Done", Text: strings.Repeat("x", proto.MaxAskReply+1)}, proto.CodeBadRequest},
	} {
		if err := h.call(c.req, nil); remoteCode(err) != c.code {
			t.Errorf("%+v: %v, want %s", c.req, err, c.code)
		}
	}

	if err := h.call(proto.Request{Op: proto.OpAnswer, ID: a.ID, Choice: "Can't", Text: "the password\nis expired"}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := result(t, ac)
	if err != nil || r != (proto.AskResult{Choice: "Can't", Text: "the password\nis expired"}) {
		t.Errorf("result %+v %v", r, err)
	}
	if ir := h.info(); ir.Ask != nil {
		t.Errorf("ask still open after the answer: %+v", ir.Ask)
	}
	if sj := h.sessionJSON(); sj.Ask != nil {
		t.Errorf("session.json still has the ask")
	}
	if _, infos, _ := h.reg.snapshot(); infos[len(infos)-1].Ask != nil {
		t.Error("the dashboard still has the ask")
	}
	// Answering twice: the ask is gone.
	if err := h.call(proto.Request{Op: proto.OpAnswer, ID: a.ID, Choice: "Done"}, nil); remoteCode(err) != proto.CodeNoAsk {
		t.Errorf("second answer: %v", err)
	}
	// One entry, in the log and to the dashboard, without the reply text.
	// This test process isn't the dashboard, so it answered as an agent,
	// named like the asker.
	if e := h.reg.askEntries(); len(e) != 1 || e[0].Source != proto.ActionAgent || e[0].Event != proto.ActionEventAnswered ||
		e[0].Detail != "Can't" || !e[0].Time.Equal(a.Since) || e[0].Who == nil || e[0].Who.PID != a.Asker.PID {
		t.Errorf("ask entries %+v", e)
	}
	for _, e := range h.actions(proto.Request{}) {
		if strings.Contains(e.Detail, "password") || slices.ContainsFunc(e.Args, func(s string) bool { return strings.Contains(s, "password") }) {
			t.Errorf("reply text in %+v", e)
		}
	}
}

func TestAskDeclineAndDefaultChoice(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	defer h.stop()
	// Answers from this test count as the dashboard's, a person's: the
	// test process is at the other end of the registration.
	self, err := procSys{}.Self()
	if err != nil {
		t.Fatal(err)
	}
	h.reg.setDashboard(self)
	ac, err := h.openAsk(proto.Request{Message: "Approve the payment"})
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	if !slices.Equal(ac.Ask.Choices, []string{proto.DefaultAskChoice}) || ac.Ask.Input {
		t.Errorf("ask %+v", ac.Ask)
	}
	// No text field: text only with a decline.
	if err := h.call(proto.Request{Op: proto.OpAnswer, ID: ac.Ask.ID, Choice: "Done", Text: "hi"}, nil); remoteCode(err) != proto.CodeBadRequest {
		t.Errorf("text without input: %v", err)
	}
	if err := h.call(proto.Request{Op: proto.OpAnswer, ID: ac.Ask.ID, Decline: true, Text: "not today"}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := result(t, ac)
	if err != nil || r != (proto.AskResult{Declined: true, Text: "not today"}) {
		t.Errorf("result %+v %v", r, err)
	}
	if e := h.reg.askEntries(); len(e) != 1 || e[0].Source != proto.ActionPerson || e[0].Event != proto.ActionEventDeclined || e[0].Detail != "" {
		t.Errorf("ask entries %+v", e)
	}
}

// A client that closes its connection withdraws the ask, and the next
// ask can open.
func TestAskWithdrawn(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	defer h.stop()
	ac, err := h.openAsk(proto.Request{Message: "first"})
	if err != nil {
		t.Fatal(err)
	}
	id := ac.Ask.ID
	ac.Close()
	eventually(t, "the ask withdrawn", func() bool {
		var ir proto.InfoReply
		return h.call(proto.Request{Op: proto.OpInfo}, &ir) == nil && ir.Ask == nil
	})
	if err := h.call(proto.Request{Op: proto.OpAnswer, ID: id, Choice: "Done"}, nil); remoteCode(err) != proto.CodeNoAsk {
		t.Errorf("answer after withdraw: %v", err)
	}
	ac2, err := h.openAsk(proto.Request{Message: "second"})
	if err != nil {
		t.Fatal(err)
	}
	defer ac2.Close()
	if ac2.Ask.ID == id {
		t.Error("the ask id was reused")
	}
	if !strings.Contains(h.stderr.String(), "how=withdrawn") {
		t.Errorf("log:\n%s", h.stderr.String())
	}
	if e := h.reg.askEntries(); len(e) != 1 || e[0].Source != proto.ActionSession || e[0].Event != proto.ActionEventWithdrawn ||
		e[0].Detail != proto.ActionWithdrawnAsker || e[0].Who == nil || e[0].Who.PID != ac.Ask.Asker.PID {
		t.Errorf("ask entries %+v", e)
	}
}

// A session that stops tells the asker, and session.json and the
// dashboard drop the ask with the stopping state.
func TestAskSessionStops(t *testing.T) {
	h := newHarness(t, nil)
	h.waitReady()
	ac, err := h.openAsk(proto.Request{Message: "Are you there?"})
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	if err := h.call(proto.Request{Op: proto.OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := result(t, ac); remoteCode(err) != proto.CodeStopping {
		t.Errorf("result after stop: %v", err)
	}
	if c := h.wait(); c != 0 {
		t.Errorf("exit %d", c)
	}
	_, infos, _ := h.reg.snapshot()
	for _, i := range infos {
		if i.State == proto.StateStopping && i.Ask != nil {
			t.Error("the stopping update still has the ask")
		}
	}
	// The ask's entry follows the stopping entry.
	all := h.reg.sentActions()
	if e := h.reg.askEntries(); len(e) != 1 || e[0].Event != proto.ActionEventWithdrawn || e[0].Detail != proto.ActionWithdrawnStopped ||
		len(all) < 2 || all[len(all)-2].Event != proto.ActionEventStopping || all[len(all)-1].Seq != e[0].Seq {
		t.Errorf("ask entries %+v, all %+v", e, all)
	}
}

func TestAskRefusedWhileStopping(t *testing.T) {
	s := newServer(Options{})
	s.stopping = true
	if _, err := s.askOp(context.Background(), proto.Request{Op: proto.OpAsk, Message: "x"}); remoteCode(err) != proto.CodeStopping {
		t.Errorf("ask: %v", err)
	}
	if _, err := s.answerOp(context.Background(), proto.Request{Op: proto.OpAnswer, ID: "x", Choice: "Done"}); remoteCode(err) != proto.CodeStopping {
		t.Errorf("answer: %v", err)
	}
}

func TestAskOpenMessage(t *testing.T) {
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	a := proto.Ask{Message: "line one\nline\x1b two " + strings.Repeat("y", 100), Since: since, Asker: proto.Asker{PID: 4242, Name: "claude"}}
	got := askOpenMessage(a, since.Add(12*time.Second))
	want := `another ask is open on this session: "line one line two ` + strings.Repeat("y", 62) + `...", asked by claude (pid 4242) 12s ago; wait for it to close`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if got := quoteList([]string{"A", "B", "C"}); got != `"A", "B" or "C"` {
		t.Error(got)
	}
}

// mapSys is a process table of fixed processes; Owner finds none, so
// who names the peer itself.
type mapSys struct {
	sysOps
	procs map[int]proc.Process
}

func (m mapSys) Read(pid int) (proc.Process, error) {
	if p, ok := m.procs[pid]; ok {
		return p, nil
	}
	return proc.Process{}, proc.ErrGone
}

func (m mapSys) Owner(int, resolve.Rules) (proc.Process, error) {
	return proc.Process{}, errors.New("no owner")
}

// orderReg records, for each entry, whether the asker already had its
// answer when the entry was sent.
type orderReg struct {
	*fakeReg
	result    chan proto.AskResult
	delivered []bool
}

func (r *orderReg) Action(a proto.Action) {
	r.delivered = append(r.delivered, len(r.result) > 0)
	r.fakeReg.Action(a)
}

// The dashboard is the process at the other end of the registration
// connection, whatever binary it runs. An answer from it is a person's,
// one from any other process an agent's, and the entry is in before the
// asker gets the answer.
func TestAnswerFromRegisteredDashboard(t *testing.T) {
	const dash, other = 4100, 4200
	dashboardID := proc.Identity{PID: dash, Start: 77}
	procs := map[int]proc.Process{
		// Another install's binary, so sameExe would not hold.
		dash:  {Identity: dashboardID, Exe: "/opt/agent-display-new/agent-display", Argv: []string{"/opt/agent-display-new/agent-display", "dashboard"}},
		other: {Identity: proc.Identity{PID: other, Start: 88}, Exe: "/usr/bin/curl", Argv: []string{"curl"}},
	}
	for _, c := range []struct {
		name       string
		registered proc.Identity
		peer       int
		start      uint64 // the peer's start time now, when not 0
		person     bool
	}{
		{"registered dashboard", dashboardID, dash, 0, true},
		{"other process", dashboardID, other, 0, false},
		{"pid reused", dashboardID, dash, 78, false},
		{"unregistered", proc.Identity{}, dash, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(Options{Paths: testPaths(t)})
			ps := maps.Clone(procs)
			if c.start != 0 {
				p := ps[c.peer]
				p.Start = c.start
				ps[c.peer] = p
			}
			s.sys = mapSys{procs: ps}
			a := &openAsk{info: proto.Ask{ID: "0123456789abcdef", Choices: []string{"Done"}, Since: now().UTC()}, result: make(chan proto.AskResult, 1), end: make(chan struct{})}
			reg := &orderReg{fakeReg: &fakeReg{dashboard: c.registered}, result: a.result}
			s.reg = reg
			s.asks.ask = a
			ctx := context.WithValue(context.Background(), peerKey{}, c.peer)
			if _, err := s.answerOp(ctx, proto.Request{Op: proto.OpAnswer, ID: a.info.ID, Choice: "Done"}); err != nil {
				t.Fatal(err)
			}
			if r := <-a.result; r.Choice != "Done" {
				t.Errorf("result %+v", r)
			}
			e := reg.askEntries()
			if len(e) != 1 || len(reg.delivered) != 1 || reg.delivered[0] {
				t.Fatalf("entries %+v, answer delivered before the entry: %v", e, reg.delivered)
			}
			if c.person {
				if e[0].Source != proto.ActionPerson || e[0].Who != nil {
					t.Errorf("entry %+v, want a person's", e[0])
				}
				return
			}
			want := filepath.Base(ps[c.peer].Argv[0])
			if e[0].Source != proto.ActionAgent || e[0].Who == nil || e[0].Who.PID != c.peer || e[0].Who.Name != want {
				t.Errorf("entry %+v who %+v, want an agent's naming pid %d %s", e[0], e[0].Who, c.peer, want)
			}
		})
	}
}

// A process names itself through argv[0]. The name an entry or the ask
// carries is cut to proto.MaxProcessName bytes on a UTF-8 boundary.
func TestProcessNameCapped(t *testing.T) {
	long := strings.Repeat("a", proto.MaxProcessName-1) + "é" + strings.Repeat("b", 1000)
	s := newServer(Options{Paths: testPaths(t)})
	s.sys = mapSys{procs: map[int]proc.Process{4300: {Identity: proc.Identity{PID: 4300, Start: 1}, Argv: []string{"/tmp/" + long}}}}
	reg := &fakeReg{}
	s.reg = reg
	want := strings.Repeat("a", proto.MaxProcessName-1)
	if a := s.asker(4300); a.Name != want {
		t.Errorf("asker name %q (%d bytes)", a.Name, len(a.Name))
	}
	if w := s.who(4300); w == nil || w.Name != want {
		t.Errorf("who %+v", w)
	}
	// An entry given a long name directly is cut too.
	s.addAction(proto.Action{Source: proto.ActionSession, Event: proto.ActionEventStarted, Who: &proto.ActionWho{PID: 1, Name: long}})
	if e := reg.sentActions(); len(e) != 1 || e[0].Who == nil || e[0].Who.Name != want || !utf8.ValidString(e[0].Who.Name) {
		t.Errorf("entries %+v", e)
	}
}
