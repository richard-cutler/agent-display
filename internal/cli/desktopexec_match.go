package cli

// Matching a command line GLib built from an Exec line back to that
// line, to tell the files and URLs the caller supplied from the
// template's fixed arguments.

import (
	"regexp"
	"slices"
	"strings"
)

// maxTermPrefix bounds the terminal command GLib may put in front of a
// Terminal=true handler's command line.
const maxTermPrefix = 4

// terminals are the terminal emulators open-url accepts in front of a
// Terminal=true handler's command line: GLib's list and the common
// others. Each takes the command after -e, -x or --.
var terminals = []string{"x-terminal-emulator", "xterm", "uxterm", "kgx", "gnome-terminal", "mate-terminal",
	"xfce4-terminal", "tilix", "konsole", "nxterm", "color-xterm", "rxvt", "urxvt", "rxvt-unicode", "dtterm",
	"alacritty", "kitty", "foot", "terminator", "lxterminal", "qterminal", "sakura", "terminology", "wezterm",
	"ptyxis", "st", "deepin-terminal", "terminix", "guake", "tilda", "eterm", "aterm", "termite"}

// validTerm reports whether prefix is a terminal emulator command GLib
// could have put in front of a handler: a terminal open-url knows and
// one of -e, -x or --, or xdg-terminal-exec alone (it takes the command
// with no option).
func validTerm(prefix []string) bool {
	switch len(prefix) {
	case 0:
		return true
	case 1:
		return baseName(prefix[0]) == "xdg-terminal-exec"
	case 2:
		return slices.Contains(terminals, baseName(prefix[0])) && slices.Contains([]string{"-e", "-x", "--"}, prefix[1])
	}
	return false
}

// matchExec matches argv, a command line GLib built from e's Exec, and
// returns the arguments that came from the file and URL codes (%f, %F,
// %u, %U), that is the ones the caller supplied, and how many leading
// arguments are a terminal emulator's (see below). ok is false when argv
// can't have come from the template. argv[0] matches the template's
// program by base name, since GLib may have resolved it in PATH. When
// terminal is true, up to maxTermPrefix leading arguments (the terminal
// emulator GLib put in front) are skipped. A template that execShape
// refuses never matches, nor do supplied files whose expansion
// expandExec refuses. In a shell's command string GLib splices each
// file single-quoted (g_shell_quote) where the code stands; a file that
// holds a character GLib's splice inside the Exec line's double quotes
// changes (", \, $, `) doesn't match.
func matchExec(e deskEntry, argv []string, terminal bool) (supplied []string, prefix int, ok bool) {
	if len(e.exec) == 0 || len(argv) == 0 || execShape(e.exec) != nil {
		return nil, 0, false
	}
	prog := baseName(e.exec[0].text)
	for k := 0; k < len(argv) && (k == 0 || terminal && k <= maxTermPrefix); k++ {
		if baseName(argv[k]) != prog {
			continue
		}
		if s, ok := matchArgs(e, 1, argv[k+1:]); ok {
			// The handler runs with these files expanded by expandExec,
			// so the match stands only when that command line passes
			// checkShellData.
			files := make([]handlerFile, len(s))
			for i, v := range s {
				files[i] = handlerFile{path: v, uri: v}
			}
			if _, err := expandExec(e, files); err != nil {
				return nil, 0, false
			}
			return s, k, true
		}
	}
	return nil, 0, false
}

func baseName(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// matchArgs matches the template's arguments from e.exec[pos] on against
// argv, trying the shortest expansion of each code first and
// backtracking.
func matchArgs(e deskEntry, pos int, argv []string) ([]string, bool) {
	if pos >= len(e.exec) {
		return nil, len(argv) == 0
	}
	a := e.exec[pos]
	try := func(n int, sup bool) ([]string, bool) {
		if n > len(argv) {
			return nil, false
		}
		rest, ok := matchArgs(e, pos+1, argv[n:])
		if !ok {
			return nil, false
		}
		if sup {
			return append(append([]string(nil), argv[:n]...), rest...), true
		}
		return rest, true
	}
	literal := func(vals ...string) ([]string, bool) {
		if len(argv) > 0 && slices.Contains(vals, argv[0]) {
			if s, ok := try(1, false); ok {
				return s, true
			}
		}
		if slices.Contains(vals, "") {
			return try(0, false)
		}
		return nil, false
	}
	sh := shellCommand(e.exec)
	code := fieldCode(a)
	if pos == sh {
		code = 0
	}
	switch code {
	case 0:
	case 'f', 'u':
		for n := 0; n <= 1; n++ {
			if s, ok := try(n, true); ok {
				return s, true
			}
		}
		return nil, false
	case 'F', 'U':
		for n := 0; n <= len(argv); n++ {
			if s, ok := try(n, true); ok {
				return s, true
			}
		}
		return nil, false
	case 'i':
		if len(argv) >= 2 && argv[0] == "--icon" {
			if s, ok := try(2, false); ok {
				return s, true
			}
		}
		return try(0, false)
	case 'c':
		return literal(append([]string{e.name}, e.names...)...)
	case 'k':
		return literal(e.path)
	default:
		return try(0, false)
	}
	if len(argv) == 0 {
		return nil, false
	}
	if !strings.Contains(a.text, "%") {
		if argv[0] != a.text {
			return nil, false
		}
		return try(1, false)
	}
	re, n, err := embeddedRE(e, a.text, pos == sh)
	if err != nil {
		return nil, false
	}
	m := re.FindStringSubmatch(argv[0])
	if m == nil {
		return nil, false
	}
	rest, ok := matchArgs(e, pos+1, argv[1:])
	if !ok {
		return nil, false
	}
	var sup []string
	for i := 1; i <= n; i++ {
		if m[i] == "" {
			continue
		}
		if pos != sh {
			sup = append(sup, m[i])
			continue
		}
		for _, q := range shellQuotedList.FindAllString(m[i], -1) {
			v := shellUnquote(q)
			if strings.ContainsAny(v, "\"\\$`") {
				return nil, false
			}
			sup = append(sup, v)
		}
	}
	return append(sup, rest...), true
}

// shellQuotedRE matches one shellQuote result, and shellListRE one or
// more separated by spaces (GLib's %F and %U).
const (
	shellQuotedRE = `'(?:[^']|'\\'')*'`
	shellListRE   = `(` + shellQuotedRE + `(?: ` + shellQuotedRE + `)*)`
)

var shellQuotedList = regexp.MustCompile(shellQuotedRE)

// embeddedRE turns an argument with field codes inside it into a
// pattern: file and URL codes capture (in a shell's command string, a
// single-quoted string), %c and %k match their values. The text comes
// from a desktop file, so a pattern that doesn't compile (text that is
// not UTF-8) is an error, which the caller takes for no match.
func embeddedRE(e deskEntry, t string, shell bool) (*regexp.Regexp, int, error) {
	var b strings.Builder
	b.WriteString("^")
	n := 0
	lit := 0
	quote := func(vals ...string) string {
		var alt []string
		for _, v := range vals {
			if shell {
				v = shellQuote(v)
			}
			alt = append(alt, regexp.QuoteMeta(v))
		}
		return "(?:" + strings.Join(alt, "|") + ")"
	}
	for i := 0; i < len(t); i++ {
		if t[i] != '%' || i+1 == len(t) {
			continue
		}
		b.WriteString(regexp.QuoteMeta(t[lit:i]))
		i++
		switch t[i] {
		case '%':
			b.WriteString("%")
		case 'f', 'F', 'u', 'U':
			if shell {
				b.WriteString(shellListRE + "?")
			} else {
				b.WriteString("(.*)")
			}
			n++
		case 'c':
			b.WriteString(quote(append([]string{e.name}, e.names...)...))
		case 'k':
			b.WriteString(quote(e.path))
		}
		lit = i + 1
	}
	b.WriteString(regexp.QuoteMeta(t[lit:]))
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	return re, n, err
}

// shellUnquoteWord returns the shell word w with its quotes and
// backslashes removed as a POSIX shell removes them, expansions left as
// they are: the word a shell passes on when w has no expansion.
func shellUnquoteWord(w string) string {
	var b strings.Builder
	for i := 0; i < len(w); i++ {
		switch c := w[i]; {
		case c == '\\' && i+1 < len(w):
			i++
			b.WriteByte(w[i])
		case c == '\'':
			j := strings.IndexByte(w[i+1:], '\'')
			if j < 0 {
				b.WriteString(w[i+1:])
				return b.String()
			}
			b.WriteString(w[i+1 : i+1+j])
			i += j + 1
		case c == '"':
			for i++; i < len(w) && w[i] != '"'; i++ {
				if w[i] == '\\' && i+1 < len(w) && strings.IndexByte("$`\"\\\n", w[i+1]) >= 0 {
					i++
				}
				b.WriteByte(w[i])
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// refersPositional reports whether the shell word w expands a positional
// parameter or $0 ($0, $1, ${1}, $@, $*) outside single quotes.
func refersPositional(w string) bool {
	single, double := false, false
	for i := 0; i < len(w); i++ {
		switch c := w[i]; {
		case single:
			single = c != '\''
		case c == '\\':
			i++
		case c == '"':
			double = !double
		case c == '\'' && !double:
			single = true
		case c == '$' && positionalRE.MatchString(w[i:min(i+3, len(w))]):
			return true
		}
	}
	return false
}
