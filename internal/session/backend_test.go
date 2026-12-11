package session

import (
	"runtime"
	"testing"

	"github.com/richard-cutler/agent-display/internal/backend/docker"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
)

func TestNewBackend(t *testing.T) {
	cfg := config.Defaults()
	p := paths.Paths{Runtime: t.TempDir()}

	cfg.Session.Backend = config.BackendDocker
	b, err := newBackend(cfg, p)
	if err != nil {
		t.Fatalf("docker: %v", err)
	}
	if _, ok := b.(*docker.Backend); !ok {
		t.Errorf("docker: got %T", b)
	}

	cfg.Session.Backend = "wayland"
	if b, err := newBackend(cfg, p); err == nil || b != nil {
		t.Errorf("wayland: %v, %v", b, err)
	}

	if runtime.GOOS != "linux" {
		cfg.Session.Backend = config.BackendX11
		if b, err := newBackend(cfg, p); err == nil || b != nil {
			t.Errorf("x11 on %s: %v, %v", runtime.GOOS, b, err)
		}
	}
}
