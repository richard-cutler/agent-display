//go:build integration

package deps

import "testing"

// The test image has every dependency.
func TestImageHasEverything(t *testing.T) {
	if m := Missing(All); len(m) > 0 {
		t.Errorf("missing %v (%s)", m, AptLine(m))
	}
	ma, mi, pa, err := TigerVNCVersion("/usr/bin/Xtigervnc")
	if err != nil || !TigerVNCOK(ma, mi) {
		t.Errorf("TigerVNC %d.%d.%d %v", ma, mi, pa, err)
	}
}
