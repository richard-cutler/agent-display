package proto

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestActionValidate(t *testing.T) {
	ok := []Request{
		{Op: OpAction, Action: &Action{Source: ActionAgent, Command: "click"}},
		{Op: OpAction, Action: &Action{Source: ActionAgent, Command: "open-url", Args: []string{"x"}}},
		{Op: OpActions},
		{Op: OpActions, Limit: MaxActions, After: 7},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []Request{
		{Op: OpAction},
		{Op: OpAction, Action: &Action{Source: ActionPerson, Command: "click"}},
		{Op: OpAction, Action: &Action{Source: ActionAgent}},
		{Op: OpAction, Action: &Action{Source: ActionAgent, Command: "Click"}},
		{Op: OpAction, Action: &Action{Source: ActionAgent, Command: strings.Repeat("a", MaxActionCommand+1)}},
		{Op: OpAction, Action: &Action{Source: ActionAgent, Command: "click", Event: ActionEventDesktop}},
		{Op: OpAction, Action: &Action{Source: ActionAgent, Command: "click", DurationMS: -1}},
		{Op: OpActions, Limit: MaxActions + 1},
		{Op: OpActions, Limit: -1},
		{Op: OpActions, After: -1},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v accepted", r)
		}
	}
	if RequestLimit(OpAction) != MaxRequestBytes || RequestLimit(OpActions) != MaxRequestBytes {
		t.Error("request limits")
	}
	// The largest entry the CLI sends fits the limit even when every
	// byte of its arguments is escaped.
	a := Action{Source: ActionAgent, Command: "type", Args: []string{strings.Repeat("\x01", MaxActionArgBytes)}, Error: strings.Repeat("\x01", MaxActionText)}
	b, _ := json.Marshal(Request{Op: OpAction, Action: &a})
	if len(b)+1 > RequestLimit(OpAction) {
		t.Errorf("largest action request is %d bytes", len(b))
	}
}

func TestCutActionText(t *testing.T) {
	tests := map[string]string{
		"":                       "",
		"  one line  ":           "one line",
		"first\nsecond":          "first",
		"\n\nafter blank lines":  "after blank lines",
		strings.Repeat("é", 200): strings.Repeat("é", 200),
		strings.Repeat("é", 201): strings.Repeat("é", 197) + "...",
	}
	for in, want := range tests {
		if got := CutActionText(in); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestActionJSON(t *testing.T) {
	// Agent entries carry exit 0; person and session entries leave out
	// what they don't use.
	zero := 0
	b, _ := json.Marshal(Action{Seq: 1, Source: ActionAgent, Command: "click", Exit: &zero})
	if !strings.Contains(string(b), `"exit":0`) || strings.Contains(string(b), "event") || strings.Contains(string(b), "who") {
		t.Errorf("agent %s", b)
	}
	b, _ = json.Marshal(Action{Seq: 2, Source: ActionPerson, Event: ActionEventDesktop, DurationMS: 5})
	if strings.Contains(string(b), "exit") || strings.Contains(string(b), "command") || !strings.Contains(string(b), `"event":"desktop"`) {
		t.Errorf("person %s", b)
	}
}
