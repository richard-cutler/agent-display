//go:build integration

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// ask end to end on a real session: the ask shows in list and the
// dashboard's API, input commands are refused while it is open, a
// second ask is refused, and it closes by an answer from the dashboard,
// a decline from the answer command, a timeout, a signal and the
// session stopping. The action log records each ask's end and the ask,
// answer and wait commands, without the reply texts.
func TestAskEndToEnd(t *testing.T) {
	bin, env := realSessionWith(t, "asking", func(root string) []string {
		dir := filepath.Join(root, "cfg", "agent-display")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[session]\nkeep_logs = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return nil
	})
	cmd := func(args ...string) *exec.Cmd {
		c := exec.Command(bin, args...)
		c.Env = env
		return c
	}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		c := cmd(args...)
		var out, errb bytes.Buffer
		c.Stdout, c.Stderr = &out, &errb
		err := c.Run()
		code := 0
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return code, out.String(), errb.String()
	}
	// openAsk starts ask in the background and waits until the session
	// shows it.
	type asker struct {
		c        *exec.Cmd
		out, err *bytes.Buffer
		ask      proto.Ask
	}
	openAsk := func(args ...string) *asker {
		t.Helper()
		a := &asker{c: cmd(append([]string{"ask", "-s", "asking"}, args...)...), out: &bytes.Buffer{}, err: &bytes.Buffer{}}
		a.c.Stdout, a.c.Stderr = a.out, a.err
		if err := a.c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.c.Process.Kill(); a.c.Wait() })
		testutil.Eventually(t, 10*time.Second, 50*time.Millisecond, "the ask in list", func() bool {
			var l []listEntry
			_, out, _ := run("list", "--json")
			json.Unmarshal([]byte(out), &l)
			if len(l) == 1 && l[0].Ask != nil {
				a.ask = *l[0].Ask
				return true
			}
			return false
		})
		return a
	}
	exit := func(a *asker) int {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- a.c.Wait() }()
		select {
		case err := <-done:
			if ee, ok := errors.AsType[*exec.ExitError](err); ok {
				return ee.ExitCode()
			}
			if err != nil {
				t.Fatal(err)
			}
			return 0
		case <-time.After(15 * time.Second):
			t.Fatalf("ask did not exit; stderr %q", a.err.String())
			return -1
		}
	}
	noAsk := func() {
		t.Helper()
		testutil.Eventually(t, 10*time.Second, 50*time.Millisecond, "no ask in list", func() bool {
			var l []listEntry
			_, out, _ := run("list", "--json")
			json.Unmarshal([]byte(out), &l)
			return len(l) == 1 && l[0].Ask == nil
		})
	}

	// 1. Answered from the dashboard.
	a := openAsk("--choice", "Yes", "--choice", "No", "--input", "--json", "Log in to the test account,\nthen answer")
	if a.ask.Message != "Log in to the test account,\nthen answer" || len(a.ask.Choices) != 2 || !a.ask.Input || a.ask.Asker.PID <= 1 {
		t.Errorf("ask %+v", a.ask)
	}
	if _, out, _ := run("list"); !strings.Contains(out, "ready, asking") {
		t.Errorf("list:\n%s", out)
	}
	code, _, errs := run("click", "-s", "asking", "5", "5")
	if code != proto.ExitHumanActive || !strings.Contains(errs, `waiting for a person to answer "Log in to the test account, then answer"`) {
		t.Errorf("click while asking: %d %q", code, errs)
	}
	if code, _, errs := run("windows", "-s", "asking"); code != 0 {
		t.Errorf("windows while asking: %d %q", code, errs)
	}
	if code, _, errs := run("ask", "-s", "asking", "second"); code != proto.ExitFailure || !strings.Contains(errs, "another ask is open on this session") {
		t.Errorf("second ask: %d %q", code, errs)
	}

	base := "http://" + envGet(env, "AGENT_DISPLAY_LISTEN")
	var list proto.APISessionList
	res, err := http.Get(base + proto.PathSessions)
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(res.Body).Decode(&list)
	res.Body.Close()
	if len(list.Sessions) != 1 || list.Sessions[0].Ask == nil || list.Sessions[0].Ask.ID != a.ask.ID {
		t.Fatalf("dashboard sessions %+v", list)
	}
	post := func(body string) (int, string) {
		req, _ := http.NewRequest("POST", base+proto.PathSessions+"/asking/answer", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", base)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if st, b := post(`{"id":"` + a.ask.ID + `","choice":"Maybe"}`); st != 400 {
		t.Errorf("bad choice: %d %s", st, b)
	}
	if st, b := post(`{"id":"` + a.ask.ID + `","choice":"No","text":"the account is locked"}`); st != 200 {
		t.Fatalf("answer: %d %s", st, b)
	}
	if c := exit(a); c != 0 {
		t.Errorf("ask exit %d, stderr %q", c, a.err.String())
	}
	var got askOutput
	if err := json.Unmarshal(a.out.Bytes(), &got); err != nil || got.ID != a.ask.ID || got.Choice != "No" || got.Text != "the account is locked" || got.Declined || got.TimedOut {
		t.Errorf("ask output %q %v", a.out.String(), err)
	}
	noAsk()
	if st, _ := post(`{"id":"` + a.ask.ID + `","choice":"No"}`); st != 409 {
		t.Errorf("late answer: %d", st)
	}
	if code, _, errs := run("click", "-s", "asking", "5", "5"); code != 0 {
		t.Errorf("click after the answer: %d %q", code, errs)
	}

	// 2. Declined with the answer command.
	a = openAsk("Approve the payment?")
	if code, _, errs := run("answer", "-s", "asking", "--decline", "--text", "too expensive"); code != 0 {
		t.Fatalf("answer --decline: %d %q", code, errs)
	}
	if c := exit(a); c != proto.ExitDeclined || a.out.String() != "too expensive\n" || !strings.Contains(a.err.String(), "the person declined") {
		t.Errorf("declined: exit %d, %q %q", c, a.out.String(), a.err.String())
	}

	// 3. The only choice by default.
	a = openAsk("Press Done when the page has loaded")
	if code, _, errs := run("answer", "-s", "asking"); code != 0 {
		t.Fatalf("answer: %d %q", code, errs)
	}
	if c := exit(a); c != 0 || a.out.String() != "Done\n" {
		t.Errorf("default choice: exit %d, %q", c, a.out.String())
	}

	// 4. A timeout withdraws the ask.
	if code, out, errs := run("ask", "-s", "asking", "--timeout", "500ms", "--json", "Anyone?"); code != proto.ExitTimeout ||
		!strings.Contains(out, `"timed_out":true`) || !strings.Contains(errs, "no answer after 500ms") {
		t.Errorf("timeout: %d %q %q", code, out, errs)
	}
	noAsk()

	// 5. So does a signal.
	a = openAsk("Still there?")
	a.c.Process.Signal(syscall.SIGINT)
	if c := exit(a); c != proto.ExitFailure || !strings.Contains(a.err.String(), "ask: interrupted; the question was withdrawn") {
		t.Errorf("SIGINT: exit %d, %q", c, a.err.String())
	}
	noAsk()

	// wait is logged like any session command.
	if code, _, errs := run("wait", "-s", "asking", "--settle", "300ms", "--timeout", "20s"); code != 0 {
		t.Errorf("wait --settle: %d %q", code, errs)
	}

	// The action log so far, as actions --json prints it.
	code, out, errs := run("actions", "-s", "asking", "--json", "-n", "500")
	if code != 0 {
		t.Fatalf("actions: %d %q", code, errs)
	}
	var entries []proto.Action
	for l := range strings.Lines(out) {
		var e proto.Action
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatalf("actions line %q: %v", l, err)
		}
		entries = append(entries, e)
	}
	checkAskLog(t, entries, out)
	if code, text, _ := run("actions", "-s", "asking", "-n", "500"); code != 0 || !strings.Contains(text, `person   answered "No" after `) ||
		!strings.Contains(text, `agent    answered "Done" for the person after `) || !strings.Contains(text, "agent    declined for the person after ") ||
		!strings.Contains(text, "session  ask withdrawn after ") || !strings.Contains(text, "agent    wait -s asking --settle 300ms") {
		t.Errorf("actions text:\n%s", text)
	}

	// 6. The session stopping ends the ask.
	a = openAsk("Last question")
	if code, _, errs := run("stop", "-s", "asking"); code != 0 {
		t.Fatalf("stop: %d %q", code, errs)
	}
	if c := exit(a); c != proto.ExitFailure || !strings.Contains(a.err.String(), `session "asking" ended before the person answered`) {
		t.Errorf("stop: exit %d, %q", c, a.err.String())
	}
	b, err := os.ReadFile(filepath.Join(envGet(env, "XDG_STATE_HOME"), "agent-display", "asking", "actions.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"event":"withdrawn"`) || !strings.Contains(string(b), `"detail":"`+proto.ActionWithdrawnStopped+`"`) {
		t.Errorf("no withdrawn entry for the stop in actions.log:\n%s", b)
	}
}

// checkAskLog checks the action log entries of TestAskEndToEnd before
// the stop; raw is the actions --json output.
func checkAskLog(t *testing.T, entries []proto.Action, raw string) {
	t.Helper()
	for _, secret := range []string{"the account is locked", "too expensive"} {
		if strings.Contains(raw, secret) {
			t.Errorf("reply text %q in the action log", secret)
		}
	}
	var ends []string
	var asks []int
	var answers [][]string
	waited := false
	for _, e := range entries {
		switch {
		case e.Event == proto.ActionEventAnswered || e.Event == proto.ActionEventDeclined:
			// The dashboard's answer is a person's; the answer command's
			// names the process behind it.
			if e.Time.IsZero() || (e.Source == proto.ActionAgent) != (e.Who != nil && e.Who.PID == os.Getpid()) {
				t.Errorf("answer entry %+v", e)
			}
			ends = append(ends, e.Source+" "+e.Event+" "+e.Detail)
		case e.Event == proto.ActionEventWithdrawn:
			if e.Source != proto.ActionSession || e.Detail != proto.ActionWithdrawnAsker || e.Who == nil || e.Who.PID != os.Getpid() {
				t.Errorf("withdrawn entry %+v", e)
			}
			ends = append(ends, e.Event)
		case e.Command == "ask":
			if e.Exit != nil {
				asks = append(asks, *e.Exit)
			}
			if e.Who == nil || e.Who.PID != os.Getpid() {
				t.Errorf("ask entry %+v", e)
			}
		case e.Command == "answer":
			answers = append(answers, e.Args)
		case e.Command == "wait":
			waited = e.Exit != nil && *e.Exit == 0 && strings.Contains(strings.Join(e.Args, " "), "--settle 300ms")
		}
	}
	// The dashboard answer, the decline, the default choice, the timeout
	// and the signal.
	if want := []string{"person answered No", "agent declined ", "agent answered Done", "withdrawn", "withdrawn"}; !slices.Equal(ends, want) {
		t.Errorf("ask ends %q, want %q", ends, want)
	}
	// Six asks: answered, refused as a second one, declined, the default
	// choice, timed out and interrupted.
	slices.Sort(asks)
	if want := []int{0, 0, proto.ExitFailure, proto.ExitFailure, proto.ExitTimeout, proto.ExitDeclined}; !slices.Equal(asks, want) {
		t.Errorf("ask exits %v, want %v", asks, want)
	}
	if len(answers) != 2 || !slices.Contains(answers[0], "(13 characters, hidden)") || !slices.Contains(answers[0], "--decline") {
		t.Errorf("answer entries %q", answers)
	}
	if !waited {
		t.Error("no wait entry")
	}
	// The message is logged with the ask.
	if !slices.ContainsFunc(entries, func(e proto.Action) bool {
		return e.Command == "ask" && slices.Contains(e.Args, "Log in to the test account,\nthen answer")
	}) {
		t.Error("no ask entry with its message")
	}
}
