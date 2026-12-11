package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestList(t *testing.T) {
	e := newTestEnv(t)
	a1, b2 := e.session("alpha"), e.session("beta")
	b2.Owner = proto.Owner{PID: 5000, Exe: "/usr/bin/zsh"}
	b2.Display = ":102"
	swap(t, &liveSessions, func(paths.Paths) ([]proto.SessionInfo, error) { return []proto.SessionInfo{a1, b2}, nil })
	e.serve(t, "alpha", func(_ context.Context, req proto.Request) (any, error) {
		if req.Op != proto.OpInfo {
			return nil, errors.New("unexpected op")
		}
		r := proto.InfoReply{SessionInfo: a1, Viewers: 2, HumanActive: true}
		r.Width, r.Height = 1280, 720
		r.Ask = &proto.Ask{ID: "q1", Message: "Log in", Choices: []string{"Done"}, Asker: proto.Asker{PID: 4000, Name: "claude"}}
		return r, nil
	})
	// beta has no control socket: viewers unknown.

	a, out, errb := e.app()
	if code := a.main([]string{"list"}); code != 0 {
		t.Fatalf("exit %d (%s)", code, errb)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "NAME") {
		t.Fatalf("table:\n%s", out)
	}
	f1, f2 := strings.Fields(lines[1]), strings.Fields(lines[2])
	if strings.Join(f1, " ") != "alpha :101 1280x720 ready, asking claude 4000 3m 2 /home/u/proj" {
		t.Errorf("alpha row %q", lines[1])
	}
	if f2[0] != "beta" || f2[4] != "zsh" || f2[5] != "5000" || f2[7] != "-" {
		t.Errorf("beta row %q", lines[2])
	}

	a, out, _ = e.app()
	if code := a.main([]string{"list", "--json"}); code != 0 {
		t.Fatalf("json exit %d", code)
	}
	var got []map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got) != 2 {
		t.Fatalf("%v %s", err, out)
	}
	if got[0]["name"] != "alpha" || got[0]["viewers"] != 2.0 || got[0]["human_active"] != true || got[0]["width"] != 1280.0 {
		t.Errorf("alpha %v", got[0])
	}
	if ask, ok := got[0]["ask"].(map[string]any); !ok || ask["id"] != "q1" || ask["message"] != "Log in" {
		t.Errorf("alpha ask %v", got[0]["ask"])
	}
	if _, ok := got[1]["ask"]; ok {
		t.Errorf("beta has an ask: %v", got[1])
	}
	if got[1]["viewers"] != nil || got[1]["uptime_seconds"].(float64) < 170 {
		t.Errorf("beta %v", got[1])
	}
}

func TestListEmpty(t *testing.T) {
	e := newTestEnv(t)
	swap(t, &liveSessions, func(paths.Paths) ([]proto.SessionInfo, error) { return nil, nil })
	a, out, _ := e.app()
	if code := a.main([]string{"list"}); code != 0 || out.String() != "no sessions are running\n" {
		t.Errorf("%d %q", code, out)
	}
	a, out, _ = e.app()
	if code := a.main([]string{"list", "--json"}); code != 0 || out.String() != "[]\n" {
		t.Errorf("%d %q", code, out)
	}
	a, _, _ = e.app()
	if code := a.main([]string{"list", "x"}); code != proto.ExitUsage {
		t.Errorf("extra arg: %d", code)
	}
}

func TestOwnerLabel(t *testing.T) {
	for o, want := range map[*proto.Owner]string{
		{PID: 1, Exe: "/home/u/.local/share/tool/versions/2.1.0", Cmdline: []string{"tool", "--x"}}: "tool 1",
		{PID: 2, Exe: "/usr/bin/zsh"}: "zsh 2",
		{PID: 3}:                      "? 3",
	} {
		if got := ownerLabel(*o); got != want {
			t.Errorf("%+v: %q, want %q", *o, got, want)
		}
	}
}

func TestUptime(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "0s", 45 * time.Second: "45s", 12 * time.Minute: "12m",
		3*time.Hour + 5*time.Minute: "3h05m", 52 * time.Hour: "2d04h",
	} {
		if got := uptime(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// TestListStripsBidi: list's table drops bidi controls and control
// characters from the cwd and owner.
func TestListStripsBidi(t *testing.T) {
	var b strings.Builder
	e := listEntry{SessionInfo: proto.SessionInfo{Name: "demo", Cwd: "/home/u/‮gnp.exe⁦x\tz", Owner: proto.Owner{PID: 1, Cmdline: []string{"/bin/cl‏aude"}}}}
	if err := writeList(&b, []listEntry{e}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if strings.ContainsAny(out, "‮⁦‏\t") || !strings.Contains(out, "/home/u/gnp.exex z") || !strings.Contains(out, "claude 1") {
		t.Errorf("list %q", out)
	}
}
