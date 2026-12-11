package cli

// Exec lines that run a shell. A file name a caller supplies must reach
// the program as one argument and never be read by a shell as code.
// This file recognises shells and their options, passes field codes in
// a -c command string as positional parameters, and checks the expanded
// command line before it runs.

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// posixShells are the shells whose -c command string open-url passes
// files to as positional parameters.
var posixShells = []string{"sh", "bash", "rbash", "dash", "zsh", "rzsh", "ksh", "rksh", "ksh93", "ksh88", "mksh", "lksh",
	"pdksh", "oksh", "loksh", "posh", "yash", "ash", "hush", "bosh", "pbosh", "osh", "mrsh", "gash", "brush"}

// otherShells take a command string open-url can't rewrite; a file code
// inside one of their arguments is refused.
var otherShells = []string{"fish", "csh", "bsd-csh", "tcsh", "busybox", "es", "rc", "nu", "elvish", "xonsh", "pwsh", "ysh"}

// shellVariantRE splits a program name into a shell name and the
// version or -static that builds and packages put after it (bash5,
// zsh-5.9, ksh2020, bash-static, sh5).
var shellVariantRE = regexp.MustCompile(`^(.+?)(?:-?[0-9][0-9.]*)?(?:-static)?$`)

// shellName returns the shell in posixShells or otherShells that the
// word t names by its base name, as listed or with a version or -static
// after it, or "" for none. A shell installed under another name can't
// be told from the words.
func shellName(t string) string {
	n := baseName(t)
	if slices.Contains(posixShells, n) || slices.Contains(otherShells, n) {
		return n
	}
	if m := shellVariantRE.FindStringSubmatch(n); m != nil && m[1] != n {
		if slices.Contains(posixShells, m[1]) || slices.Contains(otherShells, m[1]) {
			return m[1]
		}
	}
	return ""
}

// isPosixShell and isOtherShell report whether the word t names a shell
// of posixShells or of otherShells (shellName).
func isPosixShell(t string) bool { return slices.Contains(posixShells, shellName(t)) }

func isOtherShell(t string) bool { return slices.Contains(otherShells, shellName(t)) }

// bashLongOptions are the long options bash reads with one dash as with
// two (-rcfile FILE is --rcfile FILE), in the words before its first
// short option.
var bashLongOptions = []string{"debug", "debugger", "dump-po-strings", "dump-strings", "help", "init-file", "login",
	"noediting", "noprofile", "norc", "posix", "pretty-print", "protected", "rcfile", "restricted", "verbose",
	"version", "wordexp"}

// shellChars are the blanks and the characters a shell or an
// interpreter reads as syntax. A file or URL code inside a longer
// argument that holds one of them is refused (execShape): `--file=%f`
// passes, `python3 -c "run('%f')"` does not.
const shellChars = " \t\n\r|&;<>()$`\\\"'*?[]{}!#~"

// shellCommand returns the index in exec of a shell's command string
// (`sh -c "app %f"`, `env A=1 bash -lc ...`), or -1.
func shellCommand(exec []execArg) int {
	return shellCmdIndex(argTexts(exec))
}

// innerIndex returns the index of the program the launch wrappers at
// the front of args run (unwrap, with exec), or -1 when an env -S
// string was split on the way (env rewrites its words).
func innerIndex(args []string) int {
	inner, split := unwrap(args, true)
	if split || len(inner) == 0 || len(inner) > len(args) || !slices.Equal(inner, args[len(args)-len(inner):]) {
		return -1
	}
	return len(args) - len(inner)
}

// shellCmdIndex is shellCommand for a command line.
func shellCmdIndex(args []string) int {
	off := innerIndex(args)
	if off < 0 || !isPosixShell(args[off]) {
		return -1
	}
	cmd, _, ok := shellOptions(args, off)
	if !ok {
		return -1
	}
	return cmd
}

// shellOptions reads the options of the POSIX shell args[j] as dash and
// bash read them, and returns the index of its -c command string (-1
// without -c) and of its first operand (the command string, or the
// script; len(args) when there is none). Both shells keep reading
// options after the -c word: short clusters (-x, +e, -ec), -o and +o
// with the next word as their value, and a -- or lone - that ends the
// options, so `sh -c -- STR` and `sh -c -o posix STR` run STR.
//
// ok is false for a shape the shells read differently or open-url
// doesn't model:
//
//   - -O and +O outside bash (dash refuses them, zsh's -O takes no
//     value);
//   - o or O inside a cluster but last (zsh takes the rest of the word
//     as the value, dash and bash the next word);
//   - -s (zsh then makes the first argument after the string $1, not
//     $0);
//   - a lone +, a + cluster with c, or a character in a cluster that
//     isn't a letter;
//   - a long option anywhere but before bash's short options (after them
//     bash and dash refuse it, zsh reads --login and --emulate its own
//     way);
//   - a bash long option with one dash before the short options of bash
//     or sh (bash reads -rcfile FILE as --rcfile FILE, dash as a cluster
//     with c);
//   - T or R in a cluster for any shell but bash (mksh's -T and ksh93's
//     -R take the next word as their value, and sh may be either).
func shellOptions(args []string, j int) (cmd, operand int, ok bool) {
	n := shellName(args[j])
	bash := n == "bash" || n == "rbash"
	dashC, short := false, false
	for i := j + 1; i < len(args); i++ {
		t := args[i]
		switch {
		case !short && (bash || n == "sh") && len(t) > 1 && t[0] == '-' && slices.Contains(bashLongOptions, t[1:]):
			return -1, i, false
		case t == "--" || t == "-":
			if dashC && i+1 < len(args) {
				return i + 1, i + 1, true
			}
			return -1, i + 1, true
		case strings.HasPrefix(t, "--"):
			if !bash || short {
				return -1, i, false
			}
			if t == "--rcfile" || t == "--init-file" {
				i++ // the option's value
			}
		case len(t) >= 2 && (t[0] == '-' || t[0] == '+'):
			short = true
			v := i
			for k := 1; k < len(t); k++ {
				switch c := t[k]; {
				case c == 'o' || c == 'O' && bash:
					if k != len(t)-1 || v != i {
						return -1, i, false
					}
					v = i + 1 // the option's value
				case c == 'c' && t[0] == '-':
					dashC = true
				case c == 'c' || c == 's' || c == 'O' || (c == 'T' || c == 'R') && !bash:
					return -1, i, false
				case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
				default:
					return -1, i, false
				}
			}
			i = v
		case t == "+":
			return -1, i, false
		default:
			if dashC {
				return i, i, true
			}
			return -1, i, true
		}
	}
	return -1, len(args), true
}

// shellQuote quotes s for a POSIX shell, as GLib's g_shell_quote does.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellUnquote undoes shellQuote.
func shellUnquote(s string) string {
	return strings.ReplaceAll(s[1:len(s)-1], `'\''`, "'")
}

// shellCode is a file or URL field code in a shell's command string, at
// byte i. alone is true when it stands alone as an unquoted shell word.
type shellCode struct {
	i     int
	code  byte
	alone bool
}

// shellCodes finds the file and URL codes in the shell command string s
// and tells, with a scan of the shell's quoting, whether each stands
// alone as a word: outside every quote, $'...', backtick and $(...),
// not escaped, with a blank or the start before it and a blank, the end,
// ;, &, | or ) after it.
func shellCodes(s string) []shellCode {
	free := shellFree(s)
	blank := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' }
	var out []shellCode
	for i := 0; i+1 < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		c := s[i+1]
		if isFileCode(c) {
			alone := free[i] && free[i+1] &&
				(i == 0 || free[i-1] && blank(s[i-1])) &&
				(i+2 == len(s) || free[i+2] && (blank(s[i+2]) || strings.IndexByte(";&|)", s[i+2]) >= 0))
			out = append(out, shellCode{i, c, alone})
		}
		i++
	}
	return out
}

// shellFree scans the quoting of the shell command string s: free[i] is
// true when byte i is outside every quote, $'...', backtick and $(...),
// and not escaped.
func shellFree(s string) []bool {
	free := make([]bool, len(s))
	var stack []byte
	top := func() byte {
		if len(stack) == 0 {
			return 0
		}
		return stack[len(stack)-1]
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		t := top()
		free[i] = t == 0
		switch t {
		case '\'':
			if c == '\'' {
				stack = stack[:len(stack)-1]
			}
			continue
		case 'D': // $'...'
			if c == '\\' {
				i++
			} else if c == '\'' {
				stack = stack[:len(stack)-1]
			}
			continue
		case '"':
			switch {
			case c == '\\':
				i++
			case c == '"':
				stack = stack[:len(stack)-1]
			case c == '`':
				stack = append(stack, '`')
			case c == '$' && i+1 < len(s) && s[i+1] == '(':
				stack = append(stack, '(')
				i++
			}
			continue
		case '`':
			switch c {
			case '\\':
				i++
			case '`':
				stack = stack[:len(stack)-1]
			}
			continue
		}
		// Outside quotes, or inside $(...).
		switch {
		case c == '\\':
			free[i] = false
			i++
		case c == '\'' || c == '"' || c == '`':
			free[i] = false
			stack = append(stack, c)
		case c == '$' && i+1 < len(s) && s[i+1] == '\'':
			free[i] = false
			stack = append(stack, 'D')
			i++
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			free[i] = false
			stack = append(stack, '(')
			i++
		case t == '(' && c == '(':
			stack = append(stack, '(')
		case t == '(' && c == ')':
			stack = stack[:len(stack)-1]
		}
	}
	return free
}

// dashCWord reports whether t is a short option cluster with c and no
// option that takes a value (-c, -lc, -ec), the word right before the
// command string when no other option sits between them.
func dashCWord(t string) bool {
	return len(t) >= 2 && t[0] == '-' && t[1] != '-' && strings.IndexByte(t, 'c') > 0 && !strings.ContainsAny(t, "oO")
}

// commandOption reports whether t may be an option that gives another
// shell a command string: a short cluster or long option holding a c
// (-c, -ec, -C, -Command, --command, --init-command).
func commandOption(t string) bool {
	return len(t) >= 2 && (t[0] == '-' || t[0] == '+') && strings.ContainsAny(strings.TrimLeft(t, "-+"), "cC")
}

// shellReads returns why a file or URL code standing alone at args[i]
// would be read by a shell as code or as one of its options, or "". Each
// shell name in args[off:i] counts, the program and any word an unknown
// wrapper may run: for a POSIX shell (shellOptions) the code must come
// after the shell's first operand, or be that operand without -c (the
// script, `sh %f`), and the options before it must be ones dash and bash
// read alike; for another shell no option holding a c may come between
// the name and the code. The code alone as the recognised command string
// is not checked here; expandExec passes it as "$1".
func shellReads(args []string, off, i int) string {
	for j := off; j < i; j++ {
		n := shellName(args[j])
		switch {
		case isPosixShell(args[j]):
			cmd, operand, ok := shellOptions(args, j)
			switch {
			case !ok:
				return "a file code after options of the shell " + n + " that open-url can't read for certain"
			case i == cmd:
				return "a file code as the -c string of a shell open-url can't rewrite"
			case i < operand:
				return "a file code among the options of the shell " + n
			case slices.ContainsFunc(args[j+1:operand], hasCode) || j > off && operand < i && hasCode(args[operand]):
				return "a field code among the options or as the operand of the shell " + n + ", which may expand to an option"
			}
		case isOtherShell(args[j]):
			if slices.ContainsFunc(args[j+1:i], commandOption) {
				return "a file code after the command option of the shell " + n
			}
			if slices.ContainsFunc(args[j+1:i], hasCode) {
				return "a field code among the arguments of the shell " + n + ", which may expand to an option"
			}
		}
	}
	return ""
}

// isShellName reports whether the base name of t is a shell open-url
// knows.
func isShellName(t string) bool { return shellName(t) != "" }

// hasCode reports whether t holds a field code other than %%.
func hasCode(t string) bool {
	for i := 0; i+1 < len(t); i++ {
		if t[i] == '%' {
			if t[i+1] != '%' {
				return true
			}
			i++
		}
	}
	return false
}

// leadingOtherCode reports whether t starts with a field code other
// than a file or URL code and %%.
func leadingOtherCode(t string) bool {
	return len(t) >= 2 && t[0] == '%' && t[1] != '%' && !isFileCode(t[1])
}

// errShellShape is the refusal for a file or URL code that a shell
// would read as part of its syntax.
type errShellShape struct{ why string }

func (e errShellShape) Error() string { return e.why }

// execShape checks that no file or URL code in the template can become
// shell or interpreter syntax. It refuses a code:
//
//   - in a launch wrapper's arguments or under env -S;
//   - inside any argument of a shell open-url can't rewrite;
//   - in a POSIX shell's command string anywhere but alone as an
//     unquoted word, or with arguments after the string;
//   - inside any other longer argument that holds a blank or a shell
//     character (shellChars), whatever the program, since an unknown
//     wrapper or an interpreter may run it as code;
//   - alone where a shell reads code or options (shellReads): the -c
//     string of a shell other than the recognised one (behind an
//     unknown wrapper, or fish), wherever its options put it, or after
//     options of a POSIX shell that dash and bash don't read alike;
//   - alone as the recognised command string with options between it
//     and the -c word (`sh -c -- %f`), which GLib passes to the shell
//     as code.
//
// With any file code it also refuses another field code among a shell's
// options or at the start of its first operand or command string, since
// that code may expand to nothing or to an option (`sh -c %d %f`,
// `sh %d -c %f`, `sh %c %f` with the name "-c", `mywrap sh -c %c %f`
// with the name "--").
//
// A code alone in the recognised command string is allowed: expandExec
// passes it as a positional parameter. These rules decide the rewrite
// and the error messages; checkShellData, run on the expanded command
// line, is the check that holds whatever the template looks like.
func execShape(exec []execArg) error {
	if fileCodes(exec) == 0 {
		return nil
	}
	args := argTexts(exec)
	off := innerIndex(args)
	if off < 0 {
		return errShellShape{"a file code with env -S, which splits its string into a command line"}
	}
	for _, a := range exec[:off+1] {
		if hasCode(a.text) {
			return errShellShape{"a field code in the program or a launch wrapper's arguments"}
		}
	}
	prog := shellName(args[off])
	if prog == "" {
		prog = baseName(args[off])
	}
	sh := shellCmdIndex(args)
	// A field code among a shell's options, or at the start of its
	// command string, may expand to an option (%c to "--", %d to
	// nothing) and move the file into the command string's place.
	// A word starting with such a code as the shell's first operand may
	// expand to nothing or to an option, and make what follows it the
	// shell's options or its -c string (`sh %d -c %f`, `sh %c %f` with
	// the name "-c").
	if isPosixShell(args[off]) {
		if _, operand, ok := shellOptions(args, off); ok {
			if slices.ContainsFunc(args[off+1:min(operand, len(args))], hasCode) {
				return errShellShape{"a field code among the options of the shell " + prog + ", which may expand to an option"}
			}
			if operand < len(args) && leadingOtherCode(args[operand]) {
				return errShellShape{"a field code as the first operand of the shell " + prog + ", which may expand to nothing or to an option"}
			}
		}
	}
	if sh >= 0 && leadingOtherCode(args[sh]) {
		return errShellShape{"a field code at the start of the shell command string, which may expand to an option"}
	}
	for i, a := range exec[off:] {
		i += off
		if fileCodes([]execArg{a}) == 0 {
			continue
		}
		if isFileCode(fieldCode(a)) && i != sh {
			if why := shellReads(args, off, i); why != "" {
				return errShellShape{why}
			}
			continue
		}
		if i == sh && isFileCode(fieldCode(a)) && !dashCWord(args[i-1]) {
			return errShellShape{"a file code as a shell's command string after options that follow -c"}
		}
		if i != sh {
			if isShellName(args[off]) {
				return errShellShape{"a file code inside an argument of the shell " + prog}
			}
			if strings.ContainsAny(a.text, shellChars) {
				return errShellShape{"a file code inside the argument " + strconv.Quote(a.text) + ", which holds a blank or a shell character"}
			}
			continue
		}
		for _, c := range shellCodes(a.text) {
			if !c.alone {
				return errShellShape{"a file code inside quotes, $(...), backticks or other text in the shell command string"}
			}
		}
		if i+1 < len(exec) {
			return errShellShape{"a file code in a shell command string followed by more arguments"}
		}
	}
	return nil
}

// checkShellData checks the command line that runs, argv, with src
// saying where each word came from (expandExecSrc), so that whatever the
// template looked like a caller's file or URL is never a shell's code.
//
// Every word whose base name is a shell (shellName: bash, bash-static,
// zsh-5.9) is read as that shell, at any position, also as an argument
// of some other program or an unknown wrapper, which may run it (a
// refusal there is the cost of not knowing what the program does with
// its arguments).
//
// For a POSIX shell its options are read from the real words
// (shellOptions). A caller word is an error when it is the shell's -c
// string or one of its options or their values, or follows options that
// dash and bash don't read alike. It is allowed after the -c string (the
// $0 slot and the positional parameters) and, without -c, as the script
// and its arguments. For another shell (fish, csh, busybox and the like)
// a caller word is an error after an option holding a c or another
// caller word, or when it starts with - or +.
//
// When flatpak run's --command is a shell, the words after the app id
// are read as that shell's arguments (flatpakShellArgs), and a caller
// word is an error when flatpak's options can't be read for certain. A
// -c string that refers to $0 or the positional parameters (`app "$1"`)
// is read the same way for shells and eval inside it, and for a
// parameter as a command word with an option holding a c after it
// (`"$0" -c "$1"`) (checkCommandString).
func checkShellData(argv []string, src []argSource) error {
	if len(src) != len(argv) {
		return errShellShape{"a command line whose words can't be told from the file names"}
	}
	return checkWords(argv, func(i int) bool { return src[i] != srcTemplate }, false, 0)
}

// checkWords is checkShellData for words where data(i) tells whether
// word i holds caller data. inner is true for the words of a command
// string, whose quotes are shell syntax and are dropped before a word
// is read as a name or an option; depth bounds the command strings read
// inside command strings. The words after a -c string are the shell's
// $0 and positional parameters; $0 is not read as a program unless the
// string refers to it.
func checkWords(words []string, data func(i int) bool, inner bool, depth int) error {
	plain := func(w string) string {
		if inner {
			return shellUnquoteWord(w)
		}
		return w
	}
	dataAfter := func(j int) int {
		for i := j + 1; i < len(words); i++ {
			if data(i) {
				return i
			}
		}
		return -1
	}
	opts := make([]string, len(words))
	for i, w := range words {
		opts[i] = plain(w)
	}
	skip := -1
	for j := range words {
		if j == skip {
			continue
		}
		n := shellName(opts[j])
		switch {
		case baseName(opts[j]) == "eval":
			if dataAfter(j) >= 0 {
				return errShellShape{"a file name after eval in the command line"}
			}
		case inner && paramWordRE.MatchString(opts[j]):
			// A parameter as a command word ("$0" -c "$1", "$SHELL" -c ...)
			// may name a shell; with an option holding a c after it and a
			// file name after that, the file may be its command string.
			for k := j + 1; k < len(words); k++ {
				if commandOption(opts[k]) && dataAfter(k) >= 0 {
					return errShellShape{"a file name after a command option of a program a shell parameter names, in a shell command string"}
				}
			}
		case baseName(opts[j]) == "flatpak":
			if dataAfter(j) < 0 || !flatpakShell(opts[j+1:]) {
				continue
			}
			sub, ok := flatpakShellArgs(opts, j)
			if !ok {
				return errShellShape{"a file name after flatpak with a shell as --command and options open-url can't read for certain"}
			}
			if depth >= 3 {
				return errShellShape{"shell command strings nested too deep to read"}
			}
			// The shell's command line: its name, then the words after
			// the app id.
			_, shell, _ := strings.Cut(opts[sub[0]], "=")
			subWords := []string{shell}
			for _, k := range sub[1:] {
				subWords = append(subWords, opts[k])
			}
			if err := checkWords(subWords, func(i int) bool { return data(sub[i]) }, false, depth+1); err != nil {
				return err
			}
		case isPosixShell(opts[j]):
			first := dataAfter(j)
			if first < 0 {
				continue
			}
			cmd, operand, ok := shellOptions(opts, j)
			switch {
			case !ok:
				return errShellShape{"a file name after options of the shell " + n + " that open-url can't read for certain"}
			case first < operand:
				return errShellShape{"a file name among the options of the shell " + n + " in the command line"}
			case first == cmd:
				return errShellShape{"a file name as or inside the -c string of the shell " + n + " in the command line"}
			case cmd >= 0:
				if depth >= 3 {
					return errShellShape{"shell command strings nested too deep to read"}
				}
				if err := checkCommandString(opts[cmd], depth+1); err != nil {
					return err
				}
				if !strings.Contains(words[cmd], "$0") && !strings.Contains(words[cmd], "${0") {
					skip = cmd + 1
				}
			}
		case isOtherShell(opts[j]):
			for i := j + 1; i < len(words); i++ {
				if !data(i) {
					continue
				}
				t := opts[i]
				if slices.ContainsFunc(opts[j+1:i], commandOption) || dataAfter(j) < i || t != "" && (t[0] == '-' || t[0] == '+') {
					return errShellShape{"a file name among the arguments of the shell " + n + " in the command line"}
				}
			}
		}
	}
	return nil
}

// flatpakShell reports whether the words after flatpak give --command a
// shell (--command=bash, --command sh): flatpak run then passes the words
// after the app id to that shell.
func flatpakShell(words []string) bool {
	for i, w := range words {
		if v, ok := strings.CutPrefix(w, "--command="); ok && isShellName(v) {
			return true
		}
		if w == "--command" && i+1 < len(words) && isShellName(words[i+1]) {
			return true
		}
	}
	return false
}

// flatpakShellArgs reads `flatpak [options] run [options] APPID ARGS`
// at words[j] as flatpak reads it (every option in one word, the first
// word without a leading - the app id) and returns the index of the
// --command=SHELL word and then those of ARGS, the words flatpak passes
// to the shell, without the @@ and @@u markers of --file-forwarding. ok
// is false for what flatpak or a later flatpak may read another way: no
// run, --command or another option of flatpakValueOpts with its value in
// the next word, a --, two --command options, or no app id.
func flatpakShellArgs(words []string, j int) (sub []int, ok bool) {
	i := j + 1
	for i < len(words) && strings.HasPrefix(words[i], "-") {
		i++ // flatpak's own options (-v, --verbose)
	}
	if i == len(words) || words[i] != "run" {
		return nil, false
	}
	cmd, forward := -1, false
	for i++; i < len(words) && strings.HasPrefix(words[i], "-"); i++ {
		w := words[i]
		switch {
		case w == "--" || slices.Contains(flatpakValueOpts, w):
			return nil, false
		case strings.HasPrefix(w, "--command=") && cmd >= 0:
			return nil, false // the last one counts
		case strings.HasPrefix(w, "--command="):
			cmd = i
		case w == "--file-forwarding":
			forward = true
		}
	}
	if cmd < 0 || i == len(words) {
		return nil, false
	}
	sub = []int{cmd}
	for i++; i < len(words); i++ {
		if forward && (words[i] == "@@" || words[i] == "@@u") {
			continue
		}
		sub = append(sub, i)
	}
	return sub, true
}

// positionalRE matches a reference to a shell's positional parameters
// or $0 ($0, $1, ${1}, $@, $*), the caller's files when a -c string is
// followed by them.
var positionalRE = regexp.MustCompile(`\$(\{?[0-9@*])`)

// paramWordRE matches a shell word that is one parameter expansion and
// nothing else ($0, $1, $@, $SHELL, ${X}), with its quotes removed.
var paramWordRE = regexp.MustCompile(`^\$(?:[0-9@*#?!$-]|[A-Za-z_][A-Za-z_0-9]*|\{[^}]*\})$`)

// checkCommandString reads a POSIX shell's -c string s that refers to
// the positional parameters, as checkWords reads a command line: its
// words split on blanks and ; & | ( ) outside every quote, a word that
// refers to a positional parameter counts as caller data. A shell name
// or eval inside quotes, $(...) or backticks is an error, since those
// are not split into words here.
func checkCommandString(s string, depth int) error {
	if !positionalRE.MatchString(s) {
		return nil
	}
	free := shellFree(s)
	var words []string
	start := -1
	for i := 0; i <= len(s); i++ {
		sep := i == len(s) || free[i] && strings.IndexByte(" \t\n;&|()", s[i]) >= 0
		switch {
		case sep && start >= 0:
			words = append(words, s[start:i])
			start = -1
		case !sep && start < 0:
			start = i
		}
	}
	for _, w := range words {
		if !strings.ContainsAny(w, "\"'`$") {
			continue
		}
		for _, f := range shellNameRE.FindAllStringIndex(w, -1) {
			if f[0] > 0 { // inside the word, not its command name
				return errShellShape{"a shell or eval inside quotes, $(...) or backticks in a shell command string that gets a file name"}
			}
		}
	}
	return checkWords(words, func(i int) bool { return refersPositional(words[i]) }, true, depth)
}

// shellNameRE matches a shell name (also with a version or -static after
// it, as shellName reads it) or eval as a word, after a blank, a quote, a
// slash or the start of text.
var shellNameRE = regexp.MustCompile(`(?:^|[\s"'` + "`" + `(/])(?:(?:` + strings.Join(slices.Concat(posixShells, otherShells), "|") +
	`)(?:-?[0-9][0-9.]*)?(?:-static)?|eval)(?:$|[\s"'` + "`" + `);&|])`)
