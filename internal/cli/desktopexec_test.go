package cli

// Tests for parsing, expanding and matching a desktop file's Exec line
// (desktopexec.go, desktopexec_match.go).

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSplitExec(t *testing.T) {
	for in, want := range map[string][]string{
		`editor %f`:                      {"editor", "%f"},
		`"/opt/My App/app" --x "a b" %U`: {"/opt/My App/app", "--x", "a b", "%U"},
		`sh -c "echo \"\$1\" \\" sh %f`:  {"sh", "-c", `echo "$1" \`, "sh", "%f"},
		`  a   b `:                       {"a", "b"},
		`a ""`:                           {"a", ""},
	} {
		args, err := splitExec(in)
		var got []string
		for _, a := range args {
			got = append(got, a.text)
		}
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("splitExec(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	if _, err := splitExec(`a "b`); err == nil {
		t.Error("an unterminated quote was accepted")
	}
	if got := unescapeValue(`a\sb\\c\;`); got != `a b\c\;` {
		t.Errorf("unescapeValue %q", got)
	}
}

func TestExpandExec(t *testing.T) {
	f := []handlerFile{{path: "/a/one.txt", uri: "file:///a/one.txt"}, {path: "/a/two.txt", uri: "file:///a/two.txt"}}
	for _, c := range []struct {
		exec  string
		files []handlerFile
		want  []string
	}{
		{"ed %f", f[:1], []string{"ed", "/a/one.txt"}},
		{"ed %F", f, []string{"ed", "/a/one.txt", "/a/two.txt"}},
		{"ed %U", f, []string{"ed", "file:///a/one.txt", "file:///a/two.txt"}},
		{"ed %u", nil, []string{"ed"}},
		{"ed --new-window %F", nil, []string{"ed", "--new-window"}},
		{"ed %i %c %k %d %D %n %N %v %m %%", nil, []string{"ed", "--icon", "x-icon", "X App", "/apps/x.desktop", "%"}},
		{"ed --file=%f 100%%", f[:1], []string{"ed", "--file=/a/one.txt", "100%"}},
		{`ed "%f"`, f[:1], []string{"ed", "/a/one.txt"}}, // as GLib does, though the spec forbids it
		{"flatpak run --command=ed org.x.Ed @@u %U @@", f[:1], []string{"flatpak", "run", "--command=ed", "org.x.Ed", "@@u", "file:///a/one.txt", "@@"}},
	} {
		if got, err := expandExec(entry(t, c.exec), c.files); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("expandExec(%q) = %q, want %q", c.exec, got, c.want)
		}
	}
}

// TestImplicitFileCode: an Exec with no file code gets the file
// appended, as GLib, KDE and xdg-open do; a quoted code is a file
// argument too.
func TestImplicitFileCode(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	h := newHandlerEnv(t)
	notes := h.file(t, "x.json", "{}", 0o600)
	p := h.desktop(t, "nocode.desktop", "Exec=myedit --new\nMimeType=application/json;\n")
	e, _, err := readEntry(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := expandExec(e, []handlerFile{localHandlerFile(notes)}); err != nil || !slices.Equal(got, []string{"myedit", "--new", notes}) {
		t.Errorf("no code: %q %v", got, err)
	}
	if got, _, ok := matchExec(e, []string{"myedit", "--new", notes}, false); !ok || !slices.Equal(got, []string{notes}) {
		t.Errorf("no code, match: %q %v", got, ok)
	}
	if code, msg := h.handler("nocode.desktop", notes); code == 0 || !slices.Equal(h.execd, []string{filepath.Join(h.bin, "myedit"), "myedit", "--new", notes}) {
		t.Errorf("handler: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if got, err := expandExec(entry(t, `myapp "%f"`), []handlerFile{localHandlerFile("/tmp/a b.json")}); err != nil || !slices.Equal(got, []string{"myapp", "/tmp/a b.json"}) {
		t.Errorf("quoted code: %q %v", got, err)
	}
}

// TestMatchExec: the caller's files are told from an Exec line's fixed
// arguments, with or without files.
func TestMatchExec(t *testing.T) {
	for _, c := range []struct {
		exec     string
		argv     []string
		terminal bool
		want     []string
		ok       bool
	}{
		{"fake fixedargs --new-window %F", []string{"fake", "fixedargs", "--new-window"}, false, nil, true},
		{"fake fixedargs --new-window %F", []string{"/usr/bin/fake", "fixedargs", "--new-window", "/a", "/b"}, false, []string{"/a", "/b"}, true},
		{"fake fakebrowser %U", []string{"fake", "fakebrowser"}, false, nil, true},
		{"fake fakebrowser %U", []string{"fake", "fakebrowser", "mailto:x"}, false, []string{"mailto:x"}, true},
		{"/usr/bin/flatpak run --branch=stable --command=ed org.x.Ed @@u %U @@", []string{"/usr/bin/flatpak", "run", "--branch=stable", "--command=ed", "org.x.Ed", "@@u", "@@"}, false, nil, true},
		{"/usr/bin/flatpak run --command=ed org.x.Ed @@u %U @@", []string{"/usr/bin/flatpak", "run", "--command=ed", "org.x.Ed", "@@u", "slack:x", "@@"}, false, []string{"slack:x"}, true},
		{"ed %i %f", []string{"ed", "--icon", "x-icon", "/a"}, false, []string{"/a"}, true},
		{"ed %i %f", []string{"ed", "/a"}, false, []string{"/a"}, true},
		{"ed --file=%f", []string{"ed", "--file=/a"}, false, []string{"/a"}, true},
		{"ed %f", []string{"ed", "/a", "/b"}, false, nil, false},
		{"ed --x %f", []string{"ed", "--y", "/a"}, false, nil, false},
		{"ed %f", []string{"other", "/a"}, false, nil, false},
		{"ed %f", []string{"xterm", "-e", "ed", "/a"}, true, []string{"/a"}, true},
		{"ed %f", []string{"xterm", "-e", "ed", "/a"}, false, nil, false},
	} {
		got, _, ok := matchExec(entry(t, c.exec), c.argv, c.terminal)
		if ok != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("matchExec(%q, %q) = %q %v, want %q %v", c.exec, c.argv, got, ok, c.want, c.ok)
		}
	}
	if _, _, ok := matchExec(deskEntry{}, []string{"ed"}, false); ok {
		t.Error("an entry without Exec matched")
	}
}

// TestMatchLiteralCodes: %c and %k match only their values, and an Exec
// with two file codes is refused.
func TestMatchLiteralCodes(t *testing.T) {
	e := entry(t, "ed %c --k=%k %f")
	e.names = []string{"X-Anwendung"}
	for _, c := range []struct {
		argv []string
		want []string
		ok   bool
	}{
		{[]string{"ed", "X App", "--k=/apps/x.desktop", "/a"}, []string{"/a"}, true},
		{[]string{"ed", "X-Anwendung", "--k=/apps/x.desktop", "/a"}, []string{"/a"}, true},
		{[]string{"ed", "/a", "--k=/apps/x.desktop"}, nil, false},
		{[]string{"ed", "X App", "--k=/other", "/a"}, nil, false},
		{[]string{"ed", "Other", "--k=/apps/x.desktop", "/a"}, nil, false},
	} {
		got, _, ok := matchExec(e, c.argv, false)
		if ok != c.ok || !slices.Equal(got, c.want) {
			t.Errorf("matchExec(%q) = %q %v, want %q %v", c.argv, got, ok, c.want, c.ok)
		}
	}
	e = entry(t, "ed --title=%c:%f")
	if got, _, ok := matchExec(e, []string{"ed", "--title=X App:/a"}, false); !ok || !slices.Equal(got, []string{"/a"}) {
		t.Errorf("embedded %%c: %q %v", got, ok)
	}
	if _, _, ok := matchExec(e, []string{"ed", "--title=Y:/a"}, false); ok {
		t.Errorf("embedded %%c matched another name")
	}
	h := newHandlerEnv(t)
	for _, x := range []string{"ed %f %u", "ed --a=%f --b=%F", "ed %U %U", "ed --both=%f:%u"} {
		p := h.desktop(t, "two.desktop", "Exec="+x+"\nMimeType=text/plain;\n")
		if _, _, err := readEntry(p); err == nil {
			t.Errorf("Exec=%s was read", x)
		}
	}
	p := h.desktop(t, "one.desktop", "Exec=ed --a=%f 100%%\n")
	if _, _, err := readEntry(p); err != nil {
		t.Errorf("one file code: %v", err)
	}
}

// TestTerminalPrefix: only a terminal emulator may stand in front of a
// handler in a GIO launch.
func TestTerminalPrefix(t *testing.T) {
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	shim := filepath.Join(h.e.p.ShimDir("demo", 4242, 99), "agent-display-handler")
	h.desktop(t, "termedit.desktop", "Exec=myedit %f\nTerminal=true\nMimeType=text/x-term;\n")
	for _, n := range []string{"xterm", "xdg-terminal-exec", "gnome-terminal", "xfce4-terminal", "evil"} {
		os.WriteFile(filepath.Join(h.bin, n), []byte("#!/bin/sh\n"), 0o755)
	}
	for _, c := range []struct {
		prefix []string
		ok     bool
	}{
		{[]string{"xterm", "-e"}, true},
		{[]string{"gnome-terminal", "--"}, true},
		{[]string{"xfce4-terminal", "-x"}, true},
		{[]string{"xdg-terminal-exec"}, true},
		{[]string{"evil", "-e"}, false},
		{[]string{"xterm", "-hold", "-e"}, false},
		{[]string{"xterm"}, false},
		{[]string{"xterm", "-e", "evil"}, false},
	} {
		argv := append(slices.Clone(c.prefix), shim, "--id", "termedit.desktop", "--", notes)
		code, msg := h.run("", "gio-launch-desktop", argv...)
		if c.ok != (h.execd != nil) || !c.ok && code != exitOpenRefused {
			t.Errorf("shadow behind %q: exit %d, exec %q, %q", c.prefix, code, h.execd, msg)
		}
		argv = append(slices.Clone(c.prefix), "myedit", notes)
		code, msg = h.run(filepath.Join(h.apps, "termedit.desktop"), "gio-launch-desktop", argv...)
		if c.ok != (h.execd != nil) || !c.ok && code != exitOpenRefused {
			t.Errorf("app behind %q: exit %d, exec %q, %q", c.prefix, code, h.execd, msg)
		}
	}
}

// TestExecNotUTF8: a Latin-1 desktop file is refused without a panic,
// through every route that reads one.
func TestExecNotUTF8(t *testing.T) {
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	p := h.desktop(t, "latin.desktop", "Exec=myedit --title=Caf\xe9:%f\nMimeType=text/plain;\n")
	if _, _, err := readEntry(p); err == nil {
		t.Error("a Latin-1 Exec was read")
	}
	if code, msg := h.handler("latin.desktop", notes); code != exitOpenRefused || h.execd != nil {
		t.Errorf("handler route: exit %d, exec %q, %q", code, h.execd, msg)
	}
	if code, msg := h.run(p, "gio-launch-desktop", "myedit", "--title=Caf\xe9:"+notes); code != exitOpenRefused || h.execd != nil {
		t.Errorf("GIO launch: exit %d, exec %q, %q", code, h.execd, msg)
	}
	// An embedded code next to invalid UTF-8.
	e := deskEntry{exec: []execArg{{text: "myedit"}, {text: "--title=Caf\xe9:%f"}}}
	if _, _, ok := matchExec(e, []string{"myedit", "--title=Caf\xe9:/x"}, false); ok {
		t.Error("an Exec that is not UTF-8 matched")
	}
}

// TestShellCommandQuoting: a field code alone in a shell's command
// string becomes a positional parameter, and GLib's single-quoted
// splice of it matches back.
func TestShellCommandQuoting(t *testing.T) {
	evil := "/tmp/a;touch PWNED;b's.txt"
	f := []handlerFile{{path: evil, uri: "file://" + evil}}
	for _, c := range []struct {
		exec string
		want []string
		glib []string
	}{
		{`sh -c "myedit %f"`, []string{"sh", "-c", `myedit "$1"`, "sh", evil}, []string{"sh", "-c", `myedit '/tmp/a;touch PWNED;b'\''s.txt'`}},
		{`sh -c %f`, []string{"sh", "-c", `"$1"`, "sh", evil}, []string{"sh", "-c", `'/tmp/a;touch PWNED;b'\''s.txt'`}},
		{`sh -c "myedit \"$1\"" sh %f`, []string{"sh", "-c", `myedit "$1"`, "sh", evil}, nil},
		{`myedit --x=%f`, []string{"myedit", "--x=" + evil}, nil},
	} {
		e := entry(t, c.exec)
		got, err := expandExec(e, f)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("expandExec(%s) = %q %v, want %q", c.exec, got, err, c.want)
			continue
		}
		if c.glib != nil {
			got = c.glib
		}
		sup, _, ok := matchExec(e, got, false)
		if !ok || len(sup) != 1 || (sup[0] != evil && sup[0] != f[0].uri) {
			t.Errorf("matchExec(%s, %q) = %q %v", c.exec, got, sup, ok)
		}
	}
	// An unquoted file name in a shell command string is not taken.
	if _, _, ok := matchExec(entry(t, `sh -c "myedit %f"`), []string{"sh", "-c", "myedit " + evil}, false); ok {
		t.Error("an unquoted file in a shell command matched")
	}
}

// FuzzExecLine: parsing, expanding and matching an Exec line never
// panics, a command line expanded from a template matches it back with
// the same file, and a supplied file name is exactly one argument of
// the program that runs, never part of a shell's command string, or the
// template is refused.
func FuzzExecLine(f *testing.F) {
	for _, s := range []string{"myedit %f", "myedit --title=Caf\xe9:%f", `sh -c "myedit %f"`, "ed %c %k %i %U",
		`bash -lc "x --a=%u"`, "flatpak run --command=ed org.x.Ed @@u %U @@", `"/opt/My App/app" %%x %F`, "env A=1 chromium %U",
		`env A=1 sh -c "myedit %f"`, `nice sh -c "myedit %F"`, `sh -c "myedit '%f'"`, `sh -c "x \$(y %f)"`, `sh -c %f`, "myedit --new",
		`env -iC /tmp sh -c "myedit %f"`, `stdbuf --output L sh -c "x %f"`, `mywrap sh -c "x %f"`, `mywrap sh -c %f`,
		`rbash -c "x %f"`, `python3 -c "run('x %f')"`, `script -qec "x %f" /dev/null`, "myedit --file=%f",
		`sh -c -- %f`, `sh -c -e %f`, `sh -c -x %f`, `sh -c +e %f`, `bash -c -O extglob %f`, `bash -c -o posix %f`,
		`mywrap bash -c -- %f`, `sh -c -- "x %f"`, `sh -c "x \\"\\$1\\"" sh %f`, `sh -co errexit %f`, `fish -c -- %f`,
		`sh -c %0+ %f`, `sh -c %d %f`, `mywrap sh -c %c %f`,
		`sh %d -c %f`, `env sh %d -c %f`, `stdbuf -o L bash %D -c %f`, `sh %N -oc errexit %f`, `sh %d -c`, `sh %c %f`,
		`mywrap sh -c x%f`, `firejail sh -c %f.bak`, `firejail bash -c --file=%f`, `sh -c "sh -c %f"`, `sh -c "eval %f"`,
		// Some of refusedShellShapes.
		`bash -rcfile /dev/null -c %f`, `bash -rcfile /dev/null -c "eval \\"\\$1\\"" sh %f`, `sh -rcfile /dev/null -c %f`,
		`sh -c "bash -rcfile /dev/null -c \\"\\$1\\"" sh %f`, `bash -norc -c "x %f"`, `bash --norc -c "x %f"`,
		`sh -c "sh -c \\"\\$0\\"" %f`, `sh -c "eval \\"\\$0\\"" %f`, `sh -c "\\$0 -c \\"\\$1\\"" sh %f`, `sh -c "x \\"\\$0\\"" %f`,
		`bash-static -c "eval \\"\\$1\\"" sh %f`, `zsh-5.9 -c %f`, `sh5 -c "sh -c \\"\\$1\\"" sh %f`, `bsd-csh -c %f`,
		`flatpak run --command=sh org.x.Y -c %f`, `flatpak run --command=x org.x.Y %f`, `mksh -T x -c %f`, `ksh93 -R x -c %f`} {
		f.Add(s, "/tmp/a b;c'd.txt")
		f.Add(s, "/tmp/a$(touch M)`touch M`\"b.txt")
	}
	f.Fuzz(func(t *testing.T, exec, file string) {
		args, err := splitExec(unescapeValue(exec))
		if err != nil || len(args) == 0 {
			return
		}
		argv := make([]string, len(args))
		for i, a := range args {
			argv[i] = a.text
		}
		execBrowser(argv)
		e := deskEntry{path: "/apps/x.desktop", name: "X", exec: args}
		hf := []handlerFile{{path: file, uri: "file://" + file}}
		out, xerr := expandExec(e, hf)
		matchExec(e, out, false)
		if xerr == nil && fileCodes(args) == 1 && len(file) > 3 && strings.HasPrefix(file, "/") && !strings.Contains(exec, file) && !strings.Contains(file, "%") {
			off := max(innerIndex(out), 0)
			prog := ""
			if off < len(out) {
				prog = modelShellName(out[off])
			}
			shell := slices.Contains(posixShells, prog) || slices.Contains(otherShells, prog)
			n := 0
			for _, o := range out {
				if !strings.Contains(o, file) {
					continue
				}
				n++
				if shell && o != file && o != hf[0].uri {
					t.Errorf("Exec %q, file %q: the file is part of the shell argument %q in %q", exec, file, o, out)
				}
				// Inside a longer argument the rest of it has no blank or
				// shell character, whatever the program.
				if rest := strings.Replace(strings.Replace(o, hf[0].uri, "", 1), file, "", 1); o != file && o != hf[0].uri && strings.ContainsAny(rest, shellChars) {
					t.Errorf("Exec %q, file %q: the file is inside the argument %q of %q", exec, file, o, out)
				}
			}
			if n != 1 {
				t.Errorf("Exec %q, file %q: the file is in %d arguments of %q", exec, file, n, out)
			}
			// Whatever the template, no shell in the command line gets the
			// file as code (modelViolation, a reading apart from
			// checkShellData).
			if v := modelViolation(out, func(i int) bool { return strings.Contains(out[i], file) }); v != "" {
				t.Errorf("Exec %q, file %q: %q: %s", exec, file, out, v)
			}
			// After a shell's -c the command string comes before the
			// file: a word that is neither an option nor an option's
			// value (dash and bash read options after -c).
			if slices.Contains(posixShells, prog) {
				opt := func(s string) bool { return len(s) > 0 && (s[0] == '-' || s[0] == '+') }
				c, isValue := -1, false
				for i := off + 1; i < len(out); i++ {
					wasValue := isValue
					isValue = false
					switch {
					case out[i] == file:
						if c >= 0 {
							t.Errorf("Exec %q, file %q: the file is the command string of %q", exec, file, out)
						}
					case wasValue:
						continue
					case out[i] == "--" || out[i] == "-":
						if c >= 0 && i+1 < len(out) && out[i+1] == file {
							t.Errorf("Exec %q, file %q: the file is the command string of %q", exec, file, out)
						}
					case opt(out[i]):
						isValue = strings.ContainsAny(out[i][len(out[i])-1:], "oO")
						if c < 0 && out[i][0] == '-' && !strings.HasPrefix(out[i], "--") && strings.Contains(out[i], "c") {
							c = i
						}
						continue
					}
					break // the command string, or the script without -c
				}
			}
		}
		if fileCodes(args) != 1 || !strings.HasPrefix(file, "/") || strings.ContainsAny(file, "%\n") || len(out) == 0 {
			return
		}
		if got, _, ok := matchExec(e, out, false); ok && len(got) == 1 && got[0] != file && got[0] != hf[0].uri && strings.Contains(exec, "%f") && !strings.ContainsAny(exec, "\\") {
			// A pattern can split differently; only a different file
			// in a lone %f argument is wrong.
			for _, a := range args {
				if fieldCode(a) == 'f' {
					t.Errorf("Exec %q, file %q: matched %q", exec, file, got)
				}
			}
		}
	})
}
