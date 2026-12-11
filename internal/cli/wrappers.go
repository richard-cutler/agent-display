package cli

// Reading the launch wrappers at the front of a command line (env, nice,
// timeout and the others that only start their argument) the way their
// own option parsers do, so the program they run is found also when
// short options are combined (`env -iu NAME`) or a long option takes
// its value as the next word (`stdbuf --output L`).

import (
	"path/filepath"
	"strconv"
	"strings"
)

// How a wrapper option takes a value.
const (
	argNone     = iota
	argRequired // the rest of a short option's word, the next word, or after = for a long option
	argOptional // only after = for a long option
)

// wrapOpt is one option of a wrapper. short is 0 for a long-only
// option, long "" for a short-only one. noRun is an option after which
// the wrapper runs no command (--help, or acting on a running process).
type wrapOpt struct {
	short byte
	long  string
	arg   int
	noRun bool
}

// wrapperOpts are the options of the wrappers unwrapArgv looks through,
// from their usage text: GNU coreutils 9.7 (env, nice, nohup, stdbuf,
// timeout), util-linux 2.41 (ionice, setsid, chrt, taskset) and the
// shell builtin exec (bash).
var wrapperOpts = map[string][]wrapOpt{
	"env": {{'a', "argv0", argRequired, false}, {'i', "ignore-environment", argNone, false}, {'0', "null", argNone, false},
		{'u', "unset", argRequired, false}, {'C', "chdir", argRequired, false}, {'S', "split-string", argRequired, false},
		{'v', "debug", argNone, false}, {0, "block-signal", argOptional, false}, {0, "default-signal", argOptional, false},
		{0, "ignore-signal", argOptional, false}, {0, "list-signal-handling", argNone, false},
		{0, "help", argNone, true}, {0, "version", argNone, true}},
	"nice":  {{'n', "adjustment", argRequired, false}, {0, "help", argNone, true}, {0, "version", argNone, true}},
	"nohup": {{0, "help", argNone, true}, {0, "version", argNone, true}},
	"stdbuf": {{'i', "input", argRequired, false}, {'o', "output", argRequired, false}, {'e', "error", argRequired, false},
		{0, "help", argNone, true}, {0, "version", argNone, true}},
	"timeout": {{'f', "foreground", argNone, false}, {'k', "kill-after", argRequired, false},
		{'p', "preserve-status", argNone, false}, {'s', "signal", argRequired, false}, {'v', "verbose", argNone, false},
		{0, "help", argNone, true}, {0, "version", argNone, true}},
	"ionice": {{'c', "class", argRequired, false}, {'n', "classdata", argRequired, false}, {'t', "ignore", argNone, false},
		{'p', "pid", argRequired, true}, {'P', "pgid", argRequired, true}, {'u', "uid", argRequired, true},
		{'h', "help", argNone, true}, {'V', "version", argNone, true}},
	"setsid": {{'c', "ctty", argNone, false}, {'f', "fork", argNone, false}, {'w', "wait", argNone, false},
		{'h', "help", argNone, true}, {'V', "version", argNone, true}},
	"chrt": {{'a', "all-tasks", argNone, false}, {'b', "batch", argNone, false}, {'d', "deadline", argNone, false},
		{'D', "sched-deadline", argRequired, false}, {'f', "fifo", argNone, false}, {'i', "idle", argNone, false},
		{'o', "other", argNone, false}, {'P', "sched-period", argRequired, false}, {'T', "sched-runtime", argRequired, false},
		{'r', "rr", argNone, false}, {'R', "reset-on-fork", argNone, false}, {'v', "verbose", argNone, false},
		{'p', "pid", argNone, true}, {'m', "max", argNone, true}, {'h', "help", argNone, true}, {'V', "version", argNone, true}},
	"taskset": {{'a', "all-tasks", argNone, false}, {'c', "cpu-list", argNone, false}, {'p', "pid", argNone, true},
		{'h', "help", argNone, true}, {'V', "version", argNone, true}},
	"exec": {{'a', "", argRequired, false}, {'c', "", argNone, false}, {'l', "", argNone, false}},
}

// optWord reads the option word args[0] as getopt_long does: combined
// short options (`-iu NAME`, `-n5`), long options and their unique
// prefixes, with a value after = or as the next word. It returns how
// many words the option took, the options it named with their values,
// and false for a word the wrapper would reject (an unknown or
// ambiguous option, a missing value).
func optWord(args []string, opts []wrapOpt) (int, []wrapOpt, []string, bool) {
	a := args[0]
	var got []wrapOpt
	var vals []string
	if long, ok := strings.CutPrefix(a, "--"); ok {
		name, val, hasVal := strings.Cut(long, "=")
		var o *wrapOpt
		for i := range opts {
			if opts[i].long != "" && opts[i].long == name {
				o = &opts[i]
			}
		}
		for i := range opts {
			if o != nil && o.long == name {
				break
			}
			if opts[i].long == "" || !strings.HasPrefix(opts[i].long, name) {
				continue
			}
			if o != nil {
				return 0, nil, nil, false // ambiguous
			}
			o = &opts[i]
		}
		switch {
		case o == nil, o.arg == argNone && hasVal:
			return 0, nil, nil, false
		case o.arg == argRequired && !hasVal:
			if len(args) < 2 {
				return 0, nil, nil, false
			}
			return 2, []wrapOpt{*o}, []string{args[1]}, true
		}
		return 1, []wrapOpt{*o}, []string{val}, true
	}
	for j := 1; j < len(a); j++ {
		var o *wrapOpt
		for i := range opts {
			if opts[i].short == a[j] {
				o = &opts[i]
			}
		}
		if o == nil {
			return 0, nil, nil, false
		}
		got = append(got, *o)
		if o.arg != argRequired {
			vals = append(vals, "")
			continue
		}
		if j+1 < len(a) {
			return 1, got, append(vals, a[j+1:]), true
		}
		if len(args) < 2 {
			return 0, nil, nil, false
		}
		return 2, got, append(vals, args[1]), true
	}
	return 1, got, vals, true
}

// isNiceNumber is nice's older form of an adjustment: -N, --N or -+N.
func isNiceNumber(a string) bool {
	if len(a) < 2 || a[0] != '-' {
		return false
	}
	i := 1
	if a[1] == '-' || a[1] == '+' {
		i = 2
	}
	return i < len(a) && a[i] >= '0' && a[i] <= '9'
}

// skipWrapper returns what the wrapper name runs from its arguments
// args: past its options (which end at "--" or the first word that is
// not one) and the words it reads after them (env's - and NAME=VALUE
// words, timeout's duration, chrt's priority, taskset's mask). env -S
// splits its string into words, which env reads again, and split says it
// did: env's own splitting also expands variables and quotes, so the
// words are a guess. ok is false when the wrapper would run no command
// or reject its arguments.
func skipWrapper(name string, args []string) (rest []string, split, ok bool) {
	opts := wrapperOpts[name]
	for len(args) > 0 {
		a := args[0]
		if a == "--" {
			args = args[1:]
			break
		}
		if name == "nice" && isNiceNumber(a) {
			args = args[1:]
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			break
		}
		n, got, vals, ok := optWord(args, opts)
		if !ok {
			return nil, split, false
		}
		args = args[n:]
		for i, o := range got {
			if o.noRun {
				return nil, split, false
			}
			if name == "env" && o.short == 'S' {
				args = append(strings.Fields(vals[i]), args...)
				split = true
			}
		}
	}
	switch name {
	case "env":
		if len(args) > 0 && args[0] == "-" {
			args = args[1:]
		}
		for len(args) > 0 && strings.Contains(args[0], "=") {
			args = args[1:]
		}
	case "timeout", "taskset":
		if len(args) > 0 {
			args = args[1:] // the duration, or the mask or list
		}
	case "chrt":
		// The priority, which SCHED_OTHER, SCHED_BATCH and SCHED_IDLE
		// may leave out.
		if len(args) > 0 {
			if _, err := strconv.Atoi(args[0]); err == nil {
				args = args[1:]
			}
		}
	}
	return args, split, len(args) > 0
}

// unwrapArgv returns the command a wrapper such as `env`, `nice` or
// `timeout` at the front of argv runs, so the single-instance warning
// sees `run -- env FOO=1 google-chrome` as google-chrome. It looks
// through env, nice, nohup, setsid, stdbuf, timeout, ionice, chrt and
// taskset as their own option parsers read them (skipWrapper), and stops
// at anything it doesn't understand (a shell's -c string, a wrapper
// with options it would reject) and returns that.
func unwrapArgv(argv []string) []string {
	inner, _ := unwrap(argv, false)
	return inner
}

// unwrap is unwrapArgv; with withExec it also looks through the shell
// builtin exec. split is true when an env -S string was split on the
// way.
func unwrap(argv []string, withExec bool) (inner []string, split bool) {
	for range 8 {
		if len(argv) < 2 {
			break
		}
		name := filepath.Base(argv[0])
		if _, ok := wrapperOpts[name]; !ok || name == "exec" && !withExec {
			break
		}
		rest, s, ok := skipWrapper(name, argv[1:])
		if !ok {
			break
		}
		split = split || s
		argv = rest
	}
	return argv, split
}
