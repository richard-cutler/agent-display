package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// askOutput is ask's --json object. Every field is always there.
type askOutput struct {
	ID       string `json:"id"`
	Choice   string `json:"choice"`
	Text     string `json:"text"`
	Declined bool   `json:"declined"`
	TimedOut bool   `json:"timed_out"`
	WaitedMS int64  `json:"waited_ms"`
}

// stringList is a flag that collects every value it is given.
type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// cmdAsk is `ask [-s NAME] [--choice LABEL]... [--input] [--timeout DUR]
// [--json] MESSAGE`: open an ask on the session (proto.OpenAsk), which
// the dashboard shows the person, and wait until it closes.
//
// Answered, it prints the chosen label and then the reply text, if any,
// as the person wrote it (exit 0). Declined, it prints the text, if any,
// and fails with proto.ExitDeclined. After --timeout it withdraws the
// ask and fails with proto.ExitTimeout. A signal withdraws it too.
func cmdAsk(a *app, args []string) error {
	f := a.flags("ask", "[--choice LABEL]... [--input] [--timeout DUR] [--json] [-s NAME] MESSAGE")
	f.note = fmt.Sprintf("Shows MESSAGE (up to %d characters, newlines allowed) to the person in the dashboard and waits for their answer.", proto.MaxAskMessage)
	var name string
	var choices stringList
	var input, asJSON bool
	var timeout time.Duration
	f.session(&name)
	f.Var(&choices, "choice", fmt.Sprintf("a button for the person, `LABEL` (repeat for up to %d; default %q)", proto.MaxAskChoices, proto.DefaultAskChoice))
	f.BoolVar(&input, "input", false, "add a text field for a reply")
	f.DurationVar(&timeout, "timeout", 0, "give up after `DUR` (Go duration such as 90s or 10m; 0 waits forever)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 1, 1); err != nil {
		return err
	}
	if timeout < 0 {
		return usageErrorf("ask: --timeout must not be negative")
	}
	if err := proto.ValidAskMessage(pos[0]); err != nil {
		return usageErrorf("ask: %v", err)
	}
	if err := proto.ValidAskChoices(choices); err != nil {
		return usageErrorf("ask: --choice: %v", err)
	}
	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	start := time.Now()
	ac, err := proto.OpenAsk(a.ctx, p.ControlSock(s.Name), proto.Request{Message: pos[0], Choices: choices, Input: input})
	if re, ok := errors.AsType[*proto.RemoteError](err); ok {
		switch re.Code {
		case proto.CodeStopping:
			return fmt.Errorf("ask: session %q is stopping", s.Name)
		case proto.CodeAskOpen:
			return fmt.Errorf("ask: session %q: %s", s.Name, re.Message)
		}
	}
	if err != nil && a.ctx.Err() != nil {
		// The session shows the ask before its reply reaches us, so a
		// signal can land in between. Closing the connection withdraws it.
		return errInterruptedAsk
	}
	if err != nil {
		return fmt.Errorf("ask: session %q: %w", s.Name, err)
	}
	defer ac.Close()
	fmt.Fprintf(a.stderr, "agent-display: asked a person on session %q; waiting for an answer in the dashboard\n", s.Name)

	type result struct {
		res proto.AskResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		r, err := ac.Result()
		done <- result{r, err}
	}()
	var expired <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		expired = t.C
	}
	out := askOutput{ID: ac.Ask.ID}
	select {
	case r := <-done:
		out.WaitedMS = time.Since(start).Milliseconds()
		if r.err != nil {
			if re, ok := errors.AsType[*proto.RemoteError](r.err); ok && re.Code != proto.CodeStopping {
				return fmt.Errorf("ask: session %q: %s", s.Name, re.Message)
			}
			return fmt.Errorf("ask: session %q ended before the person answered", s.Name)
		}
		out.Choice, out.Text, out.Declined = r.res.Choice, r.res.Text, r.res.Declined
		if err := printAsk(a, asJSON, out); err != nil {
			return err
		}
		if out.Declined {
			return &proto.ExitError{Code: proto.ExitDeclined, Err: errors.New("the person declined")}
		}
		return nil
	case <-expired:
		ac.Close()
		out.TimedOut = true
		out.WaitedMS = time.Since(start).Milliseconds()
		if asJSON {
			if err := writeJSON(a.stdout, out); err != nil {
				return err
			}
		}
		return &proto.ExitError{Code: proto.ExitTimeout, Err: fmt.Errorf("ask: no answer after %v; the question was withdrawn", timeout)}
	case <-a.ctx.Done():
		ac.Close()
		return errInterruptedAsk
	}
}

// errInterruptedAsk is ask's error after a signal.
var errInterruptedAsk = errors.New("ask: interrupted; the question was withdrawn")

// printAsk prints an answer: as JSON, or the chosen label (none when
// declined) and the reply text on the lines after it. The text is the
// person's own, so it is printed as written, without a fence.
func printAsk(a *app, asJSON bool, out askOutput) error {
	if asJSON {
		return writeJSON(a.stdout, out)
	}
	var b strings.Builder
	if !out.Declined {
		b.WriteString(out.Choice + "\n")
	}
	if out.Text != "" {
		b.WriteString(out.Text)
		if !strings.HasSuffix(out.Text, "\n") {
			b.WriteString("\n")
		}
	}
	_, err := fmt.Fprint(a.stdout, b.String())
	return err
}

// cmdAnswer is `answer [-s NAME] [CHOICE] [--text TEXT] [--decline]`:
// answer the session's open ask through the answer op, as a person in
// the dashboard would. CHOICE may be left out when the ask has only one.
func cmdAnswer(a *app, args []string) error {
	f := a.flags("answer", "[CHOICE] [--text TEXT] [--decline] [-s NAME]")
	f.note = "Answers the session's open ask, as a person would in the dashboard."
	var name string
	var text setString
	var decline bool
	f.session(&name)
	f.Var(&text, "text", "the reply `TEXT` (for an ask with --input, or with --decline)")
	f.BoolVar(&decline, "decline", false, "decline the ask")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 1); err != nil {
		return err
	}
	if decline && len(pos) == 1 {
		return usageErrorf("answer: give CHOICE or --decline, not both")
	}
	if err := proto.ValidAskReply(text.value); err != nil {
		return usageErrorf("answer: --text: %v", err)
	}
	s, err := findSession(a, name)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return err
	}
	sock := p.ControlSock(s.Name)
	var info proto.InfoReply
	if err := proto.Call(a.ctx, sock, proto.Request{Op: proto.OpInfo}, &info); err != nil {
		return fmt.Errorf("answer: session %q: %w", s.Name, err)
	}
	ask := info.Ask
	if ask == nil {
		return fmt.Errorf("answer: no ask is open on session %q", s.Name)
	}
	req := proto.Request{Op: proto.OpAnswer, ID: ask.ID, Text: text.value, Decline: decline}
	if !decline {
		switch {
		case len(pos) == 1:
			req.Choice = pos[0]
		case len(ask.Choices) == 1:
			req.Choice = ask.Choices[0]
		default:
			return usageErrorf("answer: the ask has %d choices; give one of %s", len(ask.Choices), fence.OneLine(quoteLabels(ask.Choices)))
		}
		if !slices.Contains(ask.Choices, req.Choice) {
			return usageErrorf("answer: %q is not one of the ask's choices (%s)", req.Choice, fence.OneLine(quoteLabels(ask.Choices)))
		}
		if text.set && !ask.Input {
			return usageErrorf("answer: the ask has no text field, so --text needs --decline")
		}
	}
	err = proto.Call(a.ctx, sock, req, nil)
	if re, ok := errors.AsType[*proto.RemoteError](err); ok && re.Code == proto.CodeNoAsk {
		return fmt.Errorf("answer: the ask on session %q closed before the answer arrived", s.Name)
	}
	if err != nil {
		return fmt.Errorf("answer: session %q: %w", s.Name, err)
	}
	return nil
}

// quoteLabels formats labels as "A", "B", "C".
func quoteLabels(labels []string) string {
	q := make([]string, len(labels))
	for i, l := range labels {
		q[i] = fmt.Sprintf("%q", l)
	}
	return strings.Join(q, ", ")
}
