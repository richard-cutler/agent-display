package dashboard

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/richard-cutler/agent-display/internal/config"
)

// PathOpen is GET /api/open?n=<nonce>&to=<route>: the URL that
// `agent-display open --browser` hands the browser in token mode. The
// CLI writes the nonce as an empty file in NoncesDir; a request that
// names a fresh one consumes it, gets a browser session cookie
// (browserSessions, never the token itself) and is redirected to the
// route. It works without an Origin header (it is a top-level
// navigation), so it changes nothing except consuming a nonce the
// caller must already know.
//
// The nonce is in the argv of xdg-open and the browser, which every
// local user can read, for up to config.NonceMaxAge. Someone who reads
// it and wins the race to the dashboard gets a browser session (not
// the token), which ends when the dashboard exits.
const PathOpen = "/api/open"

// nonceLen is the length of a nonce: 32 random bytes in unpadded
// base64url.
const nonceLen = 43

// nonceClockSkew is how far in the future a nonce file's mtime may be.
const nonceClockSkew = 5 * time.Second

// NoncesDir is where the CLI writes open nonces: <runtime>/nonces.
func NoncesDir(runtime string) string { return filepath.Join(runtime, "nonces") }

var errNonce = errors.New("the link has expired or was already used")

// validNonce checks a nonce's length and characters before it is used
// in a path.
func validNonce(n string) bool {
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

// validOpenTarget accepts "/" and "/#/..." made of printable ASCII
// without backslashes, so the redirect can only lead to this page.
func validOpenTarget(to string) bool {
	if to != "/" && !strings.HasPrefix(to, "/#/") {
		return false
	}
	for i := 0; i < len(to); i++ {
		if c := to[i]; c <= 0x20 || c >= 0x7f || c == '\\' {
			return false
		}
	}
	return true
}

// consumeNonce checks that the nonce file exists in dir, is a regular
// file (not a symlink) owned by this user and younger than maxAge, and
// removes it. Only the request whose remove succeeds wins, so a nonce
// works once.
func consumeNonce(dir, nonce string, now time.Time, maxAge time.Duration) error {
	if !validNonce(nonce) {
		return errNonce
	}
	uid := uint32(os.Getuid())
	var dst unix.Stat_t
	if err := unix.Lstat(dir, &dst); err != nil || dst.Mode&unix.S_IFMT != unix.S_IFDIR || dst.Uid != uid || dst.Mode&0o022 != 0 {
		return errNonce
	}
	path := filepath.Join(dir, nonce)
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOCTTY, 0)
	if err != nil {
		return errNonce
	}
	var st unix.Stat_t
	err = unix.Fstat(fd, &st)
	unix.Close(fd)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uid {
		return errNonce
	}
	mtime := time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
	if age := now.Sub(mtime); age > maxAge || age < -nonceClockSkew {
		// Stale: remove it, so a leftover can't be tried later.
		_ = os.Remove(path)
		return errNonce
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return errNonce
		}
		return fmt.Errorf("removing the nonce: %w", err)
	}
	return nil
}

// serveOpen is GET /api/open.
func (s *server) serveOpen(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	to := q.Get("to")
	if to == "" {
		to = "/"
	}
	if !validOpenTarget(to) || len(q["to"]) > 1 || len(q["n"]) > 1 {
		textError(w, http.StatusBadRequest, "bad open link")
		return
	}
	if s.token != "" {
		if err := consumeNonce(NoncesDir(s.p.Runtime), q.Get("n"), s.browsers.now(), config.NonceMaxAge); err != nil {
			s.refused(r, "open link: "+err.Error())
			textError(w, http.StatusForbidden, "This link has expired or was already used. Run `agent-display open --browser` again.")
			return
		}
		v, err := s.browsers.mint()
		if err != nil {
			s.log.Warn("open link: making a browser session", "err", err)
			textError(w, http.StatusInternalServerError, "The dashboard could not start a browser session.")
			return
		}
		s.setSessionCookie(w, r, v)
	}
	w.Header().Set("Location", to)
	w.WriteHeader(http.StatusSeeOther)
}

func textError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(msg + "\n"))
}

// Browser sessions: what /api/open gives a browser instead of the
// token. The value is 32 random bytes; the dashboard keeps only its
// SHA-256 and an expiry, in memory, so a restarted dashboard knows none
// of them and the page asks for the token again.

// SessionCookiePrefix is the browser session cookie's name prefix; the
// name is SessionCookiePrefix + "_" + port, like the token cookie.
const SessionCookiePrefix = "agent_display_session"

// browserSessionTTL is how long a browser session lasts.
const browserSessionTTL = 7 * 24 * time.Hour

// maxBrowserSessions bounds the sessions kept; minting past it drops
// the one that expires first.
const maxBrowserSessions = 1024

// browserSessionLen is the cookie value's length: 32 bytes in unpadded
// base64url.
const browserSessionLen = 43

type browserSessions struct {
	mu  sync.Mutex
	m   map[[sha256.Size]byte]time.Time
	now func() time.Time
}

func newBrowserSessions(now func() time.Time) *browserSessions {
	return &browserSessions{m: map[[sha256.Size]byte]time.Time{}, now: now}
}

// mint makes a new session and returns the cookie value.
func (b *browserSessions) mint() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	v := base64.RawURLEncoding.EncodeToString(raw[:])
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, exp := range b.m {
		if !now.Before(exp) {
			delete(b.m, k)
		}
	}
	if len(b.m) >= maxBrowserSessions {
		var first [sha256.Size]byte
		var at time.Time
		for k, exp := range b.m {
			if at.IsZero() || exp.Before(at) {
				first, at = k, exp
			}
		}
		delete(b.m, first)
	}
	b.m[sha256.Sum256([]byte(v))] = now.Add(browserSessionTTL)
	return v, nil
}

// valid reports whether v is a live session's cookie value.
func (b *browserSessions) valid(v string) bool {
	if len(v) != browserSessionLen {
		return false
	}
	h := sha256.Sum256([]byte(v))
	b.mu.Lock()
	defer b.mu.Unlock()
	exp, ok := b.m[h]
	if !ok {
		return false
	}
	if !b.now().Before(exp) {
		delete(b.m, h)
		return false
	}
	return true
}

// sessionCookie is the browser session cookie's name for this
// dashboard's port.
func (s *server) sessionCookie() string { return SessionCookiePrefix + "_" + s.port }

func (s *server) setSessionCookie(w http.ResponseWriter, r *http.Request, v string) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.sessionCookie(),
		Value:    v,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
		MaxAge:   int(browserSessionTTL / time.Second),
	})
}
