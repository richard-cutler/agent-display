package cli

// The control commands. Each resolves its session with a.target, runs
// ctl.CheckInput first if it sends input, calls package ctl, and prints
// with ctl's Format functions. Program-written text is fenced unless
// --raw.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/ctl"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/session"
)

// desktopSize is a session's desktop size in pixels; 0 when unknown.
type desktopSize struct{ W, H int }

// controlTarget resolves the session a control command drives and its
// desktop size; tests replace it to skip the session lookup.
var controlTarget = func(a *app, name string) (ctl.Target, desktopSize, error) {
	t, s, err := a.target(name)
	return t, desktopSize{s.Width, s.Height}, err
}

// inputTarget is controlTarget, then the session's input lock (held
// until the returned release is called, also by the ctl calls made with
// a.ctx, which it replaces), then check (if not nil) with the live
// desktop size from the session's info op, then the human-active gate.
// release is never nil. lock names the command and how long it expects
// to hold the lock, for others waiting; a `type` also waits longer for
// the lock (ctl.InputLockWait) than other commands.
func inputTarget(a *app, name string, force bool, check func(desktopSize) error, lock ctl.LockOptions) (ctl.Target, func(), error) {
	nop := func() {}
	t, size, err := controlTarget(a, name)
	if err != nil {
		return t, nop, err
	}
	lock.Waiting = func(h ctl.Holder) {
		fmt.Fprintf(a.stderr, "agent-display: waiting for %s to finish its input on session %s\n", h, t.Name)
	}
	l, err := ctl.LockInputWith(a.ctx, t, lock)
	if err != nil {
		return t, nop, err
	}
	a.ctx = ctl.WithInputLock(a.ctx, l)
	if err := checkInput(a, t, size, force, check); err != nil {
		l.Unlock()
		return t, nop, err
	}
	return t, l.Unlock, nil
}

// lockFor is the lock record of a command that runs tool calls for up to
// expect (0: the default, two ToolTimeouts).
func lockFor(cmd string, expect time.Duration) ctl.LockOptions {
	if expect <= 0 {
		expect = 2 * ctl.ToolTimeout
	}
	return ctl.LockOptions{Command: cmd, Expect: expect}
}

// checkInput asks the session for its live size and whether the human
// is active, then runs check and the human-active gate. With force and
// no check it asks nothing; with force, a failed info call falls back
// to size from session.json.
func checkInput(a *app, t ctl.Target, size desktopSize, force bool, check func(desktopSize) error) error {
	if force && check == nil {
		return nil
	}
	var info proto.InfoReply
	err := proto.Call(a.ctx, t.ControlSocket, proto.Request{Op: proto.OpInfo}, &info)
	if err != nil && !force {
		return fmt.Errorf("session %s: %w", t.Name, err)
	}
	if err == nil && info.Width > 0 && info.Height > 0 {
		size = desktopSize{info.Width, info.Height}
	}
	if check != nil {
		if err := check(size); err != nil {
			return err
		}
	}
	if !force {
		return ctl.InputRefusal(info)
	}
	return nil
}

// onDesktop checks that x, y is a pixel of the desktop: a usage error
// otherwise, since xdotool would clamp it to the edge without a word.
func onDesktop(f *flagSet, x, y int) func(desktopSize) error {
	return func(d desktopSize) error {
		if x < 0 || y < 0 || (d.W > 0 && x >= d.W) || (d.H > 0 && y >= d.H) {
			if d.W > 0 && d.H > 0 {
				return usageErrorf("%s: %d,%d is off the %dx%d desktop; X must be 0 to %d and Y 0 to %d", f.Name(), x, y, d.W, d.H, d.W-1, d.H-1)
			}
			return usageErrorf("%s: X and Y must not be negative", f.Name())
		}
		return nil
	}
}

// writeJSON prints v as one JSON line. HTML escaping is off so fence
// markers read as written.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// coords parses the X and Y positional arguments.
func coords(f *flagSet, pos []string) (int, int, error) {
	x, err1 := strconv.Atoi(pos[0])
	y, err2 := strconv.Atoi(pos[1])
	if err1 != nil || err2 != nil {
		return 0, 0, usageErrorf("%s: X and Y must be integers (usage: agent-display %s %s)", f.Name(), f.Name(), f.usage)
	}
	return x, y, nil
}

// textArg returns s, or stdin when s is "-", refusing more than max
// bytes from stdin.
func textArg(a *app, s string, max int, verb string) (string, error) {
	if s != "-" {
		return s, nil
	}
	if a.stdin == nil {
		return "", nil
	}
	b, err := io.ReadAll(io.LimitReader(a.stdin, int64(max)+1))
	if err != nil {
		return "", fmt.Errorf("reading stdin: %w", err)
	}
	if len(b) > max {
		return "", usageErrorf("stdin holds over %d bytes, the limit; nothing was %s, so send the text in parts of at most %d bytes", max, verb, max)
	}
	text := string(b)
	a.stdinText = &text
	return text, nil
}

// cmdShot is `shot [-o FILE] [--max-width N] [--json] [-s NAME]`; it
// prints ctl.FormatShot (or ShotResult as JSON).
func cmdShot(a *app, args []string) error {
	f := a.flags("shot", "[-o FILE] [--max-width N] [--json] [-s NAME]")
	var name, out string
	var maxWidth int
	var asJSON bool
	f.session(&name)
	f.StringVar(&out, "o", "", "write the PNG to `FILE`")
	f.IntVar(&maxWidth, "max-width", 0, "scale down to at most `N` pixels wide and print the scale")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	if maxWidth < 0 {
		return usageErrorf("shot: --max-width must not be negative")
	}
	if out == "-" {
		return usageErrorf("shot: -o - is not supported; give a file name such as shot.png (agents read the PNG from a file)")
	}
	if out != "" {
		if fi, err := os.Stat(out); err == nil && fi.IsDir() {
			return usageErrorf("shot: -o %s is a directory; give a file name such as %s", out, filepath.Join(out, "shot.png"))
		} else if err == nil && !fi.Mode().IsRegular() {
			return usageErrorf("shot: -o %s is not a regular file; shot writes the PNG by renaming a new file into place, so give a regular file name such as shot.png", out)
		}
		if dir := filepath.Dir(out); dir != "." {
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				return usageErrorf("shot: -o %s: the directory %s doesn't exist", out, dir)
			}
		}
	}
	t, _, err := controlTarget(a, name)
	if err != nil {
		return err
	}
	r, err := ctl.Shot(a.ctx, t, ctl.ShotOptions{Output: out, MaxWidth: maxWidth})
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(a.stdout, r)
	}
	_, err = fmt.Fprintln(a.stdout, ctl.FormatShot(r))
	return err
}

// cmdClick is `click X Y [--button 1|2|3] [--double] [--force] [-s NAME]`.
func cmdClick(a *app, args []string) error {
	f := a.flags("click", "X Y [--button 1|2|3] [--double] [--force] [-s NAME]")
	var name string
	var button int
	var double, force bool
	f.session(&name)
	f.IntVar(&button, "button", 1, "mouse button: 1 left, 2 middle, 3 right")
	f.BoolVar(&double, "double", false, "double click")
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 2, 2); err != nil {
		return err
	}
	x, y, err := coords(f, pos)
	if err != nil {
		return err
	}
	if button < 1 || button > 3 {
		return usageErrorf("click: --button must be 1, 2 or 3")
	}
	t, release, err := inputTarget(a, name, force, onDesktop(f, x, y), lockFor("click", 0))
	defer release()
	if err != nil {
		return err
	}
	return ctl.Click(a.ctx, t, x, y, button, double)
}

// cmdMove is `move X Y [--force] [-s NAME]`.
func cmdMove(a *app, args []string) error {
	f := a.flags("move", "X Y [--force] [-s NAME]")
	var name string
	var force bool
	f.session(&name)
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 2, 2); err != nil {
		return err
	}
	x, y, err := coords(f, pos)
	if err != nil {
		return err
	}
	t, release, err := inputTarget(a, name, force, onDesktop(f, x, y), lockFor("move", 0))
	defer release()
	if err != nil {
		return err
	}
	return ctl.Move(a.ctx, t, x, y)
}

// cmdType is `type TEXT [--secret] [--force] [-s NAME]`; TEXT "-" reads
// stdin (at most ctl.MaxTypeBytes). --secret only changes what the
// action log records (typeLogArgs).
func cmdType(a *app, args []string) error {
	f := a.flags("type", "TEXT|- [--secret] [--force] [-s NAME]")
	f.note = fmt.Sprintf("TEXT (or standard input with -) is at most %d KiB of UTF-8; progress messages count characters as Unicode code points.", ctl.MaxTypeBytes>>10)
	var name string
	var force, secret bool
	f.session(&name)
	f.force(&force)
	f.BoolVar(&secret, "secret", false, "keep the text out of the session's action log, which then records only its length")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 1, 1); err != nil {
		return err
	}
	text, err := textArg(a, pos[0], ctl.MaxTypeBytes, "typed")
	if err != nil {
		return err
	}
	if err := ctl.CheckTypeText(text); err != nil {
		if len(text) > ctl.MaxTypeBytes {
			return usageErrorf("type: %v; nothing was typed, so send the text in parts", err)
		}
		return usageErrorf("type: %v", err)
	}
	// Text the keymap lacks types at about 25 characters a second (a
	// keycode wait and a settle per segment), so allow 60 ms a
	// character, which waiters use to tell a slow type from a hung one.
	lock := lockFor("type", ctl.ToolTimeout+time.Duration(utf8.RuneCountInString(text))*60*time.Millisecond+time.Minute)
	lock.Wait = ctl.InputLockWait
	t, release, err := inputTarget(a, name, force, nil, lock)
	defer release()
	if err != nil {
		return err
	}
	var o ctl.TypeOptions
	if !force {
		// Stop when the human starts typing or clicking (or focuses a
		// window from the dashboard), or an ask opens, part way through a
		// long text.
		o.HumanActive = func(ctx context.Context) (bool, *proto.Ask, error) { return ctl.HumanActive(ctx, t) }
	}
	return ctl.TypeWith(a.ctx, t, text, o)
}

// cmdKey is `key COMBO... [--force] [-s NAME]`.
func cmdKey(a *app, args []string) error {
	f := a.flags("key", "COMBO... [--force] [-s NAME]")
	var name string
	var force bool
	f.session(&name)
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 1, ctl.MaxKeys); err != nil {
		return err
	}
	if err := ctl.CheckKeys(pos); err != nil {
		return usageErrorf("key: %v", err)
	}
	t, release, err := inputTarget(a, name, force, nil, lockFor("key", ctl.KeyTimeout(len(pos))+ctl.ToolTimeout))
	defer release()
	if err != nil {
		return err
	}
	return ctl.Key(a.ctx, t, pos)
}

// cmdScroll is `scroll X Y [--dy N] [--dx N] [--force] [-s NAME]`.
func cmdScroll(a *app, args []string) error {
	f := a.flags("scroll", "X Y [--dy N] [--dx N] [--force] [-s NAME]")
	var name string
	var dx, dy int
	var force bool
	f.session(&name)
	f.IntVar(&dy, "dy", 0, "steps down (negative: up)")
	f.IntVar(&dx, "dx", 0, "steps right (negative: left)")
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 2, 2); err != nil {
		return err
	}
	x, y, err := coords(f, pos)
	if err != nil {
		return err
	}
	if dx == 0 && dy == 0 {
		return usageErrorf("scroll: give --dy N or --dx N (usage: agent-display scroll %s)", f.usage)
	}
	if dx < -ctl.MaxScroll || dx > ctl.MaxScroll || dy < -ctl.MaxScroll || dy > ctl.MaxScroll {
		return usageErrorf("scroll: --dy and --dx must be from -%d to %d steps", ctl.MaxScroll, ctl.MaxScroll)
	}
	t, release, err := inputTarget(a, name, force, onDesktop(f, x, y), lockFor("scroll", 0))
	defer release()
	if err != nil {
		return err
	}
	return ctl.Scroll(a.ctx, t, x, y, dx, dy)
}

// cmdWindows is `windows [--json] [--raw] [-s NAME]`.
func cmdWindows(a *app, args []string) error {
	f := a.flags("windows", "[--json] [--raw] [-s NAME]")
	var name string
	var asJSON, raw bool
	f.session(&name)
	f.BoolVar(&asJSON, "json", false, "print JSON")
	f.BoolVar(&raw, "raw", false, "print titles and classes without a fence")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	t, _, err := controlTarget(a, name)
	if err != nil {
		return err
	}
	ws, err := ctl.Windows(a.ctx, t)
	if err != nil {
		return err
	}
	if asJSON {
		return writeJSON(a.stdout, proto.WindowsReply{Windows: ctl.WindowsJSON(ws, raw)})
	}
	_, err = fmt.Fprintln(a.stdout, ctl.FormatWindows(ws, raw))
	return err
}

// cmdFocus is `focus ID [--force] [-s NAME]`. It runs ctl.Focus in the
// CLI process; the session's focus op is for the dashboard.
func cmdFocus(a *app, args []string) error {
	f := a.flags("focus", "ID [--force] [-s NAME]")
	var name string
	var force bool
	f.session(&name)
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 1, 1); err != nil {
		return err
	}
	if !proto.ValidWindowID(pos[0]) {
		return usageErrorf("focus: bad window id %q (agent-display windows lists them)", pos[0])
	}
	t, release, err := inputTarget(a, name, force, nil, lockFor("focus", 0))
	defer release()
	if err != nil {
		return err
	}
	err = ctl.Focus(a.ctx, t, pos[0])
	var re *proto.RemoteError
	if errors.As(err, &re) && re.Code == proto.CodeNoWindow {
		return fmt.Errorf("%s; agent-display windows lists the current ones", re.Message)
	}
	return err
}

// cmdClip is `clip [--raw] [-s NAME]` (read, fenced) or
// `clip --set TEXT|- [--force] [-s NAME]` (set through the session).
//
// Reading prints the fenced text and a newline; with --raw it prints the
// clipboard's bytes exactly, with no newline added.
func cmdClip(a *app, args []string) error {
	f := a.flags("clip", "[--set TEXT|-] [--raw] [--force] [-s NAME]")
	var name string
	var set setString
	var raw, force bool
	f.session(&name)
	f.Var(&set, "set", "set the clipboard to `TEXT` (- reads stdin)")
	f.BoolVar(&raw, "raw", false, "print the text without a fence")
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	if set.set {
		text, err := textArg(a, set.value, proto.MaxClipText, "copied")
		if err != nil {
			return err
		}
		if len(text) > proto.MaxClipText || !utf8.ValidString(text) {
			return usageErrorf("clip: --set text must be valid UTF-8 of at most %d bytes (this is %d)", proto.MaxClipText, len(text))
		}
		t, _, err := controlTarget(a, name)
		if err != nil {
			return err
		}
		if err := ctl.CheckInput(a.ctx, t, force); err != nil {
			return err
		}
		return ctl.ClipboardSet(a.ctx, t, text)
	}
	t, _, err := controlTarget(a, name)
	if err != nil {
		return err
	}
	text, err := ctl.ClipboardGet(a.ctx, t)
	if err != nil {
		return err
	}
	if raw {
		_, err = io.WriteString(a.stdout, text)
		return err
	}
	_, err = fmt.Fprintln(a.stdout, ctl.FormatClipboard(text, false))
	return err
}

// setString is a string flag that records whether it was given, so
// `clip --set ""` (clear) differs from `clip`.
type setString struct {
	value string
	set   bool
}

func (s *setString) String() string     { return s.value }
func (s *setString) Set(v string) error { s.value, s.set = v, true; return nil }

// cmdResize is `resize WxH [--force] [-s NAME]`: set the desktop size
// through the session's resize op. The size must be from
// session.MinWidth x session.MinHeight to session.max_size. It holds
// the input lock, so it never lands between another command's move and
// click, and refuses while the human is active, since it changes what
// they see.
func cmdResize(a *app, args []string) error {
	f := a.flags("resize", "WxH [--force] [-s NAME]")
	var name string
	var force bool
	f.session(&name)
	f.force(&force)
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 1, 1); err != nil {
		return err
	}
	c, err := a.config()
	if err != nil {
		return err
	}
	size, err := parseDesktopSize(pos[0], c.Session.MaxSize)
	if err != nil {
		return usageErrorf("resize: %v", err)
	}
	t, release, err := inputTarget(a, name, force, nil, lockFor("resize", 0))
	defer release()
	if err != nil {
		return err
	}
	err = proto.Call(a.ctx, t.ControlSocket, proto.Request{Op: proto.OpResize, Width: size.W, Height: size.H}, &proto.Empty{})
	var re *proto.RemoteError
	if errors.As(err, &re) && re.Code == proto.CodeBadRequest {
		return usageErrorf("resize: %s", re.Message)
	}
	if err != nil {
		return fmt.Errorf("resize: session %s: %w", t.Name, err)
	}
	return nil
}

// parseDesktopSize parses a desktop size "WxH" from
// session.MinWidth x session.MinHeight to max.
func parseDesktopSize(v string, max config.Size) (config.Size, error) {
	s, err := config.ParseSize(v)
	if err == nil && (s.W < session.MinWidth || s.H < session.MinHeight || !s.Fits(max)) {
		err = errors.New("out of range")
	}
	if err != nil {
		return config.Size{}, fmt.Errorf("size %q must be WxH from %dx%d to %s (session.max_size)", v, session.MinWidth, session.MinHeight, max)
	}
	return s, nil
}
