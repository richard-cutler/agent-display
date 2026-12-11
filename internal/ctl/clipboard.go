package ctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/launch"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// clipPoll is how often ClipboardServe checks that the text arrived.
const clipPoll = 100 * time.Millisecond

func checkClipText(text string) error {
	if len(text) > proto.MaxClipText || !utf8.ValidString(text) {
		return fmt.Errorf("text must be valid UTF-8 of at most %d bytes", proto.MaxClipText)
	}
	return nil
}

// ClipReadTimeout bounds `xclip -o`. A normal read of 1 MiB takes well
// under a second; a selection of 1 MiB or more set by a program on the
// desktop is served with INCR, which Xvnc doesn't follow while a viewer
// is connected, and then nobody else gets an answer. A variable for tests.
var ClipReadTimeout = 5 * time.Second

// ClipboardGet reads the CLIPBOARD selection: `xclip -selection
// clipboard -o`. An empty selection ("not available") is "".
func ClipboardGet(ctx context.Context, t Target) (string, error) {
	if err := checkTarget(t); err != nil {
		return "", err
	}
	out, err := run(withToolOpts(ctx, toolOpts{timeout: ClipReadTimeout}), t, nil, "xclip", "-selection", "clipboard", "-o")
	if _, ok := errors.AsType[*TimeoutError](err); ok {
		return "", fmt.Errorf("the program that owns the clipboard didn't answer within %v (a selection of 1 MiB or more can't be read while a viewer is connected; copy less, or close the viewer)", ClipReadTimeout)
	}
	if err != nil {
		// xclip fails on an empty clipboard, or on one that holds no
		// text: "Error: target STRING not available".
		if strings.Contains(err.Error(), "not available") {
			return "", nil
		}
		return "", err
	}
	if len(out) > proto.MaxClipText {
		return "", fmt.Errorf("the clipboard holds over %d bytes", proto.MaxClipText)
	}
	return string(out), nil
}

// ClipboardSet asks the session to set the clipboard (op clip_set), so
// the xclip process that keeps serving the selection lives in the
// session's tree, not the CLI's.
func ClipboardSet(ctx context.Context, t Target, text string) error {
	if err := checkClipText(text); err != nil {
		return err
	}
	if err := proto.Call(ctx, t.ControlSocket, proto.Request{Op: proto.OpClipSet, Text: text}, nil); err != nil {
		if _, ok := errors.AsType[*proto.RemoteError](err); ok {
			return err
		}
		return fmt.Errorf("session %s: %w", fence.Safe(t.Name), err)
	}
	return nil
}

// ClipboardServe sets the clipboard from inside the session process: it
// writes text to a clip-* file in t.SessionDir, runs `xclip -selection
// clipboard -i FILE` as a child of the calling process (xclip forks a
// child that serves the selection; the parent exits once it has read the
// file), removes the file, then polls ClipboardGet until it returns text
// or proto.ClipSetTimeout passes. The session's clip_set handler calls
// it.
//
// xclip's serving child keeps the stdout and stderr it inherited open
// until another program takes the selection, so xclip does not run
// through Tool, whose output pipes would never reach EOF: stdout is
// /dev/null and stderr a second temporary file, read once the parent
// exits.
func ClipboardServe(ctx context.Context, t Target, text string) error {
	if err := checkTarget(t); err != nil {
		return err
	}
	if err := checkClipText(text); err != nil {
		return err
	}
	if t.inContainer() {
		if err := clipSetInContainer(ctx, t, text); err != nil {
			return err
		}
		return waitClipboard(ctx, t, text)
	}
	if t.SessionDir == "" {
		return errors.New("the session has no directory for the clipboard file")
	}
	in, err := os.CreateTemp(t.SessionDir, "clip-*")
	if err != nil {
		return err
	}
	defer os.Remove(in.Name())
	_, werr := in.WriteString(text)
	if cerr := in.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	errf, err := os.CreateTemp(t.SessionDir, "clip-err-*")
	if err != nil {
		return err
	}
	os.Remove(errf.Name())
	defer errf.Close()

	rctx, cancel := context.WithTimeout(ctx, ToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, Tools["xclip"], "-selection", "clipboard", "-i", in.Name())
	cmd.Env = toolEnv(t)
	cmd.Dir = "/"
	cmd.Stderr = errf
	if err := cmd.Run(); err != nil {
		b := make([]byte, MaxToolStderr)
		n, _ := errf.ReadAt(b, 0)
		msg := strings.TrimSpace(fence.OneLine(string(b[:n])))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("xclip: %s", msg)
	}
	os.Remove(in.Name())
	return waitClipboard(ctx, t, text)
}

// clipSetInContainer runs `helper clip-set` in a Docker session's
// container with text on its stdin.
func clipSetInContainer(ctx context.Context, t Target, text string) error {
	lc, err := launch.Helper(t.Session, []string{"clip-set", "--key", t.Session.Docker.Key}, os.Environ(), launch.Options{Stdin: true})
	if err != nil {
		return err
	}
	rctx, cancel := context.WithTimeout(ctx, ToolTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, lc.Path, lc.Args[1:]...)
	cmd.Args, cmd.Env = lc.Args, lc.Env
	cmd.Stdin = strings.NewReader(text)
	var errb bytes.Buffer
	cmd.Stderr = &limited{w: &errb, n: MaxToolStderr}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(fence.OneLine(strings.TrimPrefix(strings.TrimSpace(errb.String()), "agent-display helper: ")))
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return nil
}

// waitClipboard polls ClipboardGet until it returns text or
// proto.ClipSetTimeout passes.
func waitClipboard(ctx context.Context, t Target, text string) error {
	deadline := time.Now().Add(proto.ClipSetTimeout)
	for {
		got, err := ClipboardGet(ctx, t)
		if err == nil && got == text {
			return nil
		}
		if !time.Now().Before(deadline) {
			if err != nil {
				return fmt.Errorf("the clipboard did not take the text: %w", err)
			}
			return errors.New("the clipboard did not take the text")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(clipPoll):
		}
	}
}
