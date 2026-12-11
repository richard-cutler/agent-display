//go:build integration

package cli

import (
	"cmp"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// TestExecShapesOnSession runs Exec lines that put a wrapper or a shell
// in front of the handler on a real session in the test container, with
// hostile file names, through the xdg-open shim, /usr/bin/xdg-open, gio
// open and a GLib launch of the desktop file: a wrapper with combined
// short options (env -iC, env -iu) or a long option whose value is the
// next word (stdbuf --output L), rbash, an unknown wrapper and python3
// -c, a code alone as a shell's command string after options that
// follow -c (`sh -c -- %f`, behind an unknown wrapper too), a code that
// expands to nothing in front of -c (`sh %d -c %f`), a code joined to
// text as the -c string behind an unknown wrapper (`mywrap sh -c x%f`)
// and `sh %c %f` with the name -c. Each shape either passes the file as
// one argument or is refused, and no file name runs as a command.
func TestExecShapesOnSession(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("runs link handlers; runs only in the test container (scripts/itest.sh, CI)")
	}
	var root, marks, files, sysApps, fake, mywrap string
	write := func(p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	bin, env := realSessionWith(t, "shapes", func(r string) []string {
		root = r
		marks = filepath.Join(root, "marks")
		files = filepath.Join(root, "files")
		sys := filepath.Join(root, "sys", "share")
		sysApps = filepath.Join(sys, "applications")
		fakebin := filepath.Join(root, "fakebin")
		for _, d := range []string{marks, files, sysApps, fakebin} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		// fake TAG ARGS... records ARGS NUL-separated under TAG.
		fake = filepath.Join(fakebin, "fake")
		write(fake, "#!/bin/sh\nt=$1; shift\nprintf '%s\\0' \"$@\" > \""+marks+"/fake.$t.$$\"\n", 0o755)
		mywrap = filepath.Join(fakebin, "mywrap")
		write(mywrap, "#!/bin/sh\nexec \"$@\"\n", 0o755)
		write(filepath.Join(root, "cfg", "mimeapps.list"), "[Default Applications]\n", 0o600)
		sb := filepath.Join(root, "sessbrowser")
		write(sb, "#!/bin/sh\nexit 0\n", 0o755)
		write(filepath.Join(root, "cfg", "agent-display", "config.toml"), "[session]\nbrowser = [\""+sb+"\", \"{url}\"]\n", 0o600)
		return []string{"XDG_DATA_DIRS=" + sys + ":/usr/local/share:/usr/share", "PATH=" + fakebin + ":/usr/bin:/bin"}
	})
	t.Cleanup(func() {
		stop := exec.Command(bin, "stop", "shapes")
		stop.Env = env
		_ = stop.Run()
	})
	// TAG is replaced by the run's number. A shape that is not ok must
	// be refused.
	shapes := []struct {
		id, exec string
		ok       bool
		name     string // Name, when not id
	}{
		{"envC", `env -iC ` + files + ` sh -c "` + fake + ` TAG %f"`, true, ""},
		{"envU", `env -iu FOO sh -c "` + fake + ` TAG %f"`, true, ""},
		{"stdbuf", `stdbuf --output L sh -c "fake TAG %f"`, true, ""},
		{"rbash", `rbash -c "fake TAG %f"`, true, ""},
		{"mywrap", mywrap + ` sh -c "fake TAG %f"`, false, ""},
		{"python", `python3 -c "import subprocess; subprocess.run('fake TAG %f', shell=True)"`, false, ""},
		{"afterc-dd", `sh -c -- %f`, false, ""},
		{"afterc-x", `sh -c -x %f`, false, ""},
		{"afterc-O", `bash -c -O extglob %f`, false, ""},
		{"afterc-wrap", mywrap + ` bash -c -- %f`, false, ""},
		{"afterc-ok", `sh -c -- "fake TAG %f"`, true, ""},
		// A code that expands to nothing in front of -c.
		{"empty-d", `sh %d -c %f`, false, ""},
		{"empty-env", `env sh %d -c %f`, false, ""},
		{"empty-stdbuf", `stdbuf -o L bash %D -c %f`, false, ""},
		{"empty-oc", `sh %N -oc errexit %f`, false, ""},
		{"empty-nocode", `sh %d -c`, false, ""},
		// A code joined to plain text as the -c string behind an
		// unknown wrapper.
		{"joined-x", mywrap + ` sh -c x%f`, false, ""},
		{"joined-bak", mywrap + ` sh -c %f.bak`, false, ""},
		{"joined-file", mywrap + ` bash -c --file=%f`, false, ""},
		// %c with the name -c.
		{"name-sh", `sh %c %f`, false, "-c"},
		{"name-bash", `bash %c %f`, false, "-c"},
	}
	// The image's xdg-mime calls these files text/plain.
	names := []string{"a;touch PWN1;b.csv", "a$(touch PWN2)b.csv", "a`touch PWN3`b.csv", `q'uo"te.csv`, "sp ace.csv"}
	for _, nm := range names {
		write(filepath.Join(files, nm), "a,b\n", 0o600)
	}
	gl := filepath.Join(t.TempDir(), "gl.py")
	write(gl, `import sys
from gi.repository import Gio
app = Gio.DesktopAppInfo.new_from_filename(sys.argv[1])
app.launch([Gio.File.new_for_path(sys.argv[2])], None)
`, 0o644)
	routes := []string{`xdg-open "$2"`, `/usr/bin/xdg-open "$2"`, `gio open "$2"`, `python3 "$3" "$1" "$2"`}
	n := 0
	run := func(script string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(bin, append([]string{"-s", "shapes", "run", "--cwd", files, "--", "sh", "-c", script, "sh"}, args...)...)
		cmd.Env = env
		// A program left running with the output pipe open (a handler the
		// shape let through) must not hold the test.
		cmd.WaitDelay = 5 * time.Second
		start := time.Now()
		defer func() {
			if d := time.Since(start); d > 10*time.Second {
				t.Logf("%s %q took %v", script, args, d.Round(time.Second))
			}
		}()
		done := make(chan struct{})
		timer := time.AfterFunc(20*time.Second, func() {
			select {
			case <-done:
			default:
				if cmd.Process != nil {
					cmd.Process.Kill()
				}
			}
		})
		o, _ := cmd.CombinedOutput()
		close(done)
		timer.Stop()
		return string(o), cmd.ProcessState.ExitCode()
	}
	// wait returns the runs recorded under tag, waiting up to d for one.
	wait := func(tag string, d time.Duration) []string {
		end := time.Now().Add(d)
		for {
			got, _ := filepath.Glob(filepath.Join(marks, "fake."+tag+".*"))
			if len(got) > 0 || time.Now().After(end) {
				return got
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	pwned := func() []string {
		var out []string
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err == nil && strings.HasPrefix(d.Name(), "PWN") {
				out = append(out, p)
				os.Remove(p)
			}
			return nil
		})
		return out
	}
	ran, refused := 0, 0
	for _, s := range shapes {
		desk := filepath.Join(sysApps, "shape-"+s.id+".desktop")
		write(filepath.Join(root, "cfg", "mimeapps.list"), "[Default Applications]\ntext/csv=shape-"+s.id+".desktop\ntext/plain=shape-"+s.id+".desktop\n", 0o600)
		for _, nm := range names {
			f := filepath.Join(files, nm)
			for _, r := range routes {
				n++
				tag := strconv.Itoa(n)
				write(desk, "[Desktop Entry]\nType=Application\nName="+cmp.Or(s.name, s.id)+"\nExec="+strings.ReplaceAll(s.exec, "TAG", tag)+"\nMimeType=text/csv;text/plain;\n", 0o600)
				o, code := run(r, desk, f, gl)
				glib := strings.HasPrefix(r, "python3")
				var got []string
				if s.ok {
					got = wait(tag, 5*time.Second)
				} else {
					time.Sleep(time.Second)
					got = wait(tag, 0)
				}
				if p := pwned(); len(p) > 0 {
					t.Errorf("%s by %s with %q: a file name ran as a command: %q (exit %d: %s)", s.id, r, nm, p, code, o)
				}
				b := ""
				if len(got) == 1 {
					bb, _ := os.ReadFile(got[0])
					b = string(bb)
				}
				args := strings.Split(strings.TrimSuffix(b, "\x00"), "\x00")
				switch {
				case !s.ok && len(got) != 0:
					t.Errorf("%s by %s with %q: ran %q, want a refusal: %s", s.id, r, nm, args, o)
				case !s.ok && (r == `xdg-open "$2"` || r == `gio open "$2"`) && (code != exitOpenRefused || !strings.Contains(o, "shape-"+s.id+".desktop")):
					t.Errorf("%s by %s with %q: exit %d, want 3 naming the desktop file: %s", s.id, r, nm, code, o)
				case !s.ok:
					refused++
				case len(got) == 0 && glib && strings.ContainsAny(nm, "\"`$"):
					// GLib's splice inside the Exec line's double quotes
					// changes these names, so the launch doesn't match and
					// is refused.
				case len(got) != 1 || !slices.Equal(args, []string{f}):
					t.Errorf("%s by %s with %q: runs %q, args %q, want one run with the file as its one argument (exit %d: %s)", s.id, r, nm, got, args, code, o)
				default:
					ran++
				}
			}
		}
	}
	t.Logf("%d runs with the file as one argument, %d refusals", ran, refused)
}

// TestImageDesktopFiles reads every desktop file in the test image: none
// is refused for two file codes or for the way it passes a file to a
// shell.
func TestImageDesktopFiles(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("reads the test image's desktop files")
	}
	ms, _ := filepath.Glob("/usr/share/applications/*.desktop")
	if len(ms) == 0 {
		t.Fatal("no desktop files in /usr/share/applications")
	}
	lines := 0
	for _, m := range ms {
		e, _, err := readEntry(m)
		if err != nil && strings.Contains(err.Error(), "more than one") {
			t.Errorf("%s: %v", m, err)
		}
		if err := execShape(e.exec); err != nil {
			t.Errorf("%s: %v", m, err)
		}
		// Every Exec line, the desktop actions' too.
		b, _ := os.ReadFile(m)
		for l := range strings.SplitSeq(string(b), "\n") {
			v, ok := strings.CutPrefix(l, "Exec=")
			if !ok {
				continue
			}
			lines++
			args, err := splitExec(unescapeValue(strings.TrimSpace(v)))
			if err == nil {
				err = execShape(args)
			}
			if err != nil {
				t.Errorf("%s: Exec=%s: %v", m, v, err)
			}
		}
	}
	t.Logf("%d desktop files, %d Exec lines", len(ms), lines)
}
