package proto

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

func TestAskValidation(t *testing.T) {
	ok := []Request{
		{Op: OpAsk, Message: "Log in, then press Done"},
		{Op: OpAsk, Message: "two\nlines", Choices: []string{"Yes", "No"}, Input: true},
		{Op: OpAsk, Message: strings.Repeat("é", MaxAskMessage), Choices: []string{strings.Repeat("ü", MaxAskChoice)}},
		{Op: OpAsk, Message: "m", Choices: []string{"1", "2", "3", "4", "5", "6", "7", "8"}},
		{Op: OpAnswer, ID: "abc", Choice: "Yes"},
		{Op: OpAnswer, ID: "abc", Choice: "Yes", Text: strings.Repeat("x", MaxAskReply)},
		{Op: OpAnswer, ID: "abc", Decline: true},
		{Op: OpAnswer, ID: "abc", Decline: true, Text: "line\nbreak"},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []struct {
		r    Request
		want string
	}{
		{Request{Op: OpAsk}, "empty"},
		{Request{Op: OpAsk, Message: " \n "}, "empty"},
		{Request{Op: OpAsk, Message: strings.Repeat("a", MaxAskMessage+1)}, "2001 characters"},
		{Request{Op: OpAsk, Message: "tab\there"}, "U+0009"},
		{Request{Op: OpAsk, Message: "cr\r\n"}, "U+000D"},
		{Request{Op: OpAsk, Message: "esc\x1b[2J"}, "U+001B"},
		{Request{Op: OpAsk, Message: "bad \xff"}, "UTF-8"},
		{Request{Op: OpAsk, Message: "m", Choices: []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"}}, "9 choices"},
		{Request{Op: OpAsk, Message: "m", Choices: []string{""}}, "choice 1 is empty"},
		{Request{Op: OpAsk, Message: "m", Choices: []string{"ok", "  "}}, "choice 2 is empty"},
		{Request{Op: OpAsk, Message: "m", Choices: []string{strings.Repeat("a", MaxAskChoice+1)}}, "65 characters"},
		{Request{Op: OpAsk, Message: "m", Choices: []string{"a\nb"}}, "control"},
		{Request{Op: OpAsk, Message: "m", Choices: []string{"Yes", "Yes"}}, "twice"},
		{Request{Op: OpAnswer, Choice: "Yes"}, "id"},
		{Request{Op: OpAnswer, ID: "abc"}, "choice or decline"},
		{Request{Op: OpAnswer, ID: "abc", Choice: "Yes", Decline: true}, "either"},
		{Request{Op: OpAnswer, ID: "abc", Choice: "Yes", Text: strings.Repeat("x", MaxAskReply+1)}, "4097 bytes"},
		{Request{Op: OpAnswer, ID: "abc", Choice: "Yes", Text: "nul\x00"}, "NUL"},
	}
	for _, c := range bad {
		if err := c.r.Validate(); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.r, err, c.want)
		}
	}
	if got := AskChoices(nil); !slices.Equal(got, []string{DefaultAskChoice}) {
		t.Error(got)
	}
	if got := AskChoices([]string{"A"}); !slices.Equal(got, []string{"A"}) {
		t.Error(got)
	}
}

// OpenAsk and Result against a server that answers through Hold.
func TestOpenAsk(t *testing.T) {
	sock := filepath.Join(testutil.ShortTempDir(t), "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	answers := make(chan any, 4)
	go Serve(ctx, l, func(ctx context.Context, req Request) (any, error) {
		if req.Message == "busy" {
			return nil, &RemoteError{Code: CodeAskOpen, Message: "another ask is open"}
		}
		a := Ask{ID: "id1", Message: req.Message, Choices: AskChoices(req.Choices), Since: time.Now()}
		return Hold(AskReply{Ask: a}, func(c net.Conn) {
			v := <-answers
			if v != nil {
				WriteLine(c, v)
			}
		}), nil
	}, nil)

	if _, err := OpenAsk(ctx, sock, Request{Message: "busy"}); err == nil || err.(*RemoteError).Code != CodeAskOpen {
		t.Errorf("busy: %v", err)
	}

	// The answer written at once arrives with the reply.
	answers <- AskResult{Choice: "Done", Text: "ok"}
	ac, err := OpenAsk(ctx, sock, Request{Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if ac.Ask.ID != "id1" || ac.Ask.Message != "hello" {
		t.Errorf("ask %+v", ac.Ask)
	}
	if r, err := ac.Result(); err != nil || r != (AskResult{Choice: "Done", Text: "ok"}) {
		t.Errorf("result %+v %v", r, err)
	}
	ac.Close()

	answers <- ErrorReply{Error: "the session is stopping", Code: CodeStopping}
	ac, _ = OpenAsk(ctx, sock, Request{Message: "x"})
	if _, err := ac.Result(); err == nil || err.(*RemoteError).Code != CodeStopping {
		t.Errorf("stopping: %v", err)
	}
	ac.Close()

	answers <- nil
	ac, _ = OpenAsk(ctx, sock, Request{Message: "x"})
	if _, err := ac.Result(); !errors.Is(err, ErrAskClosed) {
		t.Errorf("closed: %v", err)
	}
	ac.Close()
}
