package session

import (
	"fmt"
	"runtime"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/backend/docker"
	"github.com/richard-cutler/agent-display/internal/backend/x11"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/deps"
	"github.com/richard-cutler/agent-display/internal/paths"
)

// newBackend returns the display backend that session.backend names.
// The x11 backend runs X servers on this machine, which only Linux can;
// the docker backend runs them in a container, on Linux and macOS.
func newBackend(cfg config.Config, p paths.Paths) (backend.Backend, error) {
	switch name := cfg.Session.Backend; name {
	case config.BackendX11:
		if runtime.GOOS != "linux" {
			return nil, fmt.Errorf("session.backend %q needs Linux; on macOS set it to %q", name, config.BackendDocker)
		}
		if err := deps.Check(); err != nil {
			return nil, err
		}
		return x11.New(), nil
	case config.BackendDocker:
		return docker.New(cfg, p), nil
	default:
		return nil, fmt.Errorf("session.backend %q is not a display backend", name)
	}
}
