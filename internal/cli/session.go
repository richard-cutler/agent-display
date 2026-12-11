package cli

import (
	"flag"
	"os"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/session"
)

// cmdSession is `session [--name N] [--size WxH] [--owner-pid PID] [--json]`.
func cmdSession(a *app, args []string) error {
	f := a.flags("session", "[--name N] [--size WxH] [--owner-pid PID] [--json]")
	var o session.Options
	var size string
	f.StringVar(&o.Name, "name", "", "session `NAME`, [a-z0-9][a-z0-9-]{0,31}; default the base name of the enclosing git repository root, else of the working directory")
	f.StringVar(&size, "size", "", "desktop size `WxH` (default session.size)")
	f.IntVar(&o.OwnerPID, "owner-pid", 0, "watch `PID` as the owner instead of computing it from the process tree")
	f.BoolVar(&o.JSON, "json", false, "print the ready line as JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	ownerSet := false
	f.Visit(func(fl *flag.Flag) { ownerSet = ownerSet || fl.Name == "owner-pid" })
	if ownerSet && o.OwnerPID <= 1 {
		return usageErrorf("session: --owner-pid %d: give the pid of a process other than init (above 1)", o.OwnerPID)
	}
	if o.Name != "" && !proto.ValidName(o.Name) {
		return usageErrorf("session: --name %q must match [a-z0-9][a-z0-9-]{0,31}", o.Name)
	}
	if o.Config, err = a.config(); err != nil {
		return err
	}
	if size != "" {
		s, err := parseDesktopSize(size, o.Config.Session.MaxSize)
		if err != nil {
			return usageErrorf("session: --size: %v", err)
		}
		o.Width, o.Height = s.W, s.H
	}
	// The same check doctor reports, so a missing package fails before
	// anything starts, with doctor's apt line.
	if err := checkDeps(); err != nil {
		return err
	}
	if o.Paths, err = a.paths(); err != nil {
		return err
	}
	if o.Cwd, err = os.Getwd(); err != nil {
		return err
	}
	o.Env, o.Stdout, o.Stderr = a.environ, a.stdout, a.stderr
	if code := session.Run(a.ctx, o); code != 0 {
		return &proto.ExitError{Code: code}
	}
	return nil
}
