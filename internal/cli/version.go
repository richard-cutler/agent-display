package cli

import (
	"encoding/json"
	"fmt"

	"github.com/richard-cutler/agent-display/internal/version"
	"github.com/richard-cutler/agent-display/web"
)

// cmdVersion is `version [--json]`.
func cmdVersion(a *app, args []string) error {
	f := a.flags("version", "[--json]")
	var asJSON bool
	f.BoolVar(&asJSON, "json", false, "print JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	built := frontendBuilt()
	if asJSON {
		return json.NewEncoder(a.stdout).Encode(map[string]any{
			"version": version.Version, "commit": version.Commit, "novnc": version.NoVNC, "frontend": built})
	}
	_, err = fmt.Fprintf(a.stdout, "agent-display %s (commit %s, noVNC %s)\n", version.Version, version.Commit, version.NoVNC)
	if err == nil && !built {
		_, err = fmt.Fprintln(a.stdout, "warning: built without the dashboard frontend; the dashboard answers 503 (build with `make all`, which runs pnpm build first)")
	}
	return err
}

// frontendBuilt is web.Built, replaceable in tests.
var frontendBuilt = web.Built
