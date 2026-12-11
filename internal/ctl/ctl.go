// Package ctl drives a session's desktop for the control commands:
// input with xdotool, windows with wmctrl (and the xprop/xdotool
// fallback for the wmctrl 1.07 crash), the clipboard with xclip,
// screenshots over the VNC socket with package rfb, and the
// human-active check through the session's control socket.
//
// The CLI's control commands (internal/cli/control.go) call these
// functions in the CLI process. The session calls Windows, Focus and
// ClipboardServe to answer the windows, focus and clip_set control ops,
// and backend/x11's Display.Tool calls Tool.
//
// Text from programs (window titles, classes, clipboard) is returned
// unfenced; fencing for agents happens in the CLI output (Format*
// functions in format.go).
package ctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// Absolute paths of the X tools. Tool runs nothing else.
var Tools = map[string]string{
	"xdotool":  "/usr/bin/xdotool",
	"wmctrl":   "/usr/bin/wmctrl",
	"xprop":    "/usr/bin/xprop",
	"xclip":    "/usr/bin/xclip",
	"xwininfo": "/usr/bin/xwininfo",
}

// Limits.
const (
	ToolTimeout   = 30 * time.Second
	MaxToolStdout = proto.MaxClipText + 1
	MaxToolStderr = 4 << 10
	MaxTypeBytes  = 16 << 10
	MaxKeys       = 64
	MaxScroll     = 100
	// KeepShots is how many screenshots ShotsDir keeps.
	KeepShots = 20
)

// maxKeyBytes bounds one key combo, in bytes.
const maxKeyBytes = 64

// toolWaitDelay bounds how long Tool waits for the output pipes after
// the tool exits, in case it left a child holding them (xclip -i does).
const toolWaitDelay = 2 * time.Second

// Target is a session's desktop as the control commands drive it.
type Target struct {
	// Name is the session name, for messages.
	Name string
	// Display is ":<n>"; XAuthority the cookie file.
	Display    string
	XAuthority string
	// ControlSocket is the session's control.sock.
	ControlSocket string
	// VNCSocket is the session's vnc.sock, for Shot.
	VNCSocket string
	// SessionDir is where ClipboardServe writes its temporary clip-*
	// file.
	SessionDir string
	// ShotsDir is where Shot writes when no output file is given.
	ShotsDir string
	// MaxWidth and MaxHeight are session.max_size: the largest
	// framebuffer Shot accepts from the VNC server.
	MaxWidth, MaxHeight int
	// Session is the session.json the target came from. For a Docker
	// session (Backend proto.BackendDocker) the tools, the clipboard and
	// the X connection of Type run in its container through package
	// launch; XAuthority is then the host's copy of the cookie, which
	// only Type's X connection reads.
	Session proto.SessionInfo
}

// TargetFor builds the Target for a session.
func TargetFor(s proto.SessionInfo, p paths.Paths, maxSize config.Size) Target {
	return Target{
		Name: s.Name, Display: s.Display, XAuthority: p.Xauthority(s.Name),
		ControlSocket: p.ControlSock(s.Name), VNCSocket: p.VNCSock(s.Name),
		SessionDir: p.SessionDir(s.Name), ShotsDir: p.ShotsDir(s.Name),
		MaxWidth: maxSize.W, MaxHeight: maxSize.H, Session: s,
	}
}

// inContainer reports whether t's desktop runs in the Docker backend's
// container.
func (t Target) inContainer() bool {
	return t.Session.Backend == proto.BackendDocker && t.Session.Docker != nil
}

// toolEnv is the whole environment of a tool: nothing of the caller's
// leaks in, so the caller's own DISPLAY can never be the one driven.
func toolEnv(t Target) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "/"
	}
	xauth := t.XAuthority
	if t.inContainer() {
		xauth = t.Session.Docker.XAuthority
	}
	// A UTF-8 locale: without one xdotool type stops at the first
	// non-ASCII character ("Invalid multi-byte sequence encountered").
	// C.UTF-8 is built into glibc, so it needs no locales package.
	return []string{"PATH=/usr/bin:/bin", "HOME=" + home, "LANG=C.UTF-8", "LC_ALL=C.UTF-8",
		"DISPLAY=" + t.Display, "XAUTHORITY=" + xauth}
}

// toolOpts changes one Tool call through its context, so the run hook
// keeps Tool's signature.
type toolOpts struct {
	// timeout replaces ToolTimeout when positive.
	timeout time.Duration
	// stderr, when set, receives the tool's stderr also on success.
	stderr *string
}

type toolOptsKey struct{}

func withToolOpts(ctx context.Context, o toolOpts) context.Context {
	return context.WithValue(ctx, toolOptsKey{}, o)
}

// TimeoutError is a tool call that ran out of time. Part of its work
// may be done: a type or key call may have typed some of its input.
type TimeoutError struct {
	Tool    string
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("%s: timed out after %v", e.Tool, e.Timeout)
}

// Tool runs the X tool name (a key of Tools) against t's display with
// stdin (nil for none) and returns its stdout: absolute path, an
// environment of only PATH=/usr/bin:/bin, HOME, LANG and LC_ALL
// (C.UTF-8), DISPLAY and XAUTHORITY, ToolTimeout, stdout kept up to
// MaxToolStdout bytes and stderr up to MaxToolStderr. A failure reads
// "<tool>: <stderr>" (or the exec error when stderr is empty); running
// out of time is a *TimeoutError.
func Tool(ctx context.Context, t Target, stdin io.Reader, name string, args ...string) ([]byte, error) {
	prog, ok := Tools[name]
	if !ok {
		return nil, fmt.Errorf("ctl: unknown tool %q", name)
	}
	if err := checkTarget(t); err != nil {
		return nil, err
	}
	o, _ := ctx.Value(toolOptsKey{}).(toolOpts)
	timeout := ToolTimeout
	if o.timeout > 0 {
		timeout = o.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, prog, args...)
	cmd.Env = toolEnv(t)
	cmd.Dir = "/"
	var lc launch.Cmd
	if t.inContainer() {
		// docker exec of the tool in the session's container. The input
		// lock can't travel into the container, and killing docker exec
		// doesn't stop the tool there, so a timeout signals it too.
		var err error
		lc, err = launch.Command(t.Session, append([]string{prog}, args...), toolEnv(t), "/", os.Environ(), launch.Options{Stdin: stdin != nil})
		if err != nil {
			return nil, err
		}
		defer lc.Close()
		cmd = exec.CommandContext(ctx, lc.Path, lc.Args[1:]...)
		cmd.Args, cmd.Env, cmd.ExtraFiles = lc.Args, lc.Env, lc.Files
	}
	cmd.Stdin = stdin
	cmd.WaitDelay = toolWaitDelay
	if l := lockFrom(ctx); l != nil && l.f != nil && !t.inContainer() {
		// The tool holds the input lock too, so a tool that outlives a
		// killed command keeps others from typing over it.
		cmd.ExtraFiles = []*os.File{l.f}
	}
	// The tool dies with the process that started it: a `type` killed
	// with SIGKILL must not leave xdotool typing the rest of its text.
	// PR_SET_PDEATHSIG fires when the forking thread exits, so the tool
	// is started from proc.StartLocked's thread, which never does.
	// (macOS has no such signal; see proc.SetParentDeathSignal.)
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	proc.SetParentDeathSignal(cmd.SysProcAttr, syscall.SIGKILL)
	var out, errb bytes.Buffer
	cmd.Stdout = &limited{w: &out, n: MaxToolStdout}
	cmd.Stderr = &limited{w: &errb, n: MaxToolStderr}
	err := proc.StartLocked(cmd)
	if err == nil {
		err = cmd.Wait()
	}
	if o.stderr != nil {
		*o.stderr = errb.String()
	}
	if err != nil {
		// Killed part way, or failed: it may have left a key or button
		// down, which Unlock releases.
		if l := lockFrom(ctx); l != nil {
			l.dirty = true
		}
		if lc.Signal != nil && ctx.Err() != nil {
			_ = lc.Signal(syscall.SIGKILL)
		}
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return out.Bytes(), &TimeoutError{Tool: name, Timeout: timeout}
		}
		msg := strings.TrimSpace(fence.OneLine(errb.String()))
		if msg == "" {
			msg = err.Error()
		}
		return out.Bytes(), fmt.Errorf("%s: %s", name, msg)
	}
	return out.Bytes(), nil
}

// limited keeps the first n bytes and discards the rest, reporting full
// writes so the child never blocks on a full pipe.
type limited struct {
	w io.Writer
	n int
}

func (l *limited) Write(p []byte) (int, error) {
	if l.n > 0 {
		k := min(len(p), l.n)
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}

// run is how the operations below call a tool; tests replace it.
var run = Tool

func checkTarget(t Target) error {
	if t.Display == "" || t.XAuthority == "" {
		return errors.New("the session has no display")
	}
	return nil
}

// HumanActive asks the session (op info) whether the human used the
// desktop within session.human_idle or an ask is open (InputRefusal).
// ask is the open ask, if any.
func HumanActive(ctx context.Context, t Target) (active bool, ask *proto.Ask, err error) {
	var info proto.InfoReply
	if err := proto.Call(ctx, t.ControlSocket, proto.Request{Op: proto.OpInfo}, &info); err != nil {
		return false, nil, fmt.Errorf("session %s: %w", fence.Safe(t.Name), err)
	}
	return InputRefusal(info) != nil, info.Ask, nil
}

// CheckInput is the human-active gate every input command runs first:
// nil when force is set, else InputRefusal of the session's info.
func CheckInput(ctx context.Context, t Target, force bool) error {
	if force {
		return nil
	}
	var info proto.InfoReply
	if err := proto.Call(ctx, t.ControlSocket, proto.Request{Op: proto.OpInfo}, &info); err != nil {
		return fmt.Errorf("session %s: %w", fence.Safe(t.Name), err)
	}
	return InputRefusal(info)
}

// InputRefusal returns the *proto.ExitError (proto.ExitHumanActive) that
// refuses input to a session in this state, or nil. An open ask counts
// as a person using the desktop: they were asked to do something there.
func InputRefusal(info proto.InfoReply) error {
	if info.Ask != nil {
		return &proto.ExitError{Code: proto.ExitHumanActive, Err: errors.New(proto.AskOpenMessage(AskPreview(info.Ask.Message)))}
	}
	if info.HumanActive {
		return &proto.ExitError{Code: proto.ExitHumanActive, Err: errors.New(proto.HumanActiveMessage)}
	}
	return nil
}

// askPreview is how many characters of an ask's message AskPreview
// keeps.
const askPreview = 80

// AskPreview returns an ask's message for an error message: on one line
// (fence.OneLine, runs of spaces joined), cut to askPreview characters
// with "..." after a cut, and in double quotes.
func AskPreview(m string) string {
	m = strings.Join(strings.Fields(fence.OneLine(m)), " ")
	if r := []rune(m); len(r) > askPreview {
		m = strings.TrimSpace(string(r[:askPreview])) + "..."
	}
	return `"` + m + `"`
}

func itoa(v int) string { return strconv.Itoa(v) }

// Click clicks button (1 left, 2 middle, 3 right; 0 means 1) at x, y:
// `xdotool mousemove X Y click B`, double with --repeat 2 --delay 80.
func Click(ctx context.Context, t Target, x, y, button int, double bool) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	if button == 0 {
		button = 1
	}
	if button < 1 || button > 3 {
		return errors.New("button must be 1, 2 or 3")
	}
	ctx, done, err := holdInput(ctx, t)
	if err != nil {
		return err
	}
	defer done()
	args := []string{"mousemove", itoa(x), itoa(y), "click"}
	if double {
		args = append(args, "--repeat", "2", "--delay", "80")
	}
	_, err = run(ctx, t, nil, "xdotool", append(args, itoa(button))...)
	return err
}

// Move moves the pointer: `xdotool mousemove X Y`.
func Move(ctx context.Context, t Target, x, y int) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	ctx, done, err := holdInput(ctx, t)
	if err != nil {
		return err
	}
	defer done()
	_, err = run(ctx, t, nil, "xdotool", "mousemove", itoa(x), itoa(y))
	return err
}

// Time allowed per typed character and per key combo, on top of
// ToolTimeout. xdotool types about one character per 6.5 ms with
// --delay 12 (more for characters it has to map to a spare keycode), so
// MaxTypeBytes of ASCII takes about 105 s.
const (
	typePerChar = 20 * time.Millisecond
	keyPerCombo = 200 * time.Millisecond
)

// TypeTimeout is how long Type waits for xdotool to type text.
func TypeTimeout(text string) time.Duration {
	return ToolTimeout + time.Duration(utf8.RuneCountInString(text))*typePerChar
}

// KeyTimeout is how long Key waits for xdotool to press n combos.
func KeyTimeout(n int) time.Duration { return ToolTimeout + time.Duration(n)*keyPerCombo }

// CheckTypeText checks text for Type: valid UTF-8 of at most
// MaxTypeBytes, with no NUL (a program argument can't hold one).
func CheckTypeText(text string) error {
	if len(text) > MaxTypeBytes || !utf8.ValidString(text) {
		return fmt.Errorf("text must be valid UTF-8 of at most %d bytes (this is %d)", MaxTypeBytes, len(text))
	}
	if i := strings.IndexByte(text, 0); i >= 0 {
		return fmt.Errorf("text holds a NUL byte (at byte %d), which can't be typed", i)
	}
	return nil
}

// InterruptedError is an input command stopped part way, by a signal
// or (Human) because the human started using the desktop or an ask
// opened (Ask, its message). Done of Total units were sent for certain
// and up to Upto may have been.
type InterruptedError struct {
	What, Unit        string
	Done, Upto, Total int
	Human             bool
	Ask               string
}

func (e *InterruptedError) Error() string {
	if e.Human && e.Ask != "" {
		return fmt.Sprintf("%s stopped because a person was asked %s: the first %d of %d %s were sent, the rest were not; once they have answered, check the window, then send the rest", e.What, AskPreview(e.Ask), e.Done, e.Total, e.Unit)
	}
	if e.Human {
		return fmt.Sprintf("%s stopped because the human started using the desktop: the first %d of %d %s were sent, the rest were not; wait until they are done (or ask them), check the window, then send the rest", e.What, e.Done, e.Total, e.Unit)
	}
	if e.Done == 0 && e.Upto == e.Total {
		return fmt.Sprintf("%s interrupted: some of the %d %s may have been sent already; check the window before trying again", e.What, e.Total, e.Unit)
	}
	if e.Done == e.Upto {
		return fmt.Sprintf("%s interrupted: the first %d of %d %s were sent, the rest were not; check the window before trying again", e.What, e.Done, e.Total, e.Unit)
	}
	return fmt.Sprintf("%s interrupted: the first %d of %d %s were sent and up to %d may have been; check the window before trying again", e.What, e.Done, e.Total, e.Unit, e.Upto)
}

// ExitCode is proto.ExitHumanActive for a Type the human stopped.
func (e *InterruptedError) ExitCode() int {
	if e.Human {
		return proto.ExitHumanActive
	}
	return proto.ExitFailure
}

// NoSpareError is a Type that found no spare keycode for characters the
// keymap lacks. Nothing of the rest of the text was typed.
type NoSpareError struct {
	Done, Total int
}

func (e *NoSpareError) Error() string {
	msg := "no spare keycode to bind the characters the keymap lacks (a human typing non-ASCII text through a viewer can use them up for a while); "
	if e.Done == 0 {
		return msg + "nothing was typed; try again shortly"
	}
	return msg + fmt.Sprintf("the first %d of %d characters were typed, the rest were not; type the rest again shortly", e.Done, e.Total)
}

// typeProgress counts the characters a Type has sent: done for certain,
// upto at most.
type typeProgress struct{ done, upto, total int }

// TypeOptions changes a TypeWith call.
type TypeOptions struct {
	// HumanActive, when set, is asked before every piece of the text
	// after the first (typeChunk characters, and each keymap segment).
	// When it reports the human active, typing stops with an
	// *InterruptedError with Human set, and Ask set to the message of the
	// open ask it returns. An error from it is ignored.
	HumanActive func(context.Context) (bool, *proto.Ask, error)
}

// typeChunk is the most characters one xdotool run types, so a long
// Type checks between runs whether the human started typing too (about
// 1.3 s of ASCII). A variable for tests.
var typeChunk = 200

// humanStop stops typeText when TypeOptions.HumanActive says so. ask is
// the open ask's message, if one refused the input.
type humanStop struct{ ask string }

func (humanStop) Error() string { return "the human started using the desktop" }

// Type is TypeWith without options.
func Type(ctx context.Context, t Target, text string) error {
	return TypeWith(ctx, t, text, TypeOptions{})
}

// TypeWith types text into the focused window: `xdotool type --delay 12
// -- TEXT`, valid UTF-8 of at most MaxTypeBytes, typeChunk characters
// per xdotool run with TypeTimeout for each, holding the input lock. A
// timeout or an interruption says how much of the text may have been
// typed. Characters the keymap lacks are bound to spare keycodes while
// they are typed (see keymap.go), so a slow client can't miss them;
// without a spare keycode it fails with a *NoSpareError rather than
// drop them.
func TypeWith(ctx context.Context, t Target, text string, o TypeOptions) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	if err := CheckTypeText(text); err != nil {
		return err
	}
	if text == "" {
		return nil
	}
	ctx, done, err := holdInput(ctx, t)
	if err != nil {
		return err
	}
	defer done()
	p := typeProgress{total: utf8.RuneCountInString(text)}
	err = typeText(ctx, t, text, &p, o)
	var te *TimeoutError
	var hs humanStop
	switch {
	case err == nil:
		return nil
	case errors.As(err, &hs):
		return &InterruptedError{What: "type", Unit: "characters", Done: p.done, Upto: p.done, Total: p.total, Human: true, Ask: hs.ask}
	case errors.As(err, &te):
		if p.done == 0 && p.upto == p.total {
			return fmt.Errorf("%w; some of the %d characters may have been typed already, so check the window before typing again", err, p.total)
		}
		return fmt.Errorf("%w; the first %d of %d characters were typed and up to %d may have been, so check the window before typing again", err, p.done, p.total, p.upto)
	case ctx.Err() != nil:
		return &InterruptedError{What: "type", Unit: "characters", Done: p.done, Upto: p.upto, Total: p.total}
	}
	return err
}

// chunks splits s into pieces of about n runes. A piece never ends
// just before a rune that belongs to the one before it (a combining
// mark, a variation selector, a zero width joiner or the rune after
// one, an emoji modifier or tag, the second of a pair of regional
// indicators), so a type stopped between pieces never leaves half a
// character on the desktop. A piece is then a few runes longer than n,
// but never longer than maxChunk runes: a run of thousands of combining
// marks is cut there anyway, so each piece still gets its own check for
// human input.
func chunks(s string, n int) []string {
	var out []string
	for s != "" {
		i, k := 0, 0
		var last rune
		ri := 0 // regional indicators in a row at the end of the piece
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if k >= n && !joins(last, r, ri) || k >= maxChunk {
				break
			}
			if isRegional(r) {
				ri++
			} else {
				ri = 0
			}
			i += size
			k++
			last = r
		}
		out = append(out, s[:i])
		s = s[i:]
	}
	return out
}

// joins reports whether r belongs to the character that prev (with ri
// regional indicators in a row ending at prev) is part of.
func joins(prev, r rune, ri int) bool {
	switch {
	case prev == 0x200d: // the rune after a zero width joiner
		return true
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Mc):
		return true
	case r == 0x200d, r >= 0xfe00 && r <= 0xfe0f, r >= 0xe0100 && r <= 0xe01ef: // ZWJ, variation selectors
		return true
	case r >= 0x1f3fb && r <= 0x1f3ff, r >= 0xe0020 && r <= 0xe007f: // emoji modifiers, tags
		return true
	case isRegional(r) && ri%2 == 1:
		return true
	}
	return false
}

func isRegional(r rune) bool { return r >= 0x1f1e6 && r <= 0x1f1ff }

// maxChunk is the most runes chunks puts in one piece.
const maxChunk = 400

// Waiting for a spare keycode: how long, and how often to look.
var (
	spareWait = 3 * time.Second
	sparePoll = 250 * time.Millisecond
)

// typeText runs xdotool type for text, typeChunk characters at a time,
// asking o.HumanActive before each run but the first. When text has
// characters the keymap lacks, it binds them first, in segments when
// there are more than spare keycodes, and clears them typeSettle after
// each segment. (Bindings a killed Type left behind were cleared when
// the lock was taken.)
func typeText(ctx context.Context, t Target, text string, p *typeProgress, o TypeOptions) error {
	first := true
	xdo := func(s string) error {
		for _, c := range chunks(s, typeChunk) {
			if !first && o.HumanActive != nil {
				if active, ask, err := o.HumanActive(ctx); err == nil && active {
					hs := humanStop{}
					if ask != nil {
						hs.ask = ask.Message
					}
					return hs
				}
			}
			first = false
			p.upto = p.done + utf8.RuneCountInString(c)
			_, err := run(withToolOpts(ctx, toolOpts{timeout: TypeTimeout(c)}), t, nil, "xdotool", "type", "--delay", "12", "--", c)
			if err != nil {
				return err
			}
			p.done = p.upto
		}
		return nil
	}
	if !needsKeymap(text) {
		return xdo(text)
	}
	km, err := openKeymap(ctx, t)
	if err != nil {
		return fmt.Errorf("reading the keymap for type: %w", err)
	}
	defer km.Close()
	l := lockFrom(ctx)
	if missing(text, km) > 0 && km.spare() == 0 {
		if err := waitSpare(ctx, km, 1); err != nil {
			return &NoSpareError{Total: p.total}
		}
	}
	segs, binds := typeSegments(text, km)
	for i, seg := range segs {
		if i > 0 && len(binds[i]) > 0 {
			// Someone (Xvnc for a viewer) may have bound keycodes since.
			if err := waitSpare(ctx, km, len(binds[i])); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return &NoSpareError{Done: p.done, Total: p.total}
			}
		}
		kcs, err := km.bind(ctx, binds[i], l.writeBound)
		if err != nil {
			return fmt.Errorf("binding keys for type: %w", err)
		}
		err = xdo(seg)
		if len(kcs) > 0 {
			select {
			case <-time.After(typeSettle):
			case <-ctx.Done():
			}
		}
		uerr := km.unbind(context.WithoutCancel(ctx), kcs)
		if uerr == nil && len(kcs) > 0 {
			uerr = l.writeBound(nil)
		}
		if err == nil && uerr != nil {
			err = fmt.Errorf("clearing keys bound for type: %w", uerr)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// waitSpare reloads km until it has n spare keycodes, for up to
// spareWait.
func waitSpare(ctx context.Context, km keymapper, n int) error {
	deadline := time.Now().Add(spareWait)
	for {
		if err := km.reload(ctx); err != nil {
			return err
		}
		if km.spare() >= n {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d spare keycodes, %d needed", km.spare(), n)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(sparePoll):
		}
	}
}

// CheckKeys checks key combos for Key: 1 to MaxKeys, none empty,
// starting with "-", longer than 64 bytes or holding control characters.
func CheckKeys(keys []string) error {
	if len(keys) == 0 || len(keys) > MaxKeys {
		return fmt.Errorf("give 1 to %d keys", MaxKeys)
	}
	for _, k := range keys {
		if k == "" || strings.HasPrefix(k, "-") || len(k) > maxKeyBytes || fence.HasControl(k) {
			return fmt.Errorf("bad key %q: a combo is a non-empty xdotool key name such as ctrl+l, at most %d bytes, not starting with -", fence.OneLine(k), maxKeyBytes)
		}
	}
	return nil
}

// Key presses 1 to MaxKeys combos in xdotool syntax (CheckKeys): `xdotool
// key --delay 40 -- COMBO...`, with KeyTimeout. xdotool skips a key name
// it doesn't know with a warning and exits 0; Key turns that warning into
// an error naming the keys (the other combos were pressed).
func Key(ctx context.Context, t Target, keys []string) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	if err := CheckKeys(keys); err != nil {
		return err
	}
	ctx, done, err := holdInput(ctx, t)
	if err != nil {
		return err
	}
	defer done()
	var stderr string
	_, err = run(withToolOpts(ctx, toolOpts{timeout: KeyTimeout(len(keys)), stderr: &stderr}), t, nil,
		"xdotool", append([]string{"key", "--delay", "40", "--"}, keys...)...)
	if _, ok := errors.AsType[*TimeoutError](err); ok {
		return fmt.Errorf("%w; some of the %d combos may have been pressed already", err, len(keys))
	}
	if err != nil && ctx.Err() != nil {
		return &InterruptedError{What: "key", Unit: "combos", Upto: len(keys), Total: len(keys)}
	}
	if err != nil {
		return err
	}
	if bad := unknownKeys(stderr); len(bad) > 0 {
		return fmt.Errorf("xdotool doesn't know the key name %s, so it skipped it and pressed the rest; key names are X keysyms such as Return, ctrl+l, Page_Down", strings.Join(bad, ", "))
	}
	return nil
}

// unknownKeys returns the names in xdotool's "(symbol) No such key name
// 'NAME'. Ignoring it." warnings, quoted, each once.
func unknownKeys(stderr string) []string {
	var bad []string
	for line := range strings.SplitSeq(stderr, "\n") {
		_, rest, ok := strings.Cut(line, "No such key name '")
		if !ok {
			continue
		}
		name, _, ok := strings.Cut(rest, "'. Ignoring it")
		if !ok {
			name = rest
		}
		// xdotool warns once for the press and once for the release.
		if q := strconv.Quote(fence.OneLine(name)); !slices.Contains(bad, q) {
			bad = append(bad, q)
		}
	}
	return bad
}

// Scroll scrolls at x, y by dy steps down (negative up) and dx right
// (negative left), each capped at MaxScroll.
func Scroll(ctx context.Context, t Target, x, y, dx, dy int) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	args := []string{"mousemove", itoa(x), itoa(y)}
	step := func(n int, neg, pos string) {
		if n == 0 {
			return
		}
		b := pos
		if n < 0 {
			b, n = neg, -n
		}
		args = append(args, "click", "--repeat", itoa(min(n, MaxScroll)), "--delay", "20", b)
	}
	step(dy, "4", "5")
	step(dx, "6", "7")
	ctx, done, err := holdInput(ctx, t)
	if err != nil {
		return err
	}
	defer done()
	_, err = run(ctx, t, nil, "xdotool", args...)
	return err
}

// Focus raises and focuses a window: `wmctrl -i -a ID`. The id must pass
// proto.ValidWindowID. An id that isn't in the root window's
// _NET_CLIENT_LIST (or that wmctrl reports as BadWindow) is a
// *proto.RemoteError with Code proto.CodeNoWindow and the message "no
// window with id ID", which the session's focus op passes on unchanged.
func Focus(ctx context.Context, t Target, id string) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	if !proto.ValidWindowID(id) {
		return fmt.Errorf("bad window id %q (agent-display windows lists them)", fence.OneLine(id))
	}
	v, _ := parseWindowID(id)
	noWindow := &proto.RemoteError{Code: proto.CodeNoWindow, Message: "no window with id " + id}
	if list, err := clientList(ctx, t); err == nil && !slices.Contains(list, normID(v)) {
		return noWindow
	}
	_, err := run(ctx, t, nil, "wmctrl", "-i", "-a", id)
	if err != nil && strings.Contains(err.Error(), "BadWindow") {
		return noWindow
	}
	return err
}

// parseWindowID reads an id that passed proto.ValidWindowID.
func parseWindowID(id string) (uint64, bool) {
	if v, ok := parseHexID(id); ok {
		return v, true
	}
	v, err := strconv.ParseUint(id, 10, 64)
	return v, err == nil
}
