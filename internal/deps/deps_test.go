package deps

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMissingAndApt(t *testing.T) {
	dir := t.TempDir()
	have := filepath.Join(dir, "bin", "have")
	os.MkdirAll(filepath.Dir(have), 0o700)
	os.WriteFile(have, nil, 0o755)
	list := []Dep{{Path: have, Package: "a"}, {Path: filepath.Join(dir, "bin", "x"), Package: "x11-utils"},
		{Path: filepath.Join(dir, "bin", "y"), Package: "x11-utils"}, {Path: filepath.Join(dir, "bin", "z"), Package: "openbox"}}
	m := Missing(list)
	if len(m) != 3 {
		t.Fatalf("missing %v", m)
	}
	if got := AptLine(m); got != "sudo apt install openbox x11-utils" {
		t.Errorf("apt line %q", got)
	}
	if AptLine(nil) != "" {
		t.Error("empty apt line")
	}
}

func TestTigerVNCVersion(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Xtigervnc")
	os.WriteFile(p, []byte("\x00junk\x00TigerVNC 1.15.0 \x00Xvnc %s"), 0o755)
	ma, mi, pa, err := TigerVNCVersion(p)
	if err != nil || ma != 1 || mi != 15 || pa != 0 || !TigerVNCOK(ma, mi) {
		t.Errorf("%d.%d.%d %v", ma, mi, pa, err)
	}
	if TigerVNCOK(1, 14) || !TigerVNCOK(2, 0) {
		t.Error("version compare")
	}
}
