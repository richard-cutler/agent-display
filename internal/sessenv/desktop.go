package sessenv

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/paths"
)

// A copy of xdg-open in its generic path, GIO, and programs that read
// the mime lists themselves look a handler up by desktop id in
// XDG_DATA_HOME, then XDG_DATA_DIRS, where the session's shim data
// directory is first. A shadow file there has the id of one of the
// user's handlers and is faithful to the real file in everything a
// launcher decides on (Name, TryExec, Icon, MimeType, Terminal,
// Categories, NoDisplay, Hidden, StartupWMClass, StartupNotify), so an
// editor that also handles a custom scheme still opens text files. Only
// Exec differs: it hands the launch to HandlerShim with the id, and
// open-url decides from the real file (FindDesktopFile) what to run.
//
// The code keeps these true:
//   - a shadow file never has an Exec other than the hand-off, and no
//     DBusActivatable, Actions or action groups, so nothing that reads
//     it can start the real program directly (TryExec is copied: a
//     launcher only checks that it exists, so an uninstalled app's
//     shadow is skipped as the real file would be);
//   - a shadow is written only for an id that passes ValidHandlerID,
//     so the id can't name a path outside the directory and needs no
//     quoting in Exec;
//   - reading the user's lists and desktop files never blocks
//     (paths.ReadConfigFile), and WriteShimData stops at its deadline.

// OpenDesktopID is the desktop file in the shim data directory that runs
// the xdg-open shim. open-url's xdg-mime shim names it as the default
// for web links and browsers, so that a copy of xdg-open finds it
// whatever the user's handler is.
const OpenDesktopID = "agent-display-open.desktop"

// webTypes are the MIME types OpenDesktopID declares.
var webTypes = []string{"x-scheme-handler/http", "x-scheme-handler/https", "text/html", "application/xhtml+xml"}

// MaxShadows bounds the shadow files WriteShimData writes at start.
// mimeinfo.cache names every installed application, so the user's own
// lists are read first.
const MaxShadows = 512

// maxDesktopFile caps a mime list or desktop file read.
const maxDesktopFile = 1 << 20

// maxCopiedValue caps one value copied into a shadow file.
const maxCopiedValue = 16 << 10

// maxHandlerID bounds a handler id's length. Its ShadowAlias, and the
// temporary name paths.WriteFileAtomic writes it under first (a dot,
// the name, ".tmp-" and a random suffix), stay well under NAME_MAX.
const maxHandlerID = 200

// handlerIDRE is the shape of a handler id: letters and digits (any
// script), then also . _ + - @, ending ".desktop". None of these is
// reserved in a desktop file's Exec or splits a shell word, so the id
// goes into Exec as is.
var handlerIDRE = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._+@-]*\.desktop$`)

// ValidHandlerID checks a desktop id from a mime list or from xdg-mime
// before any path is built from it: at most maxHandlerID bytes (so its
// ShadowAlias fits a file name), valid UTF-8, handlerIDRE (so no "/", no
// control characters, no spaces), no "..", and not itself an alias.
func ValidHandlerID(id string) error {
	if len(id) > maxHandlerID || strings.HasPrefix(id, shadowAliasPrefix) || !utf8.ValidString(id) || !handlerIDRE.MatchString(id) || strings.Contains(id, "..") {
		return fmt.Errorf("%q is not a desktop id agent-display accepts", id)
	}
	return nil
}

// execSafeRE is what a program path may contain to be written in Exec
// unquoted. Copies of xdg-open split Exec on whitespace and ignore
// quotes; a first word that isn't a command makes them go on to the
// next data directory and find the real desktop file.
var execSafeRE = regexp.MustCompile(`^/[A-Za-z0-9/._+-]+$`)

// execProgram is how a shadow's Exec names the shim name in shims: its
// absolute path when that is execSafeRE, else the bare name, which PATH
// (where Build puts the shim directory first) resolves. bare reports
// the second case.
func execProgram(shims, name string) (prog string, bare bool) {
	p := filepath.Join(shims, name)
	if execSafeRE.MatchString(p) {
		return p, false
	}
	return name, true
}

// ShimDataReport says what WriteShimData did, for the session's log.
type ShimDataReport struct {
	// Written is the number of shadow files written (OpenDesktopID not
	// counted).
	Written int
	// Capped is set when the lists named more than MaxShadows ids.
	Capped bool
	// TimedOut is set when the deadline stopped the writing.
	TimedOut bool
	// BareExec is set when the shim path can't be written in Exec and
	// the shadows name the shims by bare name (see execProgram).
	BareExec bool
	// TooLarge lists the mime lists left unread for being over the
	// size cap.
	TooLarge []string
}

// WriteShimData creates data/applications and writes into it
// OpenDesktopID and, for each id the user's mime lists name as a
// handler of any type (handlerIDs), a shadow file (WriteShadow) when the
// real desktop file exists. env is the environment the lists and
// desktop files are found from (XDG_CONFIG_HOME, XDG_CONFIG_DIRS,
// XDG_DATA_HOME, XDG_DATA_DIRS, HOME). Shim data directories, data
// itself included, are never read. It stops at deadline (zero: none)
// with what it has written. A shadow it can't write is skipped; only
// failing to create the directory or OpenDesktopID is an error.
func WriteShimData(data, shims string, env []string, deadline time.Time) (ShimDataReport, error) {
	var rep ShimDataReport
	apps := filepath.Join(data, "applications")
	if err := paths.MkdirPrivate(apps); err != nil {
		return rep, err
	}
	opener, bare := execProgram(shims, "xdg-open")
	rep.BareExec = bare
	var b bytes.Buffer
	b.WriteString("[Desktop Entry]\nType=Application\nName=Open on the agent-display session\n")
	fmt.Fprintf(&b, "Exec=%s %%u\n", opener)
	b.WriteString("MimeType=" + strings.Join(webTypes, ";") + ";\nNoDisplay=true\n")
	if err := paths.WriteFileAtomic(filepath.Join(apps, OpenDesktopID), b.Bytes(), 0o600); err != nil {
		return rep, err
	}
	late := func() bool { return !deadline.IsZero() && time.Now().After(deadline) }
	dirs := xdgDirs(env, data)
	ids, capped, large := handlerIDs(dirs, late)
	rep.Capped, rep.TooLarge = capped, large
	for _, id := range ids {
		if late() {
			rep.TimedOut = true
			break
		}
		if id == OpenDesktopID {
			continue
		}
		real, err := findIn(dirs.data, id)
		if err != nil {
			continue
		}
		if _, err := writeShadow(data, shims, id, real, false); err == nil {
			rep.Written++
		}
	}
	if late() {
		rep.TimedOut = true
	}
	return rep, nil
}

// copiedKeys are the [Desktop Entry] keys a shadow copies from the real
// file, in the order written.
var copiedKeys = []string{"Name", "TryExec", "Icon", "MimeType", "Terminal", "Categories", "NoDisplay", "Hidden", "StartupWMClass", "StartupNotify"}

// WriteShadow writes data/applications/<id>, a shadow of the real
// desktop file at real: Type=Application, the copiedKeys of real's
// [Desktop Entry] group (values with control characters, not UTF-8 or
// over maxCopiedValue left out), Name defaulting to the id, and
//
//	Exec=<shims>/agent-display-handler --id <id> -- %U
//
// (the bare HandlerShim when the path isn't execSafeRE). Nothing else
// is copied. It also writes the file as ShadowAlias(id), without
// MimeType and with NoDisplay=true so it never shows up in menus or
// type associations, and returns that alias: an id no real file has, so
// a copy of xdg-open told it by the xdg-mime shim finds this shadow
// even when the real file is in XDG_DATA_HOME, which it searches before
// the shim data directory. Both are written atomically with mode 0600.
// A real file that can't be read or whose Type is not Application gets
// no shadow.
func WriteShadow(data, shims, id, real string) (string, error) {
	return writeShadow(data, shims, id, real, true)
}

// writeShadow is WriteShadow; withAlias false writes only <id> (the
// session's start writes no aliases: only the xdg-mime shim names them)
// and returns id.
func writeShadow(data, shims, id, real string, withAlias bool) (string, error) {
	if err := ValidHandlerID(id); err != nil {
		return "", err
	}
	raw, err := ReadDesktopFile(real)
	if err != nil {
		return "", err
	}
	e := ParseDesktopEntry(raw)
	if t, ok := e["Type"]; ok && t != "Application" {
		return "", fmt.Errorf("%s: Type is %q, not Application", real, t)
	}
	apps := filepath.Join(data, "applications")
	if err := paths.MkdirPrivate(apps); err != nil {
		return "", err
	}
	prog, _ := execProgram(shims, HandlerShim)
	if v, ok := copyable(e, "Name"); !ok || v == "" {
		e["Name"] = strings.TrimSuffix(id, ".desktop")
	}
	file := func(alias bool) []byte {
		var b bytes.Buffer
		b.WriteString("[Desktop Entry]\nType=Application\n")
		for _, k := range copiedKeys {
			if alias && (k == "MimeType" || k == "NoDisplay") {
				continue
			}
			if v, ok := copyable(e, k); ok {
				fmt.Fprintf(&b, "%s=%s\n", k, v)
			}
		}
		if alias {
			b.WriteString("NoDisplay=true\n")
		}
		fmt.Fprintf(&b, "Exec=%s --id %s -- %%U\n", prog, id)
		return b.Bytes()
	}
	if err := paths.WriteFileAtomic(filepath.Join(apps, id), file(false), 0o600); err != nil {
		return "", err
	}
	if !withAlias {
		return id, nil
	}
	alias := ShadowAlias(id)
	if err := paths.WriteFileAtomic(filepath.Join(apps, alias), file(true), 0o600); err != nil {
		return "", err
	}
	return alias, nil
}

// shadowAliasPrefix starts the alias ids of shadow files. Desktop ids
// are reverse-DNS or plain names; none starts like this.
const shadowAliasPrefix = "agent-display-as-"

// ShadowAlias is the second id WriteShadow writes a shadow under.
func ShadowAlias(id string) string { return shadowAliasPrefix + id }

// copyable returns e[k] when it may go into a shadow file as is.
func copyable(e map[string]string, k string) (string, bool) {
	v, ok := e[k]
	if !ok || len(v) > maxCopiedValue || !utf8.ValidString(v) || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", false
	}
	return v, true
}

// ParseDesktopEntry returns the key=value pairs of the [Desktop Entry]
// group of a desktop file, values raw (escapes kept, spaces around "="
// trimmed). The first occurrence of a key wins; comments and other
// groups are skipped.
func ParseDesktopEntry(b []byte) map[string]string {
	out := map[string]string{}
	in := false
	for line := range strings.SplitSeq(string(b), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "[") {
			in = strings.TrimSpace(line) == "[Desktop Entry]"
			continue
		}
		if !in || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if _, dup := out[k]; !dup && k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// ReadDesktopFile reads a desktop file or mime list: symlinks followed,
// a regular file of at most 1 MiB, never blocking on a FIFO or device.
func ReadDesktopFile(path string) ([]byte, error) {
	return paths.ReadConfigFile(path, maxDesktopFile)
}

// IsShimData reports whether the XDG data directory dir belongs to an
// agent-display session, live or ended, this one or another (a nested
// session inherits the outer one's in XDG_DATA_DIRS): its applications/
// has OpenDesktopID, or the bin/ beside it has a LaunchShim that runs
// open-url.
func IsShimData(dir string) bool {
	if _, err := os.Lstat(filepath.Join(dir, "applications", OpenDesktopID)); err == nil {
		return true
	}
	b, err := paths.ReadFileNoFollow(filepath.Join(filepath.Dir(dir), "bin", LaunchShim), 64<<10)
	return err == nil && bytes.Contains(b[:min(len(b), 4096)], []byte("open-url --as"))
}

// FindDesktopFile returns the path of the user's real desktop file for
// id: the first regular file (symlinks followed) for id in
// XDG_DATA_HOME/applications, then each XDG_DATA_DIRS/applications from
// env, skipping every shim data directory (IsShimData). The error wraps
// fs.ErrNotExist when there is none.
func FindDesktopFile(env []string, id string) (string, error) {
	if err := ValidHandlerID(id); err != nil {
		return "", err
	}
	return findIn(xdgDirs(env, "").data, id)
}

// findIn looks id up in the applications directories dirs. Besides
// <dir>/<id>, it tries the id with its first k "-" turned into "/" for
// each k, as the desktop entry spec maps subdirectories to ids.
func findIn(dirs []string, id string) (string, error) {
	cands := []string{id}
	for s := id; ; {
		i := strings.IndexByte(s, '-')
		if i < 0 {
			break
		}
		s = s[:i] + "/" + s[i+1:]
		cands = append(cands, s)
	}
	for _, d := range dirs {
		for _, c := range cands {
			p := filepath.Join(d, c)
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("no desktop file for %s: %w", id, fs.ErrNotExist)
}

// mimeDirs are the directories the mime lists and desktop files are in.
type mimeDirs struct {
	// config are XDG_CONFIG_HOME then XDG_CONFIG_DIRS.
	config []string
	// data are XDG_DATA_HOME then XDG_DATA_DIRS, each with
	// "/applications", without shim data directories.
	data []string
}

// xdgDirs reads the base directories from env, leaving out skip and
// every other shim data directory.
func xdgDirs(env []string, skip string) mimeDirs {
	get := func(k string) string { v, _ := Get(env, k); return v }
	home := get("HOME")
	first := func(k, rel string) string {
		if v := get(k); filepath.IsAbs(v) {
			return v
		}
		if filepath.IsAbs(home) {
			return filepath.Join(home, rel)
		}
		return ""
	}
	list := func(k, def string) []string {
		v := get(k)
		if v == "" {
			v = def
		}
		var out []string
		for _, d := range filepath.SplitList(v) {
			if filepath.IsAbs(d) {
				out = append(out, filepath.Clean(d))
			}
		}
		return out
	}
	var m mimeDirs
	if c := first("XDG_CONFIG_HOME", ".config"); c != "" {
		m.config = append(m.config, c)
	}
	m.config = append(m.config, list("XDG_CONFIG_DIRS", "/etc/xdg")...)
	var data []string
	if d := first("XDG_DATA_HOME", ".local/share"); d != "" {
		data = append(data, d)
	}
	data = append(data, list("XDG_DATA_DIRS", DefaultDataDirs)...)
	for _, d := range data {
		if (skip != "" && d == filepath.Clean(skip)) || IsShimData(d) {
			continue
		}
		m.data = append(m.data, filepath.Join(d, "applications"))
	}
	return m
}

// handlerIDs returns the valid desktop ids the mime lists in dirs name
// as handlers of any type, in the order found, without repeats, at most
// MaxShadows (capped is set when there were more). It reads
// openbox-mimeapps.list and mimeapps.list in the config directories,
// then mimeapps.list, defaults.list and mimeinfo.cache in the
// applications directories, every group except [Removed Associations].
// It stops early when late reports true. tooLarge lists the files
// skipped for being over maxDesktopFile.
func handlerIDs(dirs mimeDirs, late func() bool) (ids []string, capped bool, tooLarge []string) {
	var files []string
	for _, d := range dirs.config {
		files = append(files, filepath.Join(d, "openbox-mimeapps.list"), filepath.Join(d, "mimeapps.list"))
	}
	for _, d := range dirs.data {
		files = append(files, filepath.Join(d, "mimeapps.list"), filepath.Join(d, "defaults.list"), filepath.Join(d, "mimeinfo.cache"))
	}
	seen := map[string]bool{}
	for _, f := range files {
		if late() {
			return ids, false, tooLarge
		}
		b, err := ReadDesktopFile(f)
		if errors.Is(err, paths.ErrTooLarge) {
			tooLarge = append(tooLarge, f)
		}
		if err != nil {
			continue
		}
		for _, id := range listedHandlers(b) {
			if seen[id] {
				continue
			}
			if len(ids) >= MaxShadows {
				return ids, true, tooLarge
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, false, tooLarge
}

// listedHandlers parses one mime list for the handler ids it names.
func listedHandlers(b []byte) []string {
	var out []string
	removed := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), maxDesktopFile)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			removed = line == "[Removed Associations]"
			continue
		}
		_, v, ok := strings.Cut(line, "=")
		if !ok || removed || strings.HasPrefix(line, "#") {
			continue
		}
		for id := range strings.SplitSeq(v, ";") {
			if id = strings.TrimSpace(id); ValidHandlerID(id) == nil {
				out = append(out, id)
			}
		}
	}
	return out
}
