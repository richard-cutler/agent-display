package cli

// open-url as xdg-settings and xdg-mime: queries of the user's default
// applications are answered, changes are refused.

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// The shims for the tools that read and change the default applications.
const (
	asXDGSettings = "xdg-settings"
	asXDGMime     = "xdg-mime"
)

func refuseDefaults(as, sub string) error {
	return &proto.ExitError{Code: exitOpenRefused, Err: fmt.Errorf("%s %s: the agent-display session does not let programs change the user's default applications; nothing was changed", as, sub)}
}

// defaultsTool runs xdg-settings or xdg-mime for a program on the
// session: subcommands that change the user's default applications
// (which live in the user's real ~/.config/mimeapps.list, shared with
// the real desktop) are refused, everything else runs the real tool.
func defaultsTool(a *app, as string, args []string) error {
	changing := []string{"set"}
	if as == asXDGMime {
		changing = []string{"default", "install", "uninstall"}
	}
	// Both tools take the subcommand as their first argument.
	if len(args) > 0 && slices.Contains(changing, args[0]) {
		return refuseDefaults(as, args[0])
	}
	if as == asXDGMime && len(args) == 3 && args[0] == "query" && args[1] == "default" {
		return mimeDefault(a, args)
	}
	return execReal(a, as, args)
}

// mimeDefault answers `xdg-mime query default TYPE` so that no copy of
// xdg-open on the session finds the user's real desktop file through
// the answer. It asks the real xdg-mime. No answer stays no answer. A
// handler that is a browser, or whose real desktop file can't be found
// or read, is answered with sessenv.OpenDesktopID, whose Exec is the
// xdg-open shim. For any other handler open-url makes sure the session's
// shim data directory, first in XDG_DATA_DIRS, holds a shadow of it whose
// Exec hands the files to `open-url --as handler`, and answers the
// shadow's alias id (sessenv.ShadowAlias). When the shadow can't be
// written, the answer is OpenDesktopID. An alias from a nested session's
// xdg-mime fails ValidHandlerID and is answered with OpenDesktopID too.
func mimeDefault(a *app, args []string) error {
	bin, err := lookReal(asXDGMime, a.getenv("PATH"))
	if err != nil {
		return &proto.ExitError{Code: proto.ExitNotFound, Err: fmt.Errorf("%s: %w", asXDGMime, err)}
	}
	cmd := exec.CommandContext(a.ctx, bin, args...)
	cmd.Env, cmd.Stderr = sessenv.PinDesktop(a.environ), a.stderr
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			return &proto.ExitError{Code: ee.ExitCode()}
		}
		return &proto.ExitError{Code: proto.ExitNotExecutable, Err: fmt.Errorf("%s: %w", asXDGMime, err)}
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		return nil
	}
	_, err = fmt.Fprintln(a.stdout, mimeAnswer(a, id))
	return err
}

// mimeAnswer is the id mimeDefault prints for the real answer id.
func mimeAnswer(a *app, id string) string {
	if sessenv.ValidHandlerID(id) != nil || id == sessenv.OpenDesktopID {
		return sessenv.OpenDesktopID
	}
	real, err := sessenv.FindDesktopFile(a.environ, id)
	if err != nil {
		return sessenv.OpenDesktopID
	}
	e, kind, err := readEntry(real)
	if err != nil || kind != handlerOther || len(e.exec) == 0 {
		return sessenv.OpenDesktopID
	}
	d, ok := shimDirs(a)
	if !ok {
		return sessenv.OpenDesktopID
	}
	// WriteShadow returns the shadow's alias id, which no real desktop
	// file has, so copies of xdg-open find the shadow even when the real
	// file is in XDG_DATA_HOME, which they search first.
	alias, err := sessenv.WriteShadow(d.Data, d.Shims, id, real)
	if err != nil || alias == "" {
		return sessenv.OpenDesktopID
	}
	return alias
}

// mimeQuery runs the real xdg-mime with args and returns the first line
// it prints, or "" when it fails. Unit tests replace it.
var mimeQuery = func(a *app, args ...string) string {
	bin, err := lookReal(asXDGMime, a.getenv("PATH"))
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = sessenv.PinDesktop(a.environ)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	l, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return strings.TrimSpace(l)
}
