package cli

import (
	"errors"

	"github.com/richard-cutler/agent-display/internal/dashboard"
)

// cmdDashboard is the hidden `dashboard` command, the singleton itself.
// It exits 0 when another dashboard already runs.
func cmdDashboard(a *app, args []string) error {
	f := a.flags("dashboard", "")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	var o dashboard.Options
	if o.Config, err = a.config(); err != nil {
		return err
	}
	if o.Paths, err = a.paths(); err != nil {
		return err
	}
	o.Log = a.stderr
	err = dashboard.Run(a.ctx, o)
	if errors.Is(err, dashboard.ErrRunning) {
		return nil
	}
	return err
}
