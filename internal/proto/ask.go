package proto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// The ask and answer ops. An agent asks a person something through the
// dashboard and waits for the answer:
//
//  1. The client sends {"op":"ask"} with Message, Choices and Input.
//  2. The session answers with an AskReply (the open Ask) and keeps the
//     connection open. The ask is in SessionInfo.Ask from then on.
//  3. When someone answers (the answer op, from the dashboard or the
//     `answer` command), the session writes one AskResult line and
//     closes the connection. When the session stops first, it writes an
//     ErrorReply with CodeStopping instead.
//
// The client withdraws the ask by closing the connection (its timeout
// ran out, or it was interrupted). The session holds at most one open
// ask.

// Ask limits.
const (
	// MaxAskMessage bounds an ask's message, in characters (code points).
	MaxAskMessage = 2000
	// MaxAskChoices bounds an ask's choice labels.
	MaxAskChoices = 8
	// MaxAskChoice bounds one choice label, in characters.
	MaxAskChoice = 64
	// MaxAskReply bounds the person's reply text, in bytes of UTF-8.
	MaxAskReply = 4 << 10
	// DefaultAskChoice is the only choice of an ask that names none.
	DefaultAskChoice = "Done"
)

// Ask is the open ask of a session (SessionInfo.Ask).
type Ask struct {
	// ID is random, new for every ask; an answer names it.
	ID string `json:"id"`
	// Message is the agent's question. It may hold newlines.
	Message string `json:"message"`
	// Choices are the labels the person picks from, at least one.
	Choices []string `json:"choices"`
	// Input says the ask has a text field for a reply.
	Input bool `json:"input,omitempty"`
	// Since is when the ask opened.
	Since time.Time `json:"since"`
	// Asker is who asked.
	Asker Asker `json:"asker"`
}

// Asker is the process behind an ask: the computed owner of the asking
// command (the agent), or the command itself when no owner was found.
type Asker struct {
	PID int `json:"pid"`
	// Name is the basename of its argv[0], else of its executable, at
	// most MaxProcessName bytes.
	Name string `json:"name"`
}

// AskReply is the first reply to ask: the ask as it is now open.
type AskReply struct {
	Ask Ask `json:"ask"`
}

// AskResult is the second line on an ask connection: how the person
// answered.
type AskResult struct {
	// Choice is the picked label; empty when Declined.
	Choice string `json:"choice,omitempty"`
	// Text is the person's reply, if any.
	Text     string `json:"text,omitempty"`
	Declined bool   `json:"declined,omitempty"`
}

// AskChoices returns choices, or DefaultAskChoice alone when there are
// none.
func AskChoices(choices []string) []string {
	if len(choices) == 0 {
		return []string{DefaultAskChoice}
	}
	return choices
}

// ValidAskMessage checks an ask's message: 1 to MaxAskMessage
// characters of UTF-8, newlines allowed, no other control characters.
func ValidAskMessage(m string) error {
	if !utf8.ValidString(m) {
		return errors.New("the message is not valid UTF-8")
	}
	n := utf8.RuneCountInString(m)
	if n == 0 || strings.TrimSpace(m) == "" {
		return errors.New("the message is empty")
	}
	if n > MaxAskMessage {
		return fmt.Errorf("the message has %d characters; the limit is %d", n, MaxAskMessage)
	}
	if i := strings.IndexFunc(m, func(r rune) bool { return r != '\n' && unicode.IsControl(r) }); i >= 0 {
		r, _ := utf8.DecodeRuneInString(m[i:])
		return fmt.Errorf("the message holds the control character %U; only newlines are allowed", r)
	}
	return nil
}

// ValidAskChoices checks an ask's choice labels: at most MaxAskChoices,
// each 1 to MaxAskChoice characters of UTF-8 without control
// characters, not blank, and no two alike.
func ValidAskChoices(choices []string) error {
	if len(choices) > MaxAskChoices {
		return fmt.Errorf("%d choices; the limit is %d", len(choices), MaxAskChoices)
	}
	for i, c := range choices {
		switch n := utf8.RuneCountInString(c); {
		case !utf8.ValidString(c):
			return fmt.Errorf("choice %d is not valid UTF-8", i+1)
		case strings.TrimSpace(c) == "":
			return fmt.Errorf("choice %d is empty", i+1)
		case n > MaxAskChoice:
			return fmt.Errorf("choice %d has %d characters; the limit is %d", i+1, n, MaxAskChoice)
		case strings.ContainsFunc(c, unicode.IsControl):
			return fmt.Errorf("choice %d holds a control character", i+1)
		case slices.Contains(choices[:i], c):
			return fmt.Errorf("choice %q is given twice", c)
		}
	}
	return nil
}

// ValidAskReply checks the person's reply text: valid UTF-8 of at most
// MaxAskReply bytes, without NUL.
func ValidAskReply(t string) error {
	switch {
	case len(t) > MaxAskReply:
		return fmt.Errorf("the reply has %d bytes; the limit is %d", len(t), MaxAskReply)
	case !utf8.ValidString(t):
		return errors.New("the reply is not valid UTF-8")
	case strings.ContainsRune(t, 0):
		return errors.New("the reply holds a NUL character")
	}
	return nil
}

func (r Request) validateAsk() error {
	if err := ValidAskMessage(r.Message); err != nil {
		return err
	}
	return ValidAskChoices(r.Choices)
}

func (r Request) validateAnswer() error {
	switch {
	case r.ID == "" || len(r.ID) > 64:
		return errors.New("answer needs the ask's id")
	case r.Decline && r.Choice != "":
		return errors.New("an answer either picks a choice or declines")
	case !r.Decline && r.Choice == "":
		return errors.New("answer needs a choice or decline")
	}
	return ValidAskReply(r.Text)
}

// AskConn is the client's end of an open ask.
type AskConn struct {
	// Ask is the ask the session opened.
	Ask Ask
	c   net.Conn
	r   *LineReader
}

// OpenAsk sends an ask request (req.Op is set to OpAsk) to the control
// socket at sock and returns the open ask. The connection has no
// deadline after the reply; ctx bounds only the request and its reply.
// Close withdraws the ask.
func OpenAsk(ctx context.Context, sock string, req Request) (*AskConn, error) {
	req.Op = OpAsk
	ctx, cancel := context.WithTimeout(ctx, RequestTimeout)
	defer cancel()
	c, err := Dial(ctx, sock)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { c.Close() })
	fail := func(err error) (*AskConn, error) {
		stop()
		c.Close()
		return nil, err
	}
	if err := WriteLine(c, req); err != nil {
		return fail(fmt.Errorf("sending ask: %w", err))
	}
	// One reader for both lines: an answer given at once may arrive in
	// the same read as the reply.
	lr := NewLineReader(c, MaxReplyBytes)
	line, err := lr.Next()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return fail(fmt.Errorf("ask: no reply: %w", err))
	}
	var r AskReply
	if err := decodeReply(line, &r); err != nil {
		return fail(err)
	}
	if !stop() {
		c.Close()
		return nil, fmt.Errorf("ask: %w", ctx.Err())
	}
	_ = c.SetDeadline(time.Time{})
	return &AskConn{Ask: r.Ask, c: c, r: lr}, nil
}

// ErrAskClosed is Result's error when the session closed the connection
// without a result.
var ErrAskClosed = errors.New("the session closed the ask without an answer")

// Result waits for the ask to close and returns the person's answer. It
// returns a *RemoteError with CodeStopping when the session stopped,
// ErrAskClosed when the connection closed without a result, and an
// error once Close has been called.
func (a *AskConn) Result() (AskResult, error) {
	line, err := a.r.Next()
	if err != nil {
		if errors.Is(err, net.ErrClosed) {
			return AskResult{}, err
		}
		return AskResult{}, ErrAskClosed
	}
	var res AskResult
	if err := decodeReply(line, &res); err != nil {
		return AskResult{}, err
	}
	return res, nil
}

// Close withdraws the ask if it is still open.
func (a *AskConn) Close() error { return a.c.Close() }

// decodeReply decodes a reply line into v, or returns the *RemoteError
// of an error reply.
func decodeReply(line []byte, v any) error {
	var e ErrorReply
	if err := json.Unmarshal(line, &e); err != nil {
		return fmt.Errorf("bad reply: %w", err)
	}
	if e.Error != "" {
		return &RemoteError{Code: e.Code, Message: e.Error}
	}
	if err := json.Unmarshal(line, v); err != nil {
		return fmt.Errorf("bad reply: %w", err)
	}
	return nil
}
