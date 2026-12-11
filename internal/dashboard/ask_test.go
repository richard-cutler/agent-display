package dashboard

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// An open ask reaches the page in the session list and as a session
// event, and an answer goes to the session's answer op.
func TestAnswerEndpoint(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	// The session is another process, so this test's requests come from
	// outside it, as a person's browser does.
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Process.Kill(); other.Wait() })
	fs.info.PID = other.Process.Pid
	fs.writeInfo()
	d := e.start()
	fs.register()
	sse := openSSE(t, d)
	sse.next(t) // snapshot

	if s := sessionsOf(t, d)["demo"]; s.Ask != nil {
		t.Fatalf("ask before asking: %+v", s.Ask)
	}
	info := fs.info
	info.Ask = &proto.Ask{ID: "q1", Message: "Log in,\nthen press Done", Choices: []string{"Done", "Can't"}, Input: true,
		Since: time.Now().UTC(), Asker: proto.Asker{PID: 4242, Name: "claude"}}
	fs.reg.Update(info)
	got := sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Ask != nil })
	if got.Ask.ID != "q1" || got.Ask.Message != info.Ask.Message || len(got.Ask.Choices) != 2 || !got.Ask.Input || got.Ask.Asker.Name != "claude" {
		t.Errorf("event ask %+v", got.Ask)
	}
	if s := sessionsOf(t, d)["demo"]; s.Ask == nil || s.Ask.ID != "q1" {
		t.Errorf("list ask %+v", s.Ask)
	}

	post := func(name, body string, opts ...reqOpt) (int, string) {
		res, b := do(t, "POST", d.url(proto.PathSessions+"/"+name+"/answer"), body, append([]reqOpt{withOrigin(d.origin()), withJSON()}, opts...)...)
		return res.StatusCode, string(b)
	}
	for _, c := range []struct {
		name, body string
		opts       []reqOpt
		status     int
		want       string
	}{
		{"demo", `{"id":"q1","choice":"Can't","text":"expired"}`, nil, 200, "{}"},
		{"demo", `{"id":"q1","decline":true}`, nil, 200, "{}"},
		{"demo", `{"id":"old","choice":"Done"}`, nil, 409, "no longer open"},
		{"demo", `{"id":"q1","choice":"Maybe"}`, nil, 400, "not one of the ask's choices"},
		{"demo", `{"id":"q1"}`, nil, 400, "choice or decline"},
		{"demo", `{"id":"q1","choice":"Done","decline":true}`, nil, 400, "either"},
		{"demo", `{"id":"q1","choice":"Done","text":"` + strings.Repeat("x", proto.MaxAskReply+1) + `"}`, nil, 400, "4097 bytes"},
		{"demo", `{"id":"q1","choice":"Done","extra":1}`, nil, 400, "bad request body"},
		{"nope", `{"id":"q1","choice":"Done"}`, nil, 404, "no such session"},
		{"demo", `{"id":"q1","choice":"Done"}`, []reqOpt{withOrigin("http://evil.example")}, 403, ""},
	} {
		status, b := post(c.name, c.body, c.opts...)
		if status != c.status || !strings.Contains(b, c.want) {
			t.Errorf("%s %s: %d %s, want %d %q", c.name, c.body, status, b, c.status, c.want)
		}
	}
	res, _ := do(t, "GET", d.url(proto.PathSessions+"/demo/answer"), "")
	if res.StatusCode != 405 {
		t.Errorf("GET answer: %d", res.StatusCode)
	}

	var answers []proto.Request
	fs.mu.Lock()
	for _, c := range fs.calls {
		if c.Op == proto.OpAnswer {
			answers = append(answers, c)
		}
	}
	fs.mu.Unlock()
	if len(answers) < 2 || answers[0].ID != "q1" || answers[0].Choice != "Can't" || answers[0].Text != "expired" || !answers[1].Decline {
		t.Errorf("answers %+v", answers)
	}
	// Answering is not human input: the agent goes on at once.
	select {
	case in := <-fs.inputs:
		t.Errorf("an answer counted as input at %v", in[0])
	case <-time.After(200 * time.Millisecond):
	}

	fs.reg.Update(fs.info)
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Ask == nil })
}

// A request from one of the session's own processes can't answer
// through the dashboard, which the session would log as a person: here
// the session's pid is this test process, which makes the request.
func TestAnswerRefusedFromInsideSession(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("insideSession reads /proc")
	}
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	res, b := do(t, "POST", d.url(proto.PathSessions+"/demo/answer"), `{"id":"q1","choice":"Done"}`, withOrigin(d.origin()), withJSON())
	if res.StatusCode != 403 || !strings.Contains(string(b), "agent-display answer") {
		t.Errorf("answer from inside the session: %d %s", res.StatusCode, b)
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	for _, c := range fs.calls {
		if c.Op == proto.OpAnswer {
			t.Errorf("the answer reached the session: %+v", c)
		}
	}
}
