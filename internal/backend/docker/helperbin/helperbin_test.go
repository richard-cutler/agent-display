package helperbin

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func noenv(string) string { return "" }

func TestForRunningBinary(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the running binary is the helper on Linux only")
	}
	h, err := For(runtime.GOARCH, noenv)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Hash) != 16 || len(h.Data) == 0 {
		t.Errorf("hash %q, %d bytes", h.Hash, len(h.Data))
	}
}

func TestForEnvBinary(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "not-elf")
	os.WriteFile(bad, []byte("#!/bin/sh\n"), 0o755)
	env := func(k string) string {
		if k == EnvBinary {
			return bad
		}
		return ""
	}
	if _, err := For("amd64", env); err == nil || !strings.Contains(err.Error(), "not a Linux binary") {
		t.Errorf("non-ELF: %v", err)
	}
	if runtime.GOOS == "linux" {
		exe, _ := os.Executable()
		other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[runtime.GOARCH]
		env = func(k string) string {
			if k == EnvBinary {
				return exe
			}
			return ""
		}
		if _, err := For(other, env); err == nil || !strings.Contains(err.Error(), "not a Linux "+other) {
			t.Errorf("wrong arch: %v", err)
		}
	}
}

func TestForNoEmbedded(t *testing.T) {
	if compressed("arm64") != nil {
		t.Skip("built with the embedded helpers")
	}
	arch := "arm64"
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		arch = "amd64"
	}
	if _, err := For(arch, noenv); err == nil || !strings.Contains(err.Error(), EnvBinary) {
		t.Errorf("err %v", err)
	}
}
