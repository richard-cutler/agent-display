package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/docker/desktop"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// image path seeds the Dockerfile; diff and reset work on it; reset
// without a terminal needs --yes; status reports without Docker.
func TestImageCommands(t *testing.T) {
	e := newTestEnv(t)
	want := filepath.Join(e.root, "home", ".config", "agent-display", "Dockerfile")

	a, out, errb := e.app()
	if code := a.main([]string{"image", "diff"}); code != 0 || !strings.Contains(errb.String(), "does not exist yet") {
		t.Errorf("diff before seeding: %d %q", code, errb)
	}

	a, out, _ = e.app()
	if code := a.main([]string{"image", "path"}); code != 0 || strings.TrimSpace(out.String()) != want {
		t.Fatalf("path: %d %q", code, out)
	}
	if b, err := os.ReadFile(want); err != nil || string(b) != string(desktop.Dockerfile) {
		t.Fatalf("seeded file: %v", err)
	}

	a, out, _ = e.app()
	if code := a.main([]string{"image", "diff"}); code != 0 || out.Len() != 0 {
		t.Errorf("diff of the official file: %d %q", code, out)
	}
	os.WriteFile(want, append([]byte("# mine\n"), desktop.Dockerfile...), 0o644)
	a, out, _ = e.app()
	if code := a.main([]string{"image", "diff"}); code != 1 || !strings.Contains(out.String(), "-# mine\n") {
		t.Errorf("diff of an edited file: %d %q", code, out)
	}

	a, _, errb = e.app()
	if code := a.main([]string{"image", "reset"}); code != proto.ExitUsage || !strings.Contains(errb.String(), "--yes") {
		t.Errorf("reset without a terminal: %d %q", code, errb)
	}
	a, out, _ = e.app()
	if code := a.main([]string{"image", "reset", "--yes"}); code != 0 || !strings.Contains(out.String(), "Dockerfile.bak") {
		t.Errorf("reset --yes: %d %q", code, out)
	}
	if b, _ := os.ReadFile(want + ".bak"); !strings.HasPrefix(string(b), "# mine\n") {
		t.Errorf("backup %q", b)
	}

	// No docker in PATH: status still describes the file.
	e.vars["PATH"] = e.root
	a, out, _ = e.app()
	if code := a.main([]string{"image", "status", "--json"}); code != 0 {
		t.Fatalf("status: %d", code)
	}
	var st imageStatusJSON
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Dockerfile != want || !st.Exists || st.Built != nil || st.Drift || st.Error == "" || !strings.HasPrefix(st.Tag, "agent-display-desktop:") {
		t.Errorf("status %+v", st)
	}

	a, _, errb = e.app()
	if code := a.main([]string{"image", "bogus"}); code != proto.ExitUsage {
		t.Errorf("unknown subcommand: %d %q", code, errb)
	}
}
