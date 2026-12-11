package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNonce(t *testing.T) {
	rt := filepath.Join(t.TempDir(), "agent-display")
	n, err := WriteNonce(rt)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidNonce(n) {
		t.Fatalf("nonce %q", n)
	}
	fi, err := os.Lstat(filepath.Join(rt, "nonces", n))
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Size() != 0 {
		t.Fatalf("nonce file %v %v", fi, err)
	}
	if di, err := os.Lstat(NonceDir(rt)); err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("nonce dir %v %v", di, err)
	}
	// Two nonces differ.
	if n2, err := WriteNonce(rt); err != nil || n2 == n {
		t.Fatalf("second nonce %q %v", n2, err)
	}
	for _, bad := range []string{"", "../token", strings.Repeat("a", 42), strings.Repeat("a", 42) + "/", strings.Repeat("a", 44)} {
		if ValidNonce(bad) {
			t.Errorf("%q valid", bad)
		}
	}
	old := time.Now().Add(-2 * NonceMaxAge)

	// WriteNonce prunes old ones.
	n3, _ := WriteNonce(rt)
	p3 := filepath.Join(rt, "nonces", n3)
	os.Chtimes(p3, old, old)
	WriteNonce(rt)
	if _, err := os.Lstat(p3); err == nil {
		t.Error("old nonce not pruned")
	}
}
