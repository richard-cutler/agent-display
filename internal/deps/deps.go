// Package deps lists the programs agent-display runs and checks that
// they are installed. `doctor` prints the full report; `session` runs
// Check first and fails with the same apt line.
package deps

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Dep is one file agent-display needs, and the Debian package that has
// it.
type Dep struct {
	Path    string
	Package string
	// Optional deps don't stop a session: without dbus-daemon programs
	// get no session bus, without the fonts text renders in X's fallback
	// font.
	Optional bool
}

// All is every dependency, in doctor's order.
var All = []Dep{
	{Path: "/usr/bin/Xtigervnc", Package: "tigervnc-standalone-server"},
	{Path: "/usr/bin/openbox", Package: "openbox"},
	{Path: "/usr/bin/xdotool", Package: "xdotool"},
	{Path: "/usr/bin/wmctrl", Package: "wmctrl"},
	{Path: "/usr/bin/xprop", Package: "x11-utils"},
	{Path: "/usr/bin/xwininfo", Package: "x11-utils"},
	{Path: "/usr/bin/xclip", Package: "xclip"},
	{Path: "/usr/bin/dbus-daemon", Package: "dbus-bin", Optional: true},
	{Path: "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf", Package: "fonts-dejavu-core", Optional: true},
}

// Missing returns the deps in list whose file doesn't exist (or, for
// programs, isn't executable).
func Missing(list []Dep) []Dep {
	var out []Dep
	for _, d := range list {
		fi, err := os.Stat(d.Path)
		if err != nil || fi.IsDir() || (strings.Contains(d.Path, "/bin/") && fi.Mode().Perm()&0o111 == 0) {
			out = append(out, d)
		}
	}
	return out
}

// AptLine is the one install command for deps: "sudo apt install p1 p2",
// each package once, sorted. "" for none.
func AptLine(missing []Dep) string {
	seen := map[string]bool{}
	var pkgs []string
	for _, d := range missing {
		if !seen[d.Package] {
			seen[d.Package] = true
			pkgs = append(pkgs, d.Package)
		}
	}
	if len(pkgs) == 0 {
		return ""
	}
	sort.Strings(pkgs)
	return "sudo apt install " + strings.Join(pkgs, " ")
}

// Check returns an error naming the missing required programs and the
// apt line, or nil.
func Check() error {
	var req []Dep
	for _, d := range Missing(All) {
		if !d.Optional {
			req = append(req, d)
		}
	}
	if len(req) == 0 {
		return nil
	}
	names := make([]string, len(req))
	for i, d := range req {
		names[i] = d.Path
	}
	return fmt.Errorf("missing %s; install with: %s", strings.Join(names, ", "), AptLine(req))
}

// MinTigerVNC is the oldest TigerVNC with -rfbport -1.
var MinTigerVNC = [2]int{1, 15}

var tigervncRE = regexp.MustCompile(`TigerVNC (\d+)\.(\d+)(?:\.(\d+))?`)

// TigerVNCVersion reads the version compiled into the Xtigervnc binary
// at path. Debian trixie's Xtigervnc 1.15.0 prints nothing for -version,
// so the version string in the binary is the reliable source.
func TigerVNCVersion(path string) (major, minor, patch int, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, err
	}
	m := tigervncRE.FindSubmatch(b)
	if m == nil {
		return 0, 0, 0, fmt.Errorf("%s: no TigerVNC version string found", path)
	}
	major, _ = strconv.Atoi(string(m[1]))
	minor, _ = strconv.Atoi(string(m[2]))
	if len(m[3]) > 0 {
		patch, _ = strconv.Atoi(string(m[3]))
	}
	return major, minor, patch, nil
}

// TigerVNCOK reports whether major.minor is at least MinTigerVNC.
func TigerVNCOK(major, minor int) bool {
	return major > MinTigerVNC[0] || (major == MinTigerVNC[0] && minor >= MinTigerVNC[1])
}
