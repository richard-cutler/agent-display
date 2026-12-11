package cli

import (
	"runtime"

	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// cmdHelper is the hidden `helper` command: the Docker backend's helper
// inside its container (package helper). It reads no configuration and
// prints its own messages; a run's exit status is the command's.
func cmdHelper(a *app, args []string) error {
	if runtime.GOOS != "linux" {
		return usageErrorf("helper runs inside the Docker backend's Linux container only")
	}
	if code := helper.Main(a.ctx, args, a.stdin, a.stdout, a.stderr); code != 0 {
		return &proto.ExitError{Code: code}
	}
	return nil
}
