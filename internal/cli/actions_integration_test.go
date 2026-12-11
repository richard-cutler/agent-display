//go:build integration

package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// TestActionLogRealSession drives a real session with commands that
// succeed, fail, hide their text and replace themselves, then reads the
// log back with `actions`, from actions.log and from the dashboard.
func TestActionLogRealSession(t *testing.T) {
	bin, env := realSessionWith(t, "acts", func(root string) []string {
		dir := filepath.Join(root, "cfg", "agent-display")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[session]\nhuman_idle = \"1s\"\nkeep_logs = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	run := func(args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"-s", "acts"}, args...)...)
		cmd.Env = env
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, out.String(), errb.String()
	}
	mustRun := func(args ...string) string {
		t.Helper()
		code, out, errOut := run(args...)
		if code != 0 {
			t.Fatalf("%q: exit %d\n%s", args, code, errOut)
		}
		if strings.Contains(errOut, "action log") {
			t.Errorf("%q warned: %s", args, errOut)
		}
		return out
	}
	mustRun("move", "--force", "5", "5")
	mustRun("type", "--force", "--secret", "hunter2")
	if code, _, _ := run("click", "99999", "1"); code != proto.ExitUsage {
		t.Errorf("off-desktop click: exit %d", code)
	}
	mustRun("run", "--detach", "-e", "TOKEN=abc123", "--", "sh", "-c", "exit 4")
	mustRun("exec", "--", "true")
	mustRun("env")
	mustRun("run", "--detach", "--", "xterm", "-T", "acts-term")

	entries := func() []proto.Action {
		t.Helper()
		out := mustRun("actions", "--json", "-n", "500")
		var list []proto.Action
		for l := range strings.Lines(out) {
			var a proto.Action
			if err := json.Unmarshal([]byte(l), &a); err != nil {
				t.Fatalf("line %q: %v", l, err)
			}
			list = append(list, a)
		}
		return list
	}
	waitFor := func(what string, f func(proto.Action) bool) proto.Action {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; {
			for _, a := range entries() {
				if f(a) {
					return a
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("no %s in %+v", what, entries())
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	exited := waitFor("exit entry", func(a proto.Action) bool { return a.Event == proto.ActionEventExited })
	if exited.Exit == nil || *exited.Exit != 4 || !slices.Contains(exited.Args, "exit 4") {
		t.Errorf("exit entry %+v", exited)
	}

	var agent []proto.Action
	for _, a := range entries() {
		if a.Source == proto.ActionAgent {
			agent = append(agent, a)
		}
	}
	cmds := make([]string, len(agent))
	for i, a := range agent {
		cmds[i] = a.Command
		if a.Who == nil || a.Who.PID != os.Getpid() {
			t.Errorf("%s: who %+v, want this test (pid %d)", a.Command, a.Who, os.Getpid())
		}
	}
	if want := []string{"move", "type", "click", "run", "exec", "run"}; !slices.Equal(cmds, want) {
		t.Fatalf("agent entries %q, want %q", cmds, want)
	}
	if a := agent[1]; !slices.Contains(a.Args, "(7 characters, hidden)") || slices.Contains(a.Args, "hunter2") {
		t.Errorf("type --secret logged %q", a.Args)
	}
	if a := agent[2]; *a.Exit != proto.ExitUsage || !strings.Contains(a.Error, "off the") {
		t.Errorf("failed click %+v", a)
	}
	if a := agent[3]; !slices.Contains(a.Args, "TOKEN") || strings.Contains(strings.Join(a.Args, " "), "abc123") {
		t.Errorf("run -e logged %q", a.Args)
	}
	if a := agent[4]; !a.Exec || a.Exit != nil {
		t.Errorf("exec %+v", a)
	}

	// The text format.
	text := mustRun("actions", "-n", "500")
	for _, want := range []string{"session  started, ", "agent    move -s acts --force 5 5", `"(7 characters, hidden)"`, "exit 2: click: 99999,1 is off", "session  pid "} {
		if !strings.Contains(text, want) {
			t.Errorf("actions output lacks %q:\n%s", want, text)
		}
	}

	// A person's focus from the dashboard's windows list is input: one
	// span entry once human_idle has passed, and the dashboard serves
	// the log too.
	base := "http://" + envGet(env, "AGENT_DISPLAY_LISTEN")
	var id string
	for deadline := time.Now().Add(20 * time.Second); id == ""; {
		var ws proto.WindowsReply
		if json.Unmarshal([]byte(mustRun("windows", "--json", "--raw")), &ws) == nil {
			for _, w := range ws.Windows {
				if w.Title == "acts-term" {
					id = w.ID
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("xterm never appeared")
		}
		time.Sleep(200 * time.Millisecond)
	}
	req, _ := http.NewRequest("POST", base+proto.PathSessions+"/acts/focus", strings.NewReader(`{"id":"`+id+`"}`))
	req.Header.Set("Origin", base)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("focus from the dashboard: %v %v", res, err)
	}
	res.Body.Close()
	waitFor("person entry", func(a proto.Action) bool {
		return a.Source == proto.ActionPerson && a.Event == proto.ActionEventDesktop
	})
	res, err = http.Get(base + proto.PathSessions + "/acts/actions?limit=3")
	if err != nil {
		t.Fatal(err)
	}
	var api proto.APIActions
	if err := json.NewDecoder(res.Body).Decode(&api); err != nil || len(api.Actions) != 3 {
		t.Errorf("dashboard actions: %v %+v", err, api)
	}
	res.Body.Close()

	// Stop: its entry, if the session still takes it, comes after the
	// stopping entry, and stop prints no warning.
	if _, _, errOut := run("stop"); errOut != "" {
		t.Errorf("stop stderr %q", errOut)
	}
	f, err := os.Open(filepath.Join(envGet(env, "XDG_STATE_HOME"), "agent-display", "acts", "actions.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var file []proto.Action
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var a proto.Action
		if err := json.Unmarshal(sc.Bytes(), &a); err != nil {
			t.Fatalf("actions.log line %q: %v", sc.Text(), err)
		}
		if strings.Contains(sc.Text(), "hunter2") || strings.Contains(sc.Text(), "abc123") {
			t.Errorf("secret in actions.log: %s", sc.Text())
		}
		file = append(file, a)
	}
	stopping := slices.IndexFunc(file, func(a proto.Action) bool { return a.Event == proto.ActionEventStopping })
	if stopping < 0 || !strings.HasPrefix(file[stopping].Detail, "agent-display stop from pid ") {
		t.Fatalf("no stopping entry in actions.log: %+v", file)
	}
}
