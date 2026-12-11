package cli

import (
	"strings"
	"testing"
)

// TestVersionFrontend: version says when the binary was built without
// the dashboard frontend.
func TestVersionFrontend(t *testing.T) {
	swap(t, &frontendBuilt, func() bool { return false })
	a, out, _ := testApp()
	if code := a.main([]string{"version"}); code != 0 || !strings.Contains(out.String(), "without the dashboard frontend") {
		t.Errorf("version: %d %q", code, out)
	}
	a, out, _ = testApp()
	if code := a.main([]string{"version", "--json"}); code != 0 || !strings.Contains(out.String(), `"frontend":false`) {
		t.Errorf("version --json: %d %q", code, out)
	}
}
