package cli

// Reading a desktop file's Exec line the way the desktop entry
// specification (version 1.5, "The Exec key") describes it: parsing it
// into arguments, expanding its field codes for the files open-url
// passes to a handler, and matching a command line GLib built from it
// to tell the caller's files and URLs from the template's fixed
// arguments. The shell rules are in desktopexec_shell.go and the
// matching in desktopexec_match.go.

import (
	"errors"
	"strings"
)

// unescapeValue undoes the general escapes of a desktop file string
// value: \s, \n, \t, \r and \\. Any other backslash stays as it is, for
// the Exec quoting rules to read.
func unescapeValue(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case 's':
			b.WriteByte(' ')
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i+1])
		}
		i++
	}
	return b.String()
}

// execArg is one argument of an Exec template. quoted arguments never
// hold field codes that expand to several arguments.
type execArg struct {
	text   string
	quoted bool
}

var errExecQuote = errors.New("unterminated quote in Exec")

// splitExec splits an Exec value (already unescaped by unescapeValue)
// into arguments: separated by spaces, an argument in double quotes may
// hold spaces, and inside quotes a backslash escapes ", `, $ and \.
func splitExec(s string) ([]execArg, error) {
	var out []execArg
	var cur strings.Builder
	in, quoted, started := false, false, false
	flush := func() {
		if started {
			out = append(out, execArg{cur.String(), quoted})
		}
		cur.Reset()
		quoted, started = false, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case in && c == '\\' && i+1 < len(s) && strings.IndexByte("\"`$\\", s[i+1]) >= 0:
			cur.WriteByte(s[i+1])
			i++
		case c == '"':
			in = !in
			quoted, started = true, true
		case !in && (c == ' ' || c == '\t' || c == '\n'):
			flush()
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	if in {
		return nil, errExecQuote
	}
	flush()
	return out, nil
}

// deskEntry is what open-url uses from a desktop file.
type deskEntry struct {
	path string    // where the file is (%k)
	name string    // unlocalised Name (%c)
	icon string    // Icon (%i)
	exec []execArg // the parsed Exec, nil without one
	dir  string    // Path, the working directory, or ""
	// names are Name and every localised Name[...]: GLib's %c is the
	// name in the caller's locale.
	names []string
	// terminal is Terminal=true: GLib puts a terminal emulator in front.
	terminal bool
}

// handlerFile is one local file the caller asked a handler to open.
type handlerFile struct {
	path string // absolute path, for %f and %F
	uri  string // a file: URI of path, for %u and %U
}

// fieldCode returns the code letter when a is exactly one field code.
func fieldCode(a execArg) byte {
	if !a.quoted && len(a.text) == 2 && a.text[0] == '%' && a.text[1] != '%' {
		return a.text[1]
	}
	return 0
}

// isFileCode reports whether c is one of the file and URL codes.
func isFileCode(c byte) bool { return c == 'f' || c == 'F' || c == 'u' || c == 'U' }

// fileCodes counts the file and URL codes in the template, standalone
// or inside an argument.
func fileCodes(exec []execArg) int {
	n := 0
	for _, a := range exec {
		t := a.text
		for i := 0; i+1 < len(t); i++ {
			if t[i] == '%' {
				if isFileCode(t[i+1]) {
					n++
				}
				i++
			}
		}
	}
	return n
}

// hasListCode reports whether the template takes several files at once:
// a %F or %U argument, or one standing alone in a shell's command string.
func hasListCode(exec []execArg) bool {
	for _, a := range exec {
		if c := fieldCode(a); c == 'F' || c == 'U' {
			return true
		}
	}
	if sh := shellCommand(exec); sh >= 0 {
		for _, c := range shellCodes(exec[sh].text) {
			if c.code == 'F' || c.code == 'U' {
				return true
			}
		}
	}
	return false
}

func argTexts(exec []execArg) []string {
	args := make([]string, len(exec))
	for i, a := range exec {
		args[i] = a.text
	}
	return args
}

// expandExec returns the command line for e with files, per the
// specification: %f and %u take the first file (open-url runs the
// handler once per file when the template has no list code), %F and %U
// all of them, %i becomes --icon ICON when the entry has an icon, %c the
// name, %k the desktop file's path and %% a %. Deprecated codes (%d,
// %D, %n, %N, %v, %m) and unknown ones are dropped. A code inside a
// longer argument is replaced in place; there %F and %U take the first
// file only. A file is never spliced into a shell's command string: a
// code alone there becomes "$1" (%f, %u) or "$@" (%F, %U), and sh and
// the files follow the string as the shell's arguments. Every other
// shape execShape refuses, and so does every command line that
// checkShellData refuses.
func expandExec(e deskEntry, files []handlerFile) ([]string, error) {
	out, _, err := expandExecSrc(e, files)
	return out, err
}

// argSource says where a word of an expanded command line came from.
type argSource uint8

const (
	srcTemplate argSource = iota // the Exec line or the desktop file (%c, %i, %k)
	srcData                      // a caller's file or URL, the whole word
	srcJoined                    // a caller's file or URL joined to template text
)

// expandExecSrc is expandExec that also returns, for each word of the
// command line, where it came from.
func expandExecSrc(e deskEntry, files []handlerFile) ([]string, []argSource, error) {
	if err := execShape(e.exec); err != nil {
		return nil, nil, err
	}
	var out []string
	var src []argSource
	add := func(s argSource, w ...string) {
		out = append(out, w...)
		for range w {
			src = append(src, s)
		}
	}
	sh := shellCommand(e.exec)
	first := func(code byte) string {
		if len(files) == 0 {
			return ""
		}
		if code == 'f' || code == 'F' {
			return files[0].path
		}
		return files[0].uri
	}
	pick := func(code byte) []string {
		var v []string
		for _, f := range files {
			if code == 'f' || code == 'F' {
				v = append(v, f.path)
			} else {
				v = append(v, f.uri)
			}
		}
		if code == 'f' || code == 'u' {
			v = v[:min(1, len(v))]
		}
		return v
	}
	var positional []string
	for i, a := range e.exec {
		code := fieldCode(a)
		if i == sh {
			code = 0
		}
		switch code {
		case 0:
		case 'f', 'u', 'F', 'U':
			add(srcData, pick(code)...)
			continue
		case 'i':
			if e.icon != "" {
				add(srcTemplate, "--icon", e.icon)
			}
			continue
		case 'c':
			add(srcTemplate, e.name)
			continue
		case 'k':
			add(srcTemplate, e.path)
			continue
		default:
			continue
		}
		s := srcTemplate
		quote := func(s string) string {
			if i == sh {
				return shellQuote(s)
			}
			return s
		}
		var b strings.Builder
		t := a.text
		for j := 0; j < len(t); j++ {
			if t[j] != '%' || j+1 == len(t) {
				b.WriteByte(t[j])
				continue
			}
			j++
			switch t[j] {
			case '%':
				b.WriteByte('%')
			case 'f', 'F', 'u', 'U':
				switch {
				case len(files) == 0:
				case i != sh:
					b.WriteString(first(t[j]))
					s = srcJoined
					if len(t) == 2 {
						s = srcData // a quoted "%f"
					}
				case t[j] == 'f' || t[j] == 'u':
					b.WriteString(`"$1"`)
					positional = pick(t[j])
				default:
					b.WriteString(`"$@"`)
					positional = pick(t[j])
				}
			case 'c':
				b.WriteString(quote(e.name))
			case 'k':
				b.WriteString(quote(e.path))
			}
		}
		add(s, b.String())
		if i == sh && positional != nil {
			add(srcTemplate, "sh")
			add(srcData, positional...)
		}
	}
	if err := checkShellData(out, src); err != nil {
		return nil, nil, err
	}
	return out, src, nil
}
