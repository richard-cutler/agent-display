package dashboard

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestActionsRoute(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	zero := 0
	for i := 1; i <= 3; i++ {
		fs.actions = append(fs.actions, proto.Action{Seq: int64(i), Time: time.Now(), Source: proto.ActionAgent, Command: "click", Args: []string{strconv.Itoa(i), "<b>x</b>"}, Exit: &zero})
	}
	d := e.start()
	fs.register()

	var got proto.APIActions
	getJSON(t, d.url(proto.PathSessions+"/demo/actions"), &got)
	if len(got.Actions) != 3 || got.Actions[2].Seq != 3 || got.Actions[0].Args[1] != "<b>x</b>" {
		t.Errorf("actions %+v", got)
	}
	getJSON(t, d.url(proto.PathSessions+"/demo/actions?limit=2"), &got)
	if len(got.Actions) != 2 || got.Actions[0].Seq != 2 {
		t.Errorf("limit 2: %+v", got)
	}
	fs.mu.Lock()
	var limits []int
	for _, c := range fs.calls {
		if c.Op == proto.OpActions {
			limits = append(limits, c.Limit)
		}
	}
	fs.mu.Unlock()
	if len(limits) != 2 || limits[0] != proto.MaxActions || limits[1] != 2 {
		t.Errorf("limits asked %v", limits)
	}
	for _, q := range []string{"0", "501", "x", "-1"} {
		res, b := do(t, "GET", d.url(proto.PathSessions+"/demo/actions?limit="+q), "")
		wantError(t, res, b, 400)
	}
	res, b := do(t, "POST", d.url(proto.PathSessions+"/demo/actions"), "{}", withOrigin(d.origin()), withJSON())
	wantError(t, res, b, 405)
	res, b = do(t, "GET", d.url(proto.PathSessions+"/nope/actions"), "")
	wantError(t, res, b, 404)

	// A session that doesn't answer is 502.
	fs.cancel()
	eventually(t, 5*time.Second, "502 once the control socket is gone", func() bool {
		res, _ := do(t, "GET", d.url(proto.PathSessions+"/demo/actions"), "")
		return res.StatusCode == 502
	})
}

func TestActionsRouteStarting(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.info.State = proto.StateStarting
	fs.writeInfo()
	d := e.start()
	var got proto.APIActions
	getJSON(t, d.url(proto.PathSessions+"/demo/actions"), &got)
	if got.Actions == nil || len(got.Actions) != 0 {
		t.Errorf("starting session: %+v", got)
	}
	for _, c := range fs.callOps() {
		if c == proto.OpActions {
			t.Error("asked a starting session")
		}
	}
}

func TestActionEvent(t *testing.T) {
	e := newEnv(t)
	d := e.start()
	sse := openSSE(t, d)
	sse.next(t)
	fs := e.newSession("demo")
	fs.register()
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.Registered })

	zero := 0
	fs.reg.Action(proto.Action{Seq: 7, Source: proto.ActionAgent, Command: "type", Args: []string{"hi\n</script>"}, Exit: &zero})
	m := sse.next(t)
	var ev proto.APIActionEvent
	if m.name != proto.EventAction || json.Unmarshal([]byte(m.data), &ev) != nil || ev.Name != "demo" || ev.Action.Seq != 7 || ev.Action.Args[0] != "hi\n</script>" {
		t.Fatalf("action event %+v", m)
	}

	// The event WebSocket carries it too.
	ec := dialEvents(t, d, nil)
	if m := <-ec.ch; m.Event != proto.EventSnapshot {
		t.Fatalf("first message %+v", m)
	}
	fs.reg.Action(proto.Action{Seq: 8, Source: proto.ActionPerson, Event: proto.ActionEventDesktop})
	select {
	case m := <-ec.ch:
		if m.Event != proto.EventAction {
			t.Errorf("ws message %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no action event on the WebSocket")
	}
}
