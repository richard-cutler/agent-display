package config

// One-time nonces for `open --browser` in token mode. The CLI writes an
// empty file named after a fresh nonce into NonceDir and opens
// http://LISTEN/api/open?n=NONCE&to=ROUTE; the dashboard checks and
// removes the file (internal/dashboard's consumeNonce), sets a browser
// session cookie and redirects to ROUTE. The token itself never appears
// in a process's argv or in a file another program has to read.

import (
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"time"

	"github.com/richard-cutler/agent-display/internal/paths"
)

// NonceMaxAge is how long a nonce stays usable: long enough for xdg-open
// to start a browser that is not running yet, short because the nonce
// sits in xdg-open's and the browser's argv, which every local user can
// read.
const NonceMaxAge = 30 * time.Second

// nonceLen is the length of 32 bytes in unpadded base64url.
const nonceLen = 43

// NonceDir is the nonce directory under the runtime directory
// (paths.Paths.Runtime).
func NonceDir(runtime string) string { return filepath.Join(runtime, "nonces") }

// ValidNonce reports whether n has the form WriteNonce produces: 43
// characters of unpadded base64url.
func ValidNonce(n string) bool {
	if len(n) != nonceLen {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// WriteNonce creates a fresh nonce: 32 random bytes in unpadded
// base64url, as an empty 0600 file named after it in NonceDir(runtime)
// (created 0700). It removes nonces older than NonceMaxAge on the way.
func WriteNonce(runtime string) (string, error) {
	dir := NonceDir(runtime)
	if err := paths.MkdirPrivate(dir); err != nil {
		return "", err
	}
	pruneNonces(dir, time.Now())
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	n := base64.RawURLEncoding.EncodeToString(b)
	f, err := paths.CreateExclPrivate(filepath.Join(dir, n))
	if err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return n, nil
}

// pruneNonces removes nonce files in dir older than NonceMaxAge.
func pruneNonces(dir string, now time.Time) {
	es, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range es {
		if !ValidNonce(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > NonceMaxAge {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
