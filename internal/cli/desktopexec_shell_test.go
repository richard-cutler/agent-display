package cli

// Tests for Exec lines that run a shell (desktopexec_shell.go): hostile
// file names, options after -c, bash's long options, shell names with
// versions, and wrappers with options in front of a shell.

import (
	"cmp"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// needGNUWrappers skips a test that runs desktop entries' Exec lines
// for real. They name wrappers from util-linux and GNU coreutils
// (setsid, ionice, stdbuf, env --chdir), which macOS doesn't have or
// has with other options. Desktop entries are opened only on a Linux
// desktop, the container's on macOS.
func needGNUWrappers(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("runs Linux wrapper commands")
	}
}

// TestShellFileArgs: a file name never becomes shell syntax.
// Each template runs under a real sh with hostile file names; a code
// alone in the command string reaches the program as one argument, and
// every other shape is refused before anything runs.
func TestShellFileArgs(t *testing.T) {
	needGNUWrappers(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	os.WriteFile(filepath.Join(bin, "myedit"), []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$OUT\"\n"), 0o755)
	names := []string{"/tmp/a;touch PWNED;b.txt", "/tmp/a$(touch PWNED)b.txt", "/tmp/a`touch PWNED`b.txt",
		"/tmp/a'b\"c.txt", "/tmp/-x.txt", "/tmp/a b\nc.txt"}
	for _, c := range []struct {
		ex string
		ok bool
	}{
		{`sh -c "myedit %f"`, true},
		{`env A=1 sh -c "myedit %f"`, true},
		{`nice sh -c "myedit %F"`, true},
		{`nice -n 5 setsid sh -c "exec myedit %U"`, true},
		{`bash --norc -o posix -c "myedit %f;"`, true},
		{`sh -c "myedit '%f'"`, false},
		{`sh -c "myedit \\"%f\\""`, false},
		{`bash -c "myedit $'%f'"`, false},
		{`sh -c "myedit --file=%u"`, false},
		{`sh -c "myedit \\$(echo %f)"`, false},
		{"sh -c \"myedit \\`echo %f\\`\"", false},
		{`sh -c "myedit %f" extra`, false},
		{`env -S "sh -c" %f`, false},
		{`timeout %f sh -c "myedit"`, false},
		{`fish -c "myedit %f"`, false},
		{`busybox sh -c "myedit %f"`, false},
	} {
		e := entry(t, c.ex)
		for _, n := range names {
			f := localHandlerFile(n)
			argv, err := expandExec(e, []handlerFile{f})
			if !c.ok {
				if err == nil {
					t.Errorf("Exec %s, file %q: expanded to %q, want a refusal", c.ex, n, argv)
				}
				continue
			}
			if err != nil {
				t.Errorf("Exec %s: %v", c.ex, err)
				continue
			}
			out := filepath.Join(dir, "out")
			os.Remove(out)
			cmd := exec.Command(argv[0], argv[1:]...)
			if p, err := exec.LookPath(argv[0]); err == nil {
				cmd.Path = p
			}
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "OUT=" + out}
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("Exec %s, file %q: %v %s", c.ex, n, err, b)
			}
			b, _ := os.ReadFile(out)
			want := f.path
			if strings.Contains(c.ex, "%u") || strings.Contains(c.ex, "%U") {
				want = f.uri
			}
			if got := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"); !slices.Equal(got, []string{want}) {
				t.Errorf("Exec %s, file %q: argv %q gave the program %q", c.ex, n, argv, got)
			}
			if ents, _ := filepath.Glob(filepath.Join(dir, "PWNED*")); len(ents) > 0 {
				t.Errorf("Exec %s, file %q: created %v", c.ex, n, ents)
				for _, p := range ents {
					os.Remove(p)
				}
			}
		}
	}
	// Two files through %F, and none.
	e := entry(t, `sh -c "cd /tmp; exec myapp %F"`)
	got, err := expandExec(e, []handlerFile{localHandlerFile("/tmp/a.json"), localHandlerFile("/tmp/b.json")})
	if want := []string{"sh", "-c", `cd /tmp; exec myapp "$@"`, "sh", "/tmp/a.json", "/tmp/b.json"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%%F with two files: %q %v", got, err)
	}
	if got, err := expandExec(entry(t, `sh -c "myapp %f"`), nil); err != nil || !slices.Equal(got, []string{"sh", "-c", "myapp "}) {
		t.Errorf("no files: %q %v", got, err)
	}
	if !hasListCode(entry(t, `nice sh -c "myapp %F"`).exec) || hasListCode(entry(t, `sh -c "myapp %f"`).exec) {
		t.Error("hasListCode in a shell command string")
	}
}

// TestShellFileMatch is TestShellFileArgs for GIO launches: GLib
// splices its own quoted form into a shell command string; it matches
// back to the file only for a template expandExec accepts, and only
// when the splice kept the name intact.
func TestShellFileMatch(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	for _, c := range []struct {
		ex   string
		argv []string
		want []string
		ok   bool
	}{
		{`sh -c "fake %f"`, []string{"sh", "-c", `fake '/a;b'\''c'`}, []string{"/a;b'c"}, true},
		{`env A=1 sh -c "fake %f"`, []string{"env", "A=1", "sh", "-c", `fake '/a b'`}, []string{"/a b"}, true},
		{`nice sh -c "fake %F"`, []string{"nice", "sh", "-c", `fake '/a' '/b'`}, []string{"/a", "/b"}, true},
		{`sh -c "fake %f"`, []string{"sh", "-c", "fake "}, nil, true},
		{`sh -c "fake %f"`, []string{"sh", "-c", `fake '/a$(x)'`}, nil, false},
		{`sh -c "fake %f"`, []string{"sh", "-c", "fake '/a`x`'"}, nil, false},
		{`sh -c "fake %f"`, []string{"sh", "-c", `fake '/a\b'`}, nil, false},
		{`sh -c "fake %f"`, []string{"sh", "-c", `fake /a`}, nil, false},
		{`sh -c "fake '%f'"`, []string{"sh", "-c", `fake ''/a''`}, nil, false},
		{`sh -c "fake --x=%f"`, []string{"sh", "-c", `fake --x='/a'`}, nil, false},
	} {
		got, _, ok := matchExec(entry(t, c.ex), c.argv, false)
		if ok != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("matchExec(%s, %q) = %q %v, want %q %v", c.ex, c.argv, got, ok, c.want, c.ok)
		}
	}
	// A GIO launch of a refused shape is refused, naming the file.
	h := newHandlerEnv(t)
	notes := h.file(t, "n.txt", "", 0o600)
	p := h.desktop(t, "q.desktop", "Exec=sh -c \"myedit '%f'\"\nMimeType=text/plain;\n")
	if code, msg := h.run(p, "gio-launch-desktop", "sh", "-c", "myedit ''"+notes+"''"); code != exitOpenRefused || h.execd != nil || !strings.Contains(msg, p) {
		t.Errorf("GIO launch of a quoted code: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.handler("q.desktop", notes); code != exitOpenRefused || h.execd != nil || !strings.Contains(msg, p) || !strings.Contains(msg, "shell") {
		t.Errorf("handler with a quoted code: exit %d, exec %q, %q", code, h.execd, msg)
	}
	// The safe shape runs the shell with the file as $1.
	h.desktop(t, "s.desktop", "Exec=sh -c \"myedit %f\"\nMimeType=text/plain;\n")
	if code, msg := h.handler("s.desktop", notes); code == 0 || len(h.execd) == 0 || !slices.Equal(h.execd[1:], []string{"sh", "-c", `myedit "$1"`, "sh", notes}) {
		t.Errorf("handler with a shell string: exit %d, exec %q, %q", code, h.execd, msg)
	}
}

// TestHostileNamesBehindWrappers: for every shape a hostile file name
// either reaches the program as exactly one argument, with no command
// of its own run, or the template is refused before anything runs. The
// shapes are wrappers with combined short options and long options
// whose value is the next word, unknown wrappers, less common shells,
// script and interpreters.
func TestHostileNamesBehindWrappers(t *testing.T) {
	needGNUWrappers(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	out := filepath.Join(dir, "out")
	myedit := filepath.Join(bin, "myedit")
	os.WriteFile(myedit, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > '"+out+"'\n"), 0o755)
	// mywrap stands for firejail, prime-run, gamemoderun, flatpak-spawn
	// --host and the like.
	os.WriteFile(filepath.Join(bin, "mywrap"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
	for _, c := range []struct {
		ex string
		ok bool
	}{
		{`env -iC ` + dir + ` sh -c "` + myedit + ` %f"`, true},
		{`env -iu FOO sh -c "` + myedit + ` %f"`, true},
		{`env -vS sh -c "myedit %f"`, false},
		{`env --chdir ` + dir + ` --unset FOO sh -c "myedit %f"`, true},
		{`env --ch=` + dir + ` sh -c "myedit %f"`, true},
		{`env -u FOO -- sh -c "myedit %f"`, true},
		{`stdbuf --output L sh -c "myedit %f"`, true},
		{`stdbuf -oL -eL sh -c "myedit %f"`, true},
		{`ionice --classdata 4 sh -c "myedit %f"`, true},
		{`ionice -c2 -n 4 sh -c "myedit %f"`, true},
		{`nice -5 sh -c "myedit %f"`, true},
		{`nice --adjustment 5 sh -c "myedit %f"`, true},
		{`timeout --signal TERM --kill-after 5 60 sh -c "myedit %f"`, true},
		{`timeout -sTERM 60 sh -c "myedit %f"`, true},
		{`setsid -fw sh -c "myedit %f"`, true},
		{`taskset -c 0 sh -c "myedit %f"`, true},
		{`rbash -c "myedit %f"`, true},
		{`mywrap sh -c "myedit %f"`, false},
		{`mywrap bash -c "myedit '%f'"`, false},
		{`mywrap sh -c %f`, false},
		{`env --bogus sh -c "myedit %f"`, false},
		{`script -qec "myedit %f" /dev/null`, false},
		{`python3 -c "import subprocess; subprocess.run('myedit %f', shell=True)"`, false},
		{`perl -e "system('myedit %f')"`, false},
		{`awk "BEGIN { system(\"myedit %f\") }"`, false},
		{`myedit --file=%f`, true},
		{`myedit file=%u`, true},
		{`myedit +%f`, true},
		{`myedit "%f"`, true},
		{`myedit "--title=a b:%f"`, false},
		{`myedit --x=%f;`, false},
	} {
		e := entry(t, c.ex)
		for _, n := range hostileNames {
			f := localHandlerFile(n)
			argv, err := expandExec(e, []handlerFile{f})
			if !c.ok {
				if err == nil {
					t.Errorf("Exec %s, file %q: expanded to %q, want a refusal", c.ex, n, argv)
				}
				var splice []string
				for _, a := range argTexts(e.exec) {
					splice = append(splice, strings.NewReplacer("%f", f.path, "%u", f.uri, "%F", f.path, "%U", f.uri).Replace(a))
				}
				if _, _, ok := matchExec(e, splice, false); ok {
					t.Errorf("Exec %s: matchExec matched %q, from a template expandExec refuses", c.ex, splice)
				}
				continue
			}
			if err != nil {
				t.Errorf("Exec %s: %v", c.ex, err)
				break
			}
			os.Remove(out)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			prog := argv[0]
			if _, err := os.Stat(filepath.Join(bin, prog)); err == nil {
				prog = filepath.Join(bin, prog)
			}
			cmd := exec.CommandContext(ctx, prog, argv[1:]...)
			if p, err := exec.LookPath(argv[0]); err == nil && prog == argv[0] {
				cmd.Path = p
			}
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			cmd.Stdin = strings.NewReader("")
			o, err := cmd.CombinedOutput()
			cancel()
			if ents, _ := filepath.Glob(filepath.Join(dir, "PWNED*")); len(ents) > 0 {
				t.Errorf("Exec %s, file %q: the name ran as a command: argv %q", c.ex, n, argv)
				for _, p := range ents {
					os.Remove(p)
				}
			}
			b, rerr := os.ReadFile(out)
			want := f.path
			if strings.Contains(c.ex, "%u") {
				want = f.uri
			}
			if err != nil || rerr != nil {
				t.Errorf("Exec %s, file %q: %v %v %s", c.ex, n, err, rerr, o)
				continue
			}
			got := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
			if !slices.ContainsFunc(got, func(s string) bool { return s == want || strings.HasSuffix(s, "="+want) || s == "+"+want }) || len(got) != 1 {
				t.Errorf("Exec %s, file %q: myedit got %q", c.ex, n, got)
			}
		}
	}
}

// TestShellOptionsAfterDashC: dash and bash keep reading options after
// the -c word (`sh -c -- STR`, `sh -c -x STR`, `bash -c -O extglob
// STR`), so the command string is the first word after them.
// A code standing alone there is refused, also behind an unknown
// wrapper, and a code inside it is passed as "$1". Each template runs
// under a real sh or bash with hostile file names in a temp directory:
// the program gets the file as its one argument, or the template is
// refused, and no name runs as a command.
func TestShellOptionsAfterDashC(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	out := filepath.Join(dir, "out")
	os.WriteFile(filepath.Join(bin, "myedit"), []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > '"+out+"'\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "mywrap"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
	var names []string
	for _, n := range []string{"a;touch PWN;b.json", "a$(touch PWN)b.json", "a`touch PWN`b.json", "a b.json", "-x.json"} {
		names = append(names, filepath.Join(dir, n))
	}
	for _, c := range []struct {
		ex string
		ok bool
	}{
		{`sh -c -- %f`, false},
		{`sh -c -e %f`, false},
		{`sh -c -x %f`, false},
		{`sh -c +e %f`, false},
		{`sh -c - %f`, false},
		{`sh -c -e -o errexit -- %f`, false},
		{`dash -c -- %f`, false},
		{`bash -c -O extglob %f`, false},
		{`bash -c +O extglob %f`, false},
		{`bash -c -o posix %f`, false},
		{`bash -lc -- %F`, false},
		{`sh -oc errexit %f`, false},
		{`sh -co errexit %f`, false},
		{`sh -c -oerrexit %f`, false},
		{`sh -c -O extglob %f`, false},
		{`zsh -c -O extglob %f`, false},
		{`sh -c + %f`, false},
		{`sh -c -e- %f`, false},
		{`sh -sc %f`, false},
		{`bash -c --norc %f`, false},
		{`sh -o %f -c "myedit"`, false},
		{`env A=1 sh -c -- %u`, false},
		{`mywrap bash -c -- %f`, false},
		{`mywrap sh -c -x %f`, false},
		{`mywrap bash -c -O extglob %f`, false},
		{`mywrap sh -c "myedit" sh -c -- %f`, false},
		{`fish -c -- %f`, false},
		{`sh -c %0+ %f`, false},
		{`sh -c %d %f`, false},
		{`sh -c %c %f`, false},
		{`sh -c -- %c %f`, false},
		{`sh %d -c "myedit %f"`, false},
		{`sh -o %c -c "myedit %f"`, false},
		{`mywrap sh -c %d %f`, false},
		{`mywrap sh -c %c %f`, false},
		{`fish %c %f`, false},
		{`fish --command %f`, false},
		{`mywrap fish -C %f`, false},
		{`sh -c -- "myedit %f"`, true},
		{`sh -c -x -- "myedit %f"`, true},
		{`sh -c +e "myedit %f"`, true},
		{`bash -c -O extglob "myedit %f"`, true},
		{`bash -c -o posix "myedit %f"`, true},
		{`sh -co errexit "myedit %f"`, true},
		{`sh -c "myedit %f"`, true},
		{`sh -c "myedit \\"\\$1\\"" sh %f`, true},
		{`sh -c -- "myedit \\"\\$1\\"" sh %f`, true},
		{`bash -c -O extglob "myedit \\"\\$1\\"" sh %f`, true},
		{`mywrap sh -c "myedit \\"\\$1\\"" sh %f`, true},
		{`myedit --file=%f`, true},
		{`myedit %f`, true},
	} {
		e := entry(t, c.ex)
		for _, n := range names {
			f := localHandlerFile(n)
			want := f.path
			if strings.Contains(c.ex, "%u") {
				want = f.uri
			}
			argv, err := expandExec(e, []handlerFile{f})
			if !c.ok {
				if err == nil {
					t.Errorf("Exec %s, file %q: expanded to %q, want a refusal", c.ex, n, argv)
				}
				// GLib's command line for the template: the file in place
				// of the code, alone or shell-quoted inside a word.
				var splice []string
				for _, a := range e.exec {
					if isFileCode(fieldCode(a)) {
						splice = append(splice, want)
					} else {
						splice = append(splice, strings.ReplaceAll(a.text, "%f", shellQuote(want)))
					}
				}
				if _, _, ok := matchExec(e, splice, false); ok {
					t.Errorf("Exec %s: matchExec matched %q, from a template expandExec refuses", c.ex, splice)
				}
				continue
			}
			if err != nil {
				t.Errorf("Exec %s: %v", c.ex, err)
				break
			}
			os.Remove(out)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			prog := argv[0]
			if _, err := os.Stat(filepath.Join(bin, prog)); err == nil {
				prog = filepath.Join(bin, prog)
			}
			cmd := exec.CommandContext(ctx, prog, argv[1:]...)
			cmd.Dir = dir
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			cmd.Stdin = strings.NewReader("")
			o, err := cmd.CombinedOutput()
			cancel()
			if ents, _ := filepath.Glob(filepath.Join(dir, "PWN*")); len(ents) > 0 {
				t.Errorf("Exec %s, file %q: the name ran as a command: argv %q", c.ex, n, argv)
				for _, p := range ents {
					os.Remove(p)
				}
			}
			b, rerr := os.ReadFile(out)
			if err != nil || rerr != nil {
				t.Errorf("Exec %s, file %q: argv %q: %v %v %s", c.ex, n, argv, err, rerr, o)
				continue
			}
			got := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
			if !slices.Equal(got, []string{want}) && !slices.Equal(got, []string{"--file=" + want}) {
				t.Errorf("Exec %s, file %q: argv %q gave myedit %q", c.ex, n, argv, got)
			}
		}
	}
}

// TestShellCmdIndexOptions: shellCmdIndex returns the index of the
// command string after the options dash and bash read after -c, and -1
// where the shells read the options differently.
func TestShellCmdIndexOptions(t *testing.T) {
	for in, want := range map[string]int{
		"sh -c STR":                     2,
		"sh -c -- STR":                  3,
		"sh -c - STR":                   3,
		"sh -c -e STR":                  3,
		"sh -c +e STR":                  3,
		"sh -c -x -- STR":               4,
		"sh -c -- -- STR":               3,
		"sh -c -- -e STR":               3,
		"sh -c -o errexit STR":          4,
		"sh -c +o errexit STR":          4,
		"sh -co errexit STR":            3,
		"sh -eo errexit -c STR":         4,
		"bash -c -O extglob STR":        4,
		"bash -c +O extglob STR":        4,
		"bash -cO extglob STR":          3,
		"bash --norc -o posix -c STR":   5,
		"bash --rcfile F -c STR":        4,
		"env A=1 bash -lc -- STR":       5,
		"sh -oc errexit STR":            -1,
		"sh -c -oerrexit STR":           -1,
		"sh -c -oe errexit STR":         -1,
		"sh -c -O extglob STR":          -1,
		"zsh -c -O extglob STR":         -1,
		"sh -c + STR":                   -1,
		"sh -c +c STR":                  -1,
		"sh -c -e- STR":                 -1,
		"sh -sc STR":                    -1,
		"sh -c -s STR":                  -1,
		"bash -c --norc STR":            -1,
		"bash -e --norc -c STR":         -1,
		"zsh --emulate sh -c STR":       -1,
		"sh -- -c STR":                  -1,
		"sh script -c STR":              -1,
		"sh -c":                         -1,
		"sh -c --":                      -1,
		"sh -c -o":                      -1,
		"mywrap sh -c STR":              -1,
		"sh -c -o errexit -o nounset X": 6,
	} {
		if got := shellCmdIndex(strings.Fields(in)); got != want {
			t.Errorf("shellCmdIndex(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestMatchShellOptions: GLib's command line for a command string after
// options matches, with the file as the one supplied argument, and one
// for a code standing alone as that string never does.
func TestMatchShellOptions(t *testing.T) {
	p := "/tmp/a b.json"
	for ex, argv := range map[string][]string{
		`sh -c -- "myedit %f"`:               {"sh", "-c", "--", "myedit " + shellQuote(p)},
		`bash -c -O extglob "myedit %f"`:     {"bash", "-c", "-O", "extglob", "myedit " + shellQuote(p)},
		`sh -c -- "myedit \\"\\$1\\"" sh %f`: {"sh", "-c", "--", `myedit "$1"`, "sh", p},
	} {
		if sup, _, ok := matchExec(entry(t, ex), argv, false); !ok || !slices.Equal(sup, []string{p}) {
			t.Errorf("Exec %s: matchExec(%q) = %q %v, want the file", ex, argv, sup, ok)
		}
	}
	for ex, argv := range map[string][]string{
		`sh -c -- %f`:             {"sh", "-c", "--", p},
		`sh -c -x %f`:             {"sh", "-c", "-x", p},
		`bash -c -O extglob %f`:   {"bash", "-c", "-O", "extglob", p},
		`mywrap bash -c -- %f`:    {"mywrap", "bash", "-c", "--", p},
		`sh -c "myedit %f" -- %f`: {"sh", "-c", "myedit " + shellQuote(p), "--", p},
	} {
		if sup, _, ok := matchExec(entry(t, ex), argv, false); ok {
			t.Errorf("Exec %s: matchExec(%q) matched %q, want no match", ex, argv, sup)
		}
	}
}

// TestCheckShellData covers the check on the command line itself,
// whatever template made it: caller words (D) as or inside a shell's -c
// string, among its options, after options it reads differently, after
// an unknown wrapper, after another shell's command option, or passed
// to a shell inside a -c string, are refused; after the -c string and
// as a script they pass.
func TestCheckShellData(t *testing.T) {
	for _, c := range []struct {
		argv string // words separated by |, a word D... is caller data
		ok   bool
	}{
		{"sh|-c|Dfile", false},
		{"sh|-c|Dx/file", false},
		{"env|sh|-c|Dfile", false},
		{"mywrap|sh|-c|Dfile", false},
		{"firejail|bash|-c|D--file=x", false},
		{"sh|-oc|errexit|Dfile", false},
		{"sh|-c|--|Dfile", false},
		{"sh|-c|-x|Dfile", false},
		{"sh|-o|Dfile|-c|x", false},
		{"bash|--rcfile|Dfile|-c|x", false},
		{"sh|-s|Dfile", false},
		{"sh|+|Dfile", false},
		{"sh|-c|Dfile|sh", false},
		{"fish|-c|Dfile", false},
		{"fish|D-x", false},
		{"busybox|sh|-c|app|sh|Dfile", false},
		{"sh|-c|sh -c \"$1\"|sh|Dfile", false},
		{"sh|-c|eval \"$1\"|sh|Dfile", false},
		{"sh|-c|x=$(bash -c \"$1\")|sh|Dfile", false},
		{"sh|-c|sh -c \"x $1\"|sh|Dfile", false},
		{"sh|-c|app \"$1\"|sh|Dfile", true},
		{"sh|-c|app \"$1\"|D-c", true},
		{"sh|-c|app \"$@\"|sh|Dfile|Dfile2", true},
		{"sh|-c|cd /x && bash ./run.sh \"$1\"|sh|Dfile", true},
		{"sh|-c|bash -c 'app \"$1\"' sh \"$1\"|sh|Dfile", true},
		{"sh|Dfile", true},
		{"sh|script|Dfile", true},
		{"xterm|-e|sh|-c|app \"$1\"|sh|Dfile", true},
		{"app|Dfile", true},
		{"app|D--file=x", true},
		{"fish|Dfile", true},
	} {
		var argv []string
		var src []argSource
		for w := range strings.SplitSeq(c.argv, "|") {
			if d, ok := strings.CutPrefix(w, "D"); ok {
				argv, src = append(argv, d), append(src, srcData)
			} else {
				argv, src = append(argv, w), append(src, srcTemplate)
			}
		}
		if err := checkShellData(argv, src); (err == nil) != c.ok {
			t.Errorf("checkShellData(%q) = %v, want ok %v", argv, err, c.ok)
		}
	}
	if checkShellData([]string{"app"}, nil) == nil {
		t.Error("a command line without sources passed")
	}
}

// TestCodesNearDashC: a code that expands to nothing in front of -c, a
// code joined to text as the -c string behind an unknown wrapper, and %c
// with the name -c are each refused by expandExec and not matched by
// matchExec. The accepted shapes next to them run under the real sh and
// bash with hostile names: the app gets the file as its one argument
// and no name runs as a command.
func TestCodesNearDashC(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	out := filepath.Join(dir, "out")
	os.WriteFile(filepath.Join(bin, "app"), []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > '"+out+"'\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "mywrap"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "firejail"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "xterm"), []byte("#!/bin/sh\nshift\nexec \"$@\"\n"), 0o755)
	names := []string{"a;touch PWN;b.json", "a$(touch PWN)b.json", "a`touch PWN`b.json", "a b.json", "-x.json"}
	for _, c := range []struct {
		ex, name string
		ok       bool
	}{
		// A code that expands to nothing in front of -c.
		{`sh %d -c %f`, "", false},
		{`bash %d -c %f`, "", false},
		{`sh %D -c %f`, "", false},
		{`sh %n -c %f`, "", false},
		{`sh %N -c %f`, "", false},
		{`sh %v -c %f`, "", false},
		{`sh %m -c %f`, "", false},
		{`sh %z -c %f`, "", false},
		{`sh %0 -c %f`, "", false},
		{`sh %i -c %f`, "", false},
		{`sh -e %d -c %f`, "", false},
		{`env sh %d -c %f`, "", false},
		{`nice -n 5 sh %d -c %f`, "", false},
		{`stdbuf -o L bash %D -c %f`, "", false},
		{`mywrap sh %d -c %f`, "", false},
		{`sh %N -oc errexit %f`, "", false},
		{`sh %d -c`, "", false},
		{`sh %d -c %u`, "", false},
		// A code joined to plain text as a shell's -c string behind
		// an unknown wrapper.
		{`mywrap sh -c x%f`, "", false},
		{`firejail sh -c %f.bak`, "", false},
		{`firejail bash -c --file=%f`, "", false},
		{`mywrap sh -c -o%f`, "", false},
		{`sh -c x%f`, "", false},
		// %c with the name -c, also behind wrappers.
		{`sh %c %f`, "-c", false},
		{`bash %c %f`, "-c", false},
		{`sh -e %c %f`, "-c", false},
		{`env sh %c %f`, "-c", false},
		{`mywrap sh %c %f`, "-c", false},
		{`sh %c -c %f`, "--", false},
		// A shell inside the -c string given the file as code.
		{`sh -c "sh -c %f"`, "", false},
		{`sh -c "eval %f"`, "", false},
		{`sh -c "bash -c \\"x \\$1\\"" sh %f`, "", false},
		// The shapes that work.
		{`sh -c "app %f"`, "", true},
		{`sh -c "app \\"\\$1\\"" sh %f`, "", true},
		{`bash -ec "exec app %U"`, "", true},
		{`env A=1 sh -c "app %f"`, "", true},
		{`sh -c -- "app %f"`, "", true},
		{`sh -c "app %c %f"`, "-c", true},
		{`app --file=%f`, "", true},
		{`app %f`, "", true},
		{`app "%f"`, "", true},
		{`app`, "", true},
		{`mywrap app %f`, "", true},
		{`xterm -e app %f`, "", true},
	} {
		e, _ := entryAsRead(t, c.ex, cmp.Or(c.name, "App"), "")
		for _, n := range names {
			p := filepath.Join(dir, n)
			f := localHandlerFile(p)
			argv, err := expandExec(e, []handlerFile{f})
			if !c.ok {
				if err == nil {
					t.Errorf("Exec %s (Name %q): expandExec accepted %q", c.ex, e.name, argv)
				}
				for _, splice := range [][]string{
					{"sh", "-c", p}, {"bash", "-c", p}, {"mywrap", "sh", "-c", "x" + p}, {"sh", "-c", "sh -c " + shellQuote(p)},
					{"firejail", "sh", "-c", p + ".bak"}, {"firejail", "bash", "-c", "--file=" + p}, {"sh", "-e", "-c", p},
					{"env", "sh", "-c", p}, {"stdbuf", "-o", "L", "bash", "-c", p}, {"sh", "-oc", "errexit", p},
				} {
					if s, _, ok := matchExec(e, splice, false); ok {
						t.Errorf("Exec %s: matchExec(%q) matched %q", c.ex, splice, s)
					}
				}
				continue
			}
			if err != nil {
				t.Errorf("Exec %s: expandExec refused: %v", c.ex, err)
				continue
			}
			want := p
			if strings.Contains(c.ex, "%U") {
				want = f.uri
			}
			wantArgs := []string{want}
			if strings.Contains(c.ex, "%c") {
				wantArgs = []string{e.name, want}
			}
			if strings.HasPrefix(c.ex, "app --file") {
				wantArgs = []string{"--file=" + p}
			}
			for _, sh := range []string{"dash", "bash"} {
				os.Remove(out)
				a := slices.Clone(argv)
				if a[0] == "sh" {
					a[0] = sh
				}
				prog := a[0]
				if _, err := os.Stat(filepath.Join(bin, prog)); err == nil {
					prog = filepath.Join(bin, prog)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				cmd := exec.CommandContext(ctx, prog, a[1:]...)
				cmd.Dir = dir
				cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir}
				o, err := cmd.CombinedOutput()
				cancel()
				if _, serr := os.Stat(filepath.Join(dir, "PWN")); serr == nil {
					t.Errorf("Exec %s, %s, %q: a file name ran as a command", c.ex, sh, n)
					os.Remove(filepath.Join(dir, "PWN"))
				}
				b, _ := os.ReadFile(out)
				got := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
				if !slices.Equal(got, wantArgs) {
					t.Errorf("Exec %s, %s, %q: app got %q, want %q (%v: %s)", c.ex, sh, n, got, wantArgs, err, o)
				}
			}
		}
	}
	// A GLib command line of a working shape still matches.
	for _, c := range []struct {
		ex   string
		argv []string
	}{
		{`sh -c "app %f"`, []string{"sh", "-c", "app '/tmp/a b.json'"}},
		{`app --file=%f`, []string{"app", "--file=/tmp/a b.json"}},
		{`app %f`, []string{"app", "/tmp/a b.json"}},
	} {
		e, _ := entryAsRead(t, c.ex, "App", "")
		if s, _, ok := matchExec(e, c.argv, false); !ok || !slices.Equal(s, []string{"/tmp/a b.json"}) {
			t.Errorf("Exec %s: matchExec(%q) = %q %v", c.ex, c.argv, s, ok)
		}
	}
	// Terminal=true: the terminal GLib put in front is skipped.
	e, _ := entryAsRead(t, `app %f`, "App", "")
	if s, k, ok := matchExec(e, []string{"xterm", "-e", "app", "/tmp/x"}, true); !ok || k != 2 || !slices.Equal(s, []string{"/tmp/x"}) {
		t.Errorf("Terminal=true: matchExec = %q %d %v", s, k, ok)
	}
	if err := checkShellData([]string{"xterm", "-e", "sh", "-c", "/tmp/x"}, []argSource{0, 0, 0, 0, srcData}); err == nil {
		t.Error("a terminal in front of sh -c FILE passed")
	}
}

// refusedShellShapes are refused for any file name: bash's long options
// with one dash, a -c string that hands $0 to a shell or eval or runs a
// parameter with -c, shells by a version, -static or rare name, a shell
// as flatpak run's --command given the file as code or with options
// open-url can't read for certain, and the value options -T of mksh and
// lksh and -R of ksh93.
var refusedShellShapes = []string{
	// bash's long options with one dash.
	`bash -rcfile /dev/null -c %f`,
	`bash -rcfile /dev/null -c "eval \\"\\$1\\"" sh %f`,
	`sh -rcfile /dev/null -c %f`,
	`sh -c "bash -rcfile /dev/null -c \\"\\$1\\"" sh %f`,
	`sh -c "sh -rcfile /dev/null -c \\"\\$1\\"" sh %f`,
	`rbash -init-file /dev/null -c %f`,
	`taskset -c 0 bash -rcfile /dev/null -c "eval \\"\\$1\\"" %F`,
	`env A=1 sh -c "bash -rcfile /dev/null -c \\"\\$1\\"" x %U`,
	`bash -login -c %f`,
	`bash -norc -c "eval \\"\\$1\\"" sh %f`,
	// $0 or a parameter handed to a shell or eval.
	`sh -c "sh -c \\"\\$0\\"" %f`,
	`sh -c "eval \\"\\$0\\"" %f`,
	`sh -c "\\$0 -c \\"\\$1\\"" sh %f`,
	`sh -c "\\"\\$0\\" -c \\"\\$1\\"" sh %f`,
	`sh -c "\\"\\${0}\\" -c \\"\\$1\\"" sh %f`,
	`sh -c "\\"\\$1\\" -c \\"\\$2\\"" sh sh %f`,
	`sh -c "\\"\\$SHELL\\" -c \\"\\$1\\"" sh %f`,
	`dash -c "sh -c \\"\\${0}\\"" %f`,
	`nice -5 sh -c "sh -c \\"\\$0\\"" %F`,
	`zsh -c "\\"\\$0\\" -c \\"\\$1\\"" sh %f`,
	// Shells by a version, -static or rare name, and flatpak run --command.
	`bash-static -c "eval \\"\\$1\\"" sh %f`,
	`bash-static -c %c %f`,
	`bash5 -c "sh -c \\"\\$1\\"" sh %f`,
	`zsh-5.9 -c "eval \\"\\$1\\"" sh %f`,
	`ksh2020 -c "sh -c \\"\\$1\\"" sh %f`,
	`sh5 -c "sh -c \\"\\$1\\"" sh %f`,
	`sh5 -c -v -c "eval \\"\\$1\\"" %c %f`,
	`/usr/bin/zsh-static -c "eval \\"\\$1\\"" sh %f`,
	`mywrap bash-static -c %f`,
	`bsd-csh -c %f`,
	`rksh -c "eval \\"\\$1\\"" sh %f`,
	`hush -c "eval \\"\\$1\\"" sh %f`,
	`sh -c "bash-static -c \\"\\$1\\"" sh %f`,
	`sh -c "zsh-5.9 -c \\"\\$1\\"" sh %f`,
	`flatpak run --command=sh org.x.Y -c %f`,
	`flatpak run --command /usr/bin/bash org.x.Y %f`,
	`flatpak run --command=bash-static org.x.Y -c "eval \\"\\$1\\"" sh %f`,
	`flatpak run --branch=stable --command=fish org.x.Y -c %U`,
	`flatpak run --command=sh --branch stable org.x.Y -c "app \\"\\$1\\"" sh %f`,
	`flatpak run --command=sh --file-forwarding org.x.Y -c "eval \\"\\$1\\"" sh @@ %f @@`,
	`flatpak run --command=sh --command=app org.x.Y -c %f`,
	`flatpak -v run --command=zsh-5.9 org.x.Y -c "sh -c \\"\\$0\\"" %f`,
	// Value options of mksh, lksh and ksh93.
	`mksh -T x -c %f`,
	`lksh -T x -c %f`,
	`ksh93 -R x -c %f`,
	`ksh -R x -c %f`,
	`sh -T x -c %f`,
	`mksh -T x -c "eval \\"\\$1\\"" sh %f`,
}

var shellShapeNames = []string{"a;touch PWN;b.json", "a$(touch PWN)b.json", "a`touch PWN`b.json", "a b.json", "-c", "--",
	"-rcfile", "sh"}

// glibSplices are command lines GLib may build from the refused shapes:
// the file spliced into the -c string, or given after it.
func glibSplices(p string) [][]string {
	q := shellQuote(p)
	return [][]string{
		{"bash", "-rcfile", "/dev/null", "-c", p}, {"sh", "-rcfile", "/dev/null", "-c", p},
		{"bash", "-rcfile", "/dev/null", "-c", `eval "$1"`, "sh", p}, {"sh", "-c", `sh -c "$0"`, p},
		{"sh", "-c", `eval "$0"`, p}, {"sh", "-c", `$0 -c "$1"`, "sh", p}, {"bash-static", "-c", `eval "$1"`, "sh", p},
		{"bsd-csh", "-c", p}, {"flatpak", "run", "--command=sh", "org.x.Y", "-c", p},
		{"flatpak", "run", "--command=bash", "org.x.Y", p}, {"mksh", "-T", "x", "-c", p}, {"ksh93", "-R", "x", "-c", p},
		{"sh", "-T", "x", "-c", p}, {"rbash", "-init-file", "/dev/null", "-c", p}, {"bash", "-login", "-c", p},
		{"sh", "-c", "bash -rcfile /dev/null -c " + q}, {"zsh-5.9", "-c", p}, {"sh5", "-c", "sh -c " + q},
	}
}

// TestRefusedShellShapes: each of refusedShellShapes is refused by
// expandExec for hostile names and its GLib command lines don't match.
func TestRefusedShellShapes(t *testing.T) {
	dir := t.TempDir()
	for _, ex := range refusedShellShapes {
		for _, name := range []string{"App", "-c", "--"} {
			e, ok := entryAsRead(t, ex, name, "")
			if !ok {
				t.Fatalf("Exec %s: not a template", ex)
			}
			for _, n := range shellShapeNames {
				p := filepath.Join(dir, n)
				for _, f := range []handlerFile{localHandlerFile(p), {path: n, uri: n}} {
					if argv, err := expandExec(e, []handlerFile{f, localHandlerFile(p + "2")}); err == nil {
						t.Errorf("Exec %s (Name %q): expandExec accepted %q", ex, name, argv)
					}
				}
				for _, splice := range glibSplices(p) {
					if s, _, ok := matchExec(e, splice, false); ok {
						t.Errorf("Exec %s: matchExec(%q) matched %q", ex, splice, s)
					}
				}
			}
		}
	}
}

// TestCheckShellDataShellNames checks the rules of refusedShellShapes on
// command lines themselves, and the shell names shellName reads.
func TestCheckShellDataShellNames(t *testing.T) {
	for _, c := range []struct {
		argv string // words separated by |, a word D... is caller data
		ok   bool
	}{
		{"bash|-rcfile|/dev/null|-c|Dfile", false},
		{"bash|-rcfile|/dev/null|-c|eval \"$1\"|sh|Dfile", false},
		{"sh|-rcfile|/dev/null|-c|app|Dfile", false},
		{"bash|-norc|-c|app \"$1\"|sh|Dfile", false},
		{"bash|--norc|-c|app \"$1\"|sh|Dfile", true},
		{"bash|-e|-rcfile|Dfile", false},
		{"dash|-rcfile|/dev/null|-c|app \"$1\"|sh|Dfile", true}, // dash reads it as a cluster with c
		{"sh|-c|sh -c \"$0\"|Dfile", false},
		{"sh|-c|eval \"$0\"|Dfile", false},
		{"sh|-c|$0 -c \"$1\"|sh|Dfile", false},
		{"sh|-c|\"${0}\" -c \"$1\"|sh|Dfile", false},
		{"sh|-c|\"$SHELL\" -c \"$1\"|sh|Dfile", false},
		{"sh|-c|app \"$0\"|Dfile", true},
		{"sh|-c|\"$0\" \"$1\"|sh|Dfile", true},
		{"sh|-c|app \"$1\"|sh|Dfile", true},
		{"bash-static|-c|Dfile", false},
		{"bash5|-c|eval \"$1\"|sh|Dfile", false},
		{"zsh-5.9|-c|sh -c \"$1\"|sh|Dfile", false},
		{"bsd-csh|-c|Dfile", false},
		{"bash-static|-c|app \"$1\"|sh|Dfile", true},
		{"flatpak|run|--command=sh|org.x.Y|-c|Dfile", false},
		{"flatpak|run|--command|bash|org.x.Y|Dfile", false},
		{"flatpak|run|--command=/usr/bin/zsh|org.x.Y|-c|Dfile", false},
		{"flatpak|run|--command=bash|org.x.Y|Dfile", true}, // the script, as bash FILE
		{"flatpak|run|--command=sh|org.x.Y|-c|app \"$1\"|sh|Dfile", true},
		{"flatpak|run|--command=sh|--file-forwarding|org.x.Y|-c|app \"$1\"|sh|@@|Dfile|@@", true},
		{"flatpak|run|--command=sh|--file-forwarding|org.x.Y|-c|@@|Dfile|@@", false},
		{"flatpak|run|--command=sh|--branch|stable|org.x.Y|Dfile", false},
		{"flatpak|run|--command=app|org.x.Y|Dfile", true},
		{"flatpak|run|org.x.Y|Dfile", true},
		{"mksh|-T|x|-c|Dfile", false},
		{"ksh93|-R|x|-c|Dfile", false},
		{"bash|-T|-c|app \"$1\"|sh|Dfile", true}, // bash's -T takes no value
	} {
		var argv []string
		var src []argSource
		for w := range strings.SplitSeq(c.argv, "|") {
			if d, ok := strings.CutPrefix(w, "D"); ok {
				argv, src = append(argv, d), append(src, srcData)
			} else {
				argv, src = append(argv, w), append(src, srcTemplate)
			}
		}
		if err := checkShellData(argv, src); (err == nil) != c.ok {
			t.Errorf("checkShellData(%q) = %v, want ok %v", argv, err, c.ok)
		}
	}
	for _, c := range []struct {
		word, want string
	}{
		{"bash", "bash"}, {"/usr/bin/bash-static", "bash"}, {"bash5", "bash"}, {"bash5.2", "bash"}, {"zsh-5.9", "zsh"},
		{"ksh2020", "ksh"}, {"ksh93", "ksh93"}, {"sh5", "sh"}, {"bsd-csh", "bsd-csh"}, {"rksh", "rksh"}, {"hush", "hush"},
		{"zsh-static", "zsh"}, {"app", ""}, {"ssh", ""}, {"bashful", ""}, {"sh.x", ""}, {"5", ""}, {"-static", ""},
	} {
		if got := shellName(c.word); got != c.want {
			t.Errorf("shellName(%q) = %q, want %q", c.word, got, c.want)
		}
	}
}

// TestAcceptedShellShapesRun runs the accepted shapes closest to
// refusedShellShapes under the real dash (as sh) and bash with a fake
// app in a temp directory: the app gets the file as its one argument
// and no name runs as a command.
func TestAcceptedShellShapesRun(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	out := filepath.Join(dir, "out")
	os.WriteFile(filepath.Join(bin, "app"), []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > '"+out+"'\n"), 0o755)
	shells := map[string]string{}
	for _, s := range []string{"dash", "bash"} {
		p, err := exec.LookPath(s)
		if err != nil {
			t.Skip(s, " not installed")
		}
		shells[s] = p
	}
	names := []string{"a;touch PWN;b.json", "a$(touch PWN)b.json", "a`touch PWN`b.json", "a b.json", "-c", "-rcfile"}
	for _, ex := range []string{
		`sh -c "app %f"`,
		`sh -c "app \\"\\$0\\"" %f`,
		`sh -c "app \\"\\$1\\"" sh %f`,
		`bash --norc -c "app %f"`,
		`bash -ec "exec app %U"`,
	} {
		e, _ := entryAsRead(t, ex, "App", "")
		for _, n := range names {
			p := filepath.Join(dir, n)
			f := localHandlerFile(p)
			argv, err := expandExec(e, []handlerFile{f})
			if err != nil {
				t.Errorf("Exec %s: expandExec refused: %v", ex, err)
				continue
			}
			want := p
			if strings.Contains(ex, "%U") {
				want = f.uri
			}
			for _, sh := range []string{"dash", "bash"} {
				os.Remove(out)
				a := slices.Clone(argv)
				if a[0] == "sh" {
					a[0] = shells[sh]
				} else if sh == "dash" {
					continue // a bash template runs bash only
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				cmd := exec.CommandContext(ctx, a[0], a[1:]...)
				cmd.Dir = dir
				cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir}
				o, err := cmd.CombinedOutput()
				cancel()
				if _, serr := os.Stat(filepath.Join(dir, "PWN")); serr == nil {
					t.Errorf("Exec %s, %s, %q: a file name ran as a command", ex, sh, n)
					os.Remove(filepath.Join(dir, "PWN"))
				}
				b, _ := os.ReadFile(out)
				got := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
				if !slices.Equal(got, []string{want}) {
					t.Errorf("Exec %s, %s, %q: app got %q, want %q (%v: %s)", ex, sh, n, got, want, err, o)
				}
			}
		}
	}
	// flatpak run with a program that is not a shell, or a shell given the
	// file after its -c string, passes the check, and GLib's command
	// lines still match.
	for _, c := range []struct {
		ex   string
		want []string
	}{
		{`flatpak run --command=app org.x.Y %f`, []string{"flatpak", "run", "--command=app", "org.x.Y", "/tmp/a;b.json"}},
		{`/usr/bin/flatpak run --branch=stable --arch=x86_64 --command=sh --file-forwarding com.example.App -c "app \\"\\$1\\"" sh @@ %f @@`,
			[]string{"/usr/bin/flatpak", "run", "--branch=stable", "--arch=x86_64", "--command=sh", "--file-forwarding", "com.example.App", "-c", `app "$1"`, "sh", "@@", "/tmp/a;b.json", "@@"}},
	} {
		e, _ := entryAsRead(t, c.ex, "App", "")
		if argv, err := expandExec(e, []handlerFile{localHandlerFile("/tmp/a;b.json")}); err != nil || !slices.Equal(argv, c.want) {
			t.Errorf("Exec %s: %q %v", c.ex, argv, err)
		}
	}
	for _, c := range []struct {
		ex   string
		argv []string
	}{
		{`flatpak run --command=app org.x.Y %f`, []string{"flatpak", "run", "--command=app", "org.x.Y", "/tmp/a b.json"}},
		{`sh -c "app %f"`, []string{"sh", "-c", "app '/tmp/a b.json'"}},
		{`bash --norc -c "app %f"`, []string{"bash", "--norc", "-c", "app '/tmp/a b.json'"}},
		{`sh -c "app \\"\\$0\\"" %f`, []string{"sh", "-c", `app "$0"`, "/tmp/a b.json"}},
	} {
		e, _ := entryAsRead(t, c.ex, "App", "")
		if s, _, ok := matchExec(e, c.argv, false); !ok || !slices.Equal(s, []string{"/tmp/a b.json"}) {
			t.Errorf("Exec %s: matchExec(%q) = %q %v", c.ex, c.argv, s, ok)
		}
	}
}
