package ctl

import (
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestInputRefusal(t *testing.T) {
	if err := InputRefusal(proto.InfoReply{}); err != nil {
		t.Errorf("idle: %v", err)
	}
	err := InputRefusal(proto.InfoReply{HumanActive: true})
	if ee, ok := err.(*proto.ExitError); !ok || ee.Code != proto.ExitHumanActive || err.Error() != proto.HumanActiveMessage {
		t.Errorf("active: %v", err)
	}
	// An open ask wins over recent input: it says why.
	info := proto.InfoReply{HumanActive: true}
	info.Ask = &proto.Ask{Message: "Solve the\ncaptcha \u202eplease"}
	err = InputRefusal(info)
	want := `waiting for a person to answer "Solve the captcha please"; input is refused until then (--force overrides)`
	if ee, ok := err.(*proto.ExitError); !ok || ee.Code != proto.ExitHumanActive || err.Error() != want {
		t.Errorf("asking: %v", err)
	}
}

func TestAskPreview(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"short", `"short"`},
		{"  two\n\nlines\t ", `"two lines"`},
		{strings.Repeat("ab", 50), `"` + strings.Repeat("ab", 40) + `..."`},
		{strings.Repeat("é", 81), `"` + strings.Repeat("é", 80) + `..."`},
	} {
		if got := AskPreview(c.in); got != c.want {
			t.Errorf("%q: %s, want %s", c.in, got, c.want)
		}
	}
}
