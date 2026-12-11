package proto

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The control socket, sessions/<name>/control.sock.
//
// One request per connection: the client writes one Request as a JSON
// line, the session answers with one JSON line and closes. The reply is
// an ErrorReply when its "error" field is non-empty, else the op's reply
// type. The session refuses unknown fields and checks SO_PEERCRED uid on
// accept (Serve does both).

// Control socket ops.
const (
	OpInfo     = "info"
	OpRun      = "run"
	OpRegister = "register"
	OpClipSet  = "clip_set"
	OpFocus    = "focus"
	OpWindows  = "windows"
	OpStop     = "stop"
	OpResize   = "resize"
	// OpAttach keeps its connection open after the reply; see Attach.
	OpAttach = "attach"
	// OpAsk keeps its connection open until the ask closes; see Ask.
	OpAsk    = "ask"
	OpAnswer = "answer"
)

// Control socket limits.
const (
	// RequestTimeout is the deadline for one request, from accept to the
	// reply being written.
	RequestTimeout = 10 * time.Second
	// MaxRequestBytes bounds a request line (newline included) for every
	// op except run and clip_set.
	MaxRequestBytes = 64 << 10
	// MaxRunRequestBytes bounds a run request, which carries the caller's
	// whole environment. A developer shell's environment can be larger
	// than MaxRequestBytes, so run gets more.
	MaxRunRequestBytes = 1 << 20
	// MaxClipText bounds clip_set text, in bytes of UTF-8: one byte under
	// 1 MiB. xclip serves a selection of 1 MiB or more with the INCR
	// protocol (its chunk is the server's maximum request size over 4,
	// 1048575 bytes on Xvnc), and Xvnc, which fetches the clipboard for
	// its viewers whenever one is connected, ignores INCR replies. The
	// owner then waits for Xvnc for good and answers no one else, which
	// leaves the desktop's clipboard unreadable.
	MaxClipText = 1<<20 - 1
	// MaxClipRequestBytes bounds a clip_set request: MaxClipText of text
	// can grow up to 6 times when JSON escapes control characters.
	MaxClipRequestBytes = 6<<20 + 4<<10
	// MaxControlLine is the most a server reads before it knows the op.
	MaxControlLine = MaxClipRequestBytes
	// MaxReplyBytes bounds a reply line.
	MaxReplyBytes = 8 << 20
	// MaxRunArgs bounds run's argv.
	MaxRunArgs = 256
	// ClipSetTimeout is how long clip_set waits for `xclip -o` to return
	// the text before it fails.
	ClipSetTimeout = 3 * time.Second
)

// RequestLimit is the largest request line accepted for op.
func RequestLimit(op string) int {
	switch op {
	case OpRun, OpBrowser:
		return MaxRunRequestBytes
	case OpClipSet:
		return MaxClipRequestBytes
	case OpAction, OpActions:
		// An action entry is at most MaxActionArgBytes of arguments plus
		// short fields, which JSON escaping can grow sixfold.
		return MaxRequestBytes
	}
	return MaxRequestBytes
}

// Request is one control socket request. Which fields an op uses:
//
//	info      (none)                      reply InfoReply
//	run       Argv, Cwd, Env              reply RunReply
//	register  PID, Start, Argv, Cwd       reply Empty
//	clip_set  Text                        reply Empty
//	focus     ID                          reply Empty
//	windows   (none)                      reply WindowsReply
//	stop      (none)                      reply Empty, then the session shuts down
//	resize    Width, Height               reply Empty
//	attach    (none)                      reply AttachReply, then the connection stays open
//	ask       Message, Choices, Input     reply AskReply, then one AskResult line when the ask closes
//	answer    ID, Choice, Text, Decline   reply Empty
//
// The browser ops are listed in browser.go, the action log's in
// actions.go.
type Request struct {
	Op string `json:"op"`
	// Argv: for run, the program and its arguments (1 to MaxRunArgs,
	// argv[0] non-empty; without a slash it is looked up in the merged
	// environment's PATH). For register, the foreground command, shown
	// in the dashboard's recent runs.
	Argv []string `json:"argv,omitempty"`
	// Cwd is absolute. For run it is the program's working directory.
	Cwd string `json:"cwd,omitempty"`
	// Env is the caller's environment as KEY=value entries. The session
	// applies the session's overrides on top (sessenv.Build).
	Env []string `json:"env,omitempty"`
	// PID and Start identify the foreground `run` process registering
	// itself before it execs CMD. Start is optional (0 means the session
	// reads it from /proc on receipt).
	PID   int    `json:"pid,omitempty"`
	Start uint64 `json:"start,omitempty"`
	// Text is the clipboard text for clip_set, valid UTF-8 of at most
	// MaxClipText bytes. Empty clears the clipboard. For answer it is
	// the person's reply (ValidAskReply).
	Text string `json:"text,omitempty"`
	// ID is the window for focus: "0x<hex>" or decimal (ValidWindowID).
	// For answer it is the open ask's Ask.ID.
	ID string `json:"id,omitempty"`
	// Width and Height are the desktop size for resize, each 1 to
	// MaxScreen. The session also refuses sizes below its minimum or
	// above session.max_size.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// URL, Flags and Fresh are browser's first page, extra Chromium
	// flags and throwaway profile.
	URL   string   `json:"url,omitempty"`
	Flags []string `json:"flags,omitempty"`
	Fresh bool     `json:"fresh,omitempty"`
	// Message, Choices and Input are an ask's question, its choice
	// labels (none means DefaultAskChoice alone) and whether it has a
	// text field (ValidAskMessage, ValidAskChoices).
	Message string   `json:"message,omitempty"`
	Choices []string `json:"choices,omitempty"`
	Input   bool     `json:"input,omitempty"`
	// Choice is the label an answer picks. Decline declines the ask
	// instead, and Choice is empty then.
	Choice  string `json:"choice,omitempty"`
	Decline bool   `json:"decline,omitempty"`
	// Action is the entry for action.
	Action *Action `json:"action,omitempty"`
	// Limit and After select actions' entries: the newest Limit (0 means
	// MaxActions) of those with a Seq above After.
	Limit int   `json:"limit,omitempty"`
	After int64 `json:"after,omitempty"`
}

// MaxScreen is the largest side a resize request may name; it matches
// config.MaxScreen.
const MaxScreen = 8192

// Validate checks the fields the request's op uses. Serve calls it before
// the handler, so handlers can rely on it.
func (r Request) Validate() error {
	switch r.Op {
	case OpInfo, OpWindows, OpStop, OpAttach, OpBrowserStop:
		return nil
	case OpBrowser:
		return r.validateBrowser()
	case OpAction:
		return r.validateAction()
	case OpActions:
		return r.validateActions()
	case OpRun:
		if len(r.Argv) == 0 || len(r.Argv) > MaxRunArgs || r.Argv[0] == "" {
			return fmt.Errorf("argv must have 1 to %d elements and a non-empty first", MaxRunArgs)
		}
		if !filepath.IsAbs(r.Cwd) {
			return errors.New("cwd must be absolute")
		}
		for _, e := range r.Env {
			if k, _, ok := strings.Cut(e, "="); !ok || k == "" {
				return fmt.Errorf("env entry %q is not KEY=value", e)
			}
		}
		return nil
	case OpRegister:
		// Argv is for display only (the CLI sends it through CapArgv and
		// the session caps it again), so neither its size nor its count
		// can fail a foreground run.
		if r.PID <= 0 {
			return errors.New("register needs a pid")
		}
		return nil
	case OpClipSet:
		if len(r.Text) > MaxClipText || !utf8.ValidString(r.Text) {
			return fmt.Errorf("text must be valid UTF-8 of at most %d bytes", MaxClipText)
		}
		return nil
	case OpResize:
		if r.Width < 1 || r.Height < 1 || r.Width > MaxScreen || r.Height > MaxScreen {
			return fmt.Errorf("resize needs a width and height from 1 to %d", MaxScreen)
		}
		return nil
	case OpFocus:
		if !ValidWindowID(r.ID) {
			return fmt.Errorf("bad window id %q", r.ID)
		}
		return nil
	case OpAsk:
		return r.validateAsk()
	case OpAnswer:
		return r.validateAnswer()
	}
	return &RemoteError{Code: CodeUnknownOp, Message: fmt.Sprintf("unknown op %q", r.Op)}
}

// ValidWindowID reports whether id is "0x" followed by hex digits, or
// decimal digits, fitting 64 bits.
func ValidWindowID(id string) bool {
	s, base := id, 10
	if h, ok := strings.CutPrefix(id, "0x"); ok {
		s, base = h, 16
	}
	_, err := strconv.ParseUint(s, base, 64)
	return s != "" && err == nil
}

// Error codes in ErrorReply.Code.
const (
	CodeBadRequest = "bad_request"
	CodeUnknownOp  = "unknown_op"
	CodeStopping   = "stopping"
	CodeFailed     = "failed"
	// CodeNoWindow: focus named a window id that is not a top-level window
	// of the session. The dashboard answers it with 404.
	CodeNoWindow = "no_window"
	// CodeBusy: resize could not take the desktop's input lock within a
	// few seconds because an input command holds it. Nothing changed;
	// try again later.
	CodeBusy = "busy"
	// CodeAskOpen: ask found another ask open on the session. The
	// message names it and who asked it.
	CodeAskOpen = "ask_open"
	// CodeNoAsk: answer named an ask that is not the open one (it was
	// answered or withdrawn, or never existed). The dashboard answers it
	// with 409.
	CodeNoAsk = "no_ask"
)

// ErrorReply is the reply to a request that failed.
type ErrorReply struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// RemoteError is an ErrorReply as a Go error. Call returns it for error
// replies; a handler may return one to choose the code.
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string { return e.Message }

// Empty is the reply of ops that return nothing.
type Empty struct{}

// InfoReply is the reply to info: the session.json fields plus live
// state.
type InfoReply struct {
	SessionInfo
	// HumanActive is true while less than session.human_idle has passed
	// since HumanInputAt.
	HumanActive bool `json:"human_active"`
	// HumanInputAt is when the dashboard last reported human input; nil
	// if never.
	HumanInputAt *time.Time `json:"human_input_at,omitempty"`
	// Viewers is the number of open viewer streams the dashboard last
	// reported (RegMsg type "viewers"); 0 without a dashboard.
	Viewers int `json:"viewers"`
	// Runs are every run the session remembers, oldest first: the newest
	// MaxRuns, the list the registration sends, preceded by the older
	// runs that are still running or among the MaxRuns that ended last,
	// with an empty Argv and Cwd. open-url reads it to tell whether the
	// browser it started has already exited, and `wait --exit` to see a
	// program end.
	Runs []RunInfo `json:"runs,omitempty"`
}

// RunReply is the reply to run.
type RunReply struct {
	PID int `json:"pid"`
	// Log is the file the program's stdout and stderr go to,
	// paths.RunLog(name, n).
	Log string `json:"log"`
}

// Window is one top-level window. Title and Class are unfenced program
// text; the CLI fences them for agents and the dashboard renders them as
// text.
type Window struct {
	// ID is "0x" and lowercase hex, as wmctrl prints it.
	ID      string `json:"id"`
	Title   string `json:"title"`
	Class   string `json:"class"`
	PID     int    `json:"pid"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	Focused bool   `json:"focused"`
}

// WindowsReply is the reply to windows.
type WindowsReply struct {
	Windows []Window `json:"windows"`
}
