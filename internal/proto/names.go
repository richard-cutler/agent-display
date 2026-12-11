package proto

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// MaxNameLen is the longest session name.
const MaxNameLen = 32

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidName reports whether name is a valid session name:
// [a-z0-9][a-z0-9-]{0,31}.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// FallbackName is the default name when nothing usable comes from the
// working directory (cwd "/", or a basename with no letters or digits).
const FallbackName = "session"

// DefaultName derives a session name from a working directory: the
// basename of the enclosing git repository's root (the nearest
// ancestor, cwd included, holding a .git entry of any type) or else of
// cwd itself, lowercased, with every character outside [a-z0-9-]
// replaced by "-", leading and trailing "-" removed, cut to MaxNameLen
// and trailing "-" removed again. If nothing is left it is
// FallbackName. The result always passes ValidName.
func DefaultName(cwd string) string {
	base := filepath.Base(gitRoot(filepath.Clean(cwd)))
	return sanitize(base)
}

func gitRoot(dir string) string {
	for d := dir; ; {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			return dir
		}
		d = parent
	}
}

func sanitize(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return '-'
	}, s)
	s = strings.Trim(s, "-")
	if len(s) > MaxNameLen {
		s = strings.TrimRight(s[:MaxNameLen], "-")
	}
	if s == "" {
		return FallbackName
	}
	return s
}

// NameCandidate is the n-th name to try for base when allocating a name:
// n = 1 gives base, n >= 2 gives base-n with base cut so the result fits
// MaxNameLen. The session tries n = 1, 2, 3... under alloc.lock until a
// sessions/<name> directory doesn't exist.
func NameCandidate(base string, n int) string {
	if n <= 1 {
		return base
	}
	suffix := "-" + strconv.Itoa(n)
	if len(base)+len(suffix) > MaxNameLen {
		base = strings.TrimRight(base[:MaxNameLen-len(suffix)], "-")
	}
	return base + suffix
}
