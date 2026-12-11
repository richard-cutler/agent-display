package cli

// A differential test of the shell check. Templates built from shells,
// wrappers, shell options and field codes are expanded with hostile
// file names; each command line checkShellData accepts must also pass a
// second, independently written reading of the rule (modelViolation)
// and behave under the real dash and bash.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestDifferentialExec checks the invariant of checkShellData on the
// command lines that run: templates built from shells, wrappers, shell
// options and field codes, with entry names "-c" and "--" and hostile
// file names. Every accepted expansion passes modelViolation, and runs
// under the real dash and bash in a temp directory with a fake app on
// PATH that records its arguments: no file name ever runs as a command
// (no PWN file appears), and where the app gets the file, the file is
// one whole argument. AGENT_DISPLAY_EXHAUSTIVE=1 runs every pair of
// tokens for every runnable shell, 20000 templates and every name.
func TestDifferentialExec(t *testing.T) {
	full := os.Getenv("AGENT_DISPLAY_EXHAUSTIVE") == "1"
	if testing.Short() && !full {
		t.Skip("runs shells")
	}
	base := t.TempDir()
	files := filepath.Join(base, "files")
	os.Mkdir(files, 0o755)
	bins := map[string]string{}
	for _, s := range []string{"dash", "bash"} {
		bin := filepath.Join(base, "bin-"+s)
		os.Mkdir(bin, 0o755)
		os.WriteFile(filepath.Join(bin, "app"), []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$APP_OUT\"\n"), 0o755)
		os.WriteFile(filepath.Join(bin, "mywrap"), []byte("#!/bin/sh\nexec \"$@\"\n"), 0o755)
		real, err := exec.LookPath(s)
		if err != nil {
			t.Skip(s, " not installed")
		}
		os.Symlink(real, filepath.Join(bin, "sh"))
		bins[s] = bin
	}
	tmpls := diffTemplates(full)
	var accepted, refused, jobsN int
	var jobs []diffJob
	for ti, tm := range tmpls {
		ok := false
		for ei, en := range diffEntries {
			e, good := entryAsRead(t, tm, en[0], en[1])
			if !good {
				continue
			}
			for ni, n := range diffNames {
				for _, abs := range []bool{true, false} {
					p := n
					if abs {
						p = filepath.Join(files, n)
					} else if n[0] != '-' && n != "+" {
						continue
					}
					hf := localHandlerFile(p)
					if !abs {
						hf = handlerFile{path: n, uri: n}
					}
					argv, src, err := expandExecSrc(e, []handlerFile{hf})
					if err != nil {
						continue
					}
					ok = true
					want := hf.path
					if strings.ContainsAny(tm, "uU") && (strings.Contains(tm, "%u") || strings.Contains(tm, "%U")) {
						want = hf.uri
					}
					if v := modelViolation(argv, func(i int) bool { return src[i] != srcTemplate }); v != "" {
						t.Errorf("Exec %s, name %q, file %q: accepted %q: %s", tm, en[0], p, argv, v)
					}
					if !slices.ContainsFunc(argv, func(w string) bool { return slices.Contains(diffRunnable, baseName(w)) }) {
						continue
					}
					// The normal run takes one name, entry and shell per
					// template, in turn; the exhaustive run all of them.
					for si, s := range []string{"dash", "bash"} {
						if !full && (ni+ei+si+ti)%(len(diffNames)*2) != 0 {
							continue
						}
						jobs = append(jobs, diffJob{tm, p, s, argv, want})
					}
				}
			}
		}
		if ok {
			accepted++
		} else {
			refused++
		}
	}
	jobsN = len(jobs)
	var pwn, split, ran, gotFile atomic.Int64
	ch := make(chan diffJob)
	var wg sync.WaitGroup
	var mu sync.Mutex
	report := 0
	for w := range 16 {
		wg.Go(func() {
			wd := filepath.Join(base, fmt.Sprint("w", w))
			for j := range ch {
				os.RemoveAll(wd)
				os.Mkdir(wd, 0o755)
				bin := bins[j.shell]
				argv := slices.Clone(j.argv)
				for i, a := range argv {
					if a == "PATH=BIN" {
						argv[i] = "PATH=" + bin + ":/usr/bin:/bin"
					}
				}
				prog := argv[0]
				if !strings.Contains(prog, "/") {
					if _, err := os.Stat(filepath.Join(bin, prog)); err == nil {
						prog = filepath.Join(bin, prog)
					} else if p, err := exec.LookPath(prog); err == nil {
						prog = p
					}
				}
				out := filepath.Join(wd, ".out")
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				cmd := exec.CommandContext(ctx, prog, argv[1:]...)
				cmd.Dir = wd
				cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "APP_OUT=" + out, "HOME=" + wd}
				cmd.Stdin = strings.NewReader("")
				o, _ := cmd.CombinedOutput()
				cancel()
				ran.Add(1)
				var bad []string
				if p, _ := filepath.Glob(filepath.Join(wd, "PWN*")); len(p) > 0 {
					pwn.Add(1)
					bad = append(bad, "a file name ran as a command")
				}
				if b, err := os.ReadFile(out); err == nil && len(b) > 0 {
					forms := []string{j.want, "--file=" + j.want, "x" + j.want, j.want + ".bak", "-o" + j.want}
					n := 0
					for g := range strings.SplitSeq(strings.TrimSuffix(string(b), "\x00"), "\x00") {
						if slices.Contains(forms, g) {
							n++
						} else if strings.Contains(g, files) || len(filepath.Base(j.name)) > 3 && strings.Contains(g, filepath.Base(j.name)) {
							split.Add(1)
							bad = append(bad, fmt.Sprintf("the app got part of the file name: %q", g))
						}
					}
					if n > 1 && strings.Contains(j.want, "/") {
						bad = append(bad, fmt.Sprintf("the app got the file %d times", n))
					}
					if n == 1 {
						gotFile.Add(1)
					}
				}
				if len(bad) > 0 {
					mu.Lock()
					if report++; report <= 50 {
						t.Errorf("Exec %s, file %q, %s: %q: %s (output %.200s)", j.tmpl, j.name, j.shell, argv, strings.Join(bad, "; "), o)
					}
					mu.Unlock()
				}
			}
		})
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	t.Logf("templates %d, accepted %d, refused %d, executions %d (of %d), app got the file %d, PWN %d, split %d",
		len(tmpls), accepted, refused, ran.Load(), jobsN, gotFile.Load(), pwn.Load(), split.Load())
}

// diffTemplates returns the templates: every shell with one token, the
// runnable shells with every pair of tokens, and random templates with
// wrappers. The full set is the exhaustive one; otherwise pairs are
// taken for sh only and the random ones are fewer.
func diffTemplates(full bool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, sh := range slices.Concat(posixShells, otherShells, diffOtherShells) {
		for _, a := range diffTokens {
			add(sh + " " + a)
		}
	}
	pairs := []string{"sh"}
	if full {
		pairs = diffRunnable
	}
	for _, sh := range pairs {
		for _, a := range diffTokens {
			for _, b := range diffTokens {
				add(sh + " " + a + " " + b)
			}
		}
	}
	for _, w := range diffWrappers {
		for _, a := range diffTokens {
			add(w + "sh " + a)
			add(w + "bash -c " + a)
			add(w + "sh %d " + a)
		}
	}
	n := len(out) + 2000
	if full {
		n = 20000
	}
	r := rand.New(rand.NewSource(10))
	for len(out) < n {
		var b strings.Builder
		b.WriteString(diffWrappers[r.Intn(len(diffWrappers))])
		b.WriteString(diffRunnable[r.Intn(len(diffRunnable))])
		for range 2 + r.Intn(4) {
			b.WriteString(" " + diffTokens[r.Intn(len(diffTokens))])
		}
		add(b.String())
	}
	return out
}

// diffTokens are the words templates are made of.
var diffTokens = []string{
	"-c", "-e", "-x", "+e", "-ec", "-ce", "-xc", "-cx", "-o errexit", "+o errexit", "-O extglob", "+O extglob",
	"-co errexit", "-oc errexit", "-cO extglob", "-s", "-", "--", "+", "--norc", "--posix", "-l", "-u", "-f", "-v",
	"errexit", "-oc", "-o",
	`"app %f"`, `"app %F"`, `"exec app %U"`, `"app %u"`, `"app \\"\\$1\\""`, `"app \\"\\$@\\""`, `"app"`, `"app %f;"`,
	`"app --x %f"`, `"app %%f"`, `"app %c %f"`, `"app %k %f"`, `"sh -c %f"`, `"eval %f"`, `"bash -c \\"\\$1\\""`,
	`"x \\"\\$1\\""`, `"sh -c \\"x \\$1\\""`,
	"sh", "x", "app",
	"%f", "%u", "%F", "%U", "%i", "%c", "%k", "%d", "%D", "%n", "%N", "%v", "%m", "%0", "%z", "%%", "%%f",
	"--file=%f", "x%f", "%f.bak", "-o%f",
	"-rcfile", "/dev/null", "-norc", "-login", `"sh -c \\"\\$0\\""`, `"eval \\"\\$0\\""`, `"\\$0 -c \\"\\$1\\""`,
	`"app \\"\\$0\\""`,
}

// diffOtherShells are more shell names (versioned, -static and rare
// ones), in templates of one token: modelViolation reads their command
// lines, and only the diffRunnable shells run.
var diffOtherShells = []string{"bash-static", "bash5", "zsh-5.9", "sh5", "ksh2020", "rksh", "hush", "bsd-csh"}

// diffWrappers go in front of a random template; "mywrap" is one
// open-url does not know.
var diffWrappers = []string{"", "env ", "env A=1 ", "env -i PATH=BIN ", "nice -n 5 ", "timeout 5 ", "stdbuf -o L ", "mywrap "}

// diffRunnable are the shells the test runs: sh is dash or bash.
var diffRunnable = []string{"sh", "dash", "bash"}

// diffNames are the file names each template is expanded with, and
// diffEntries the Name and Icon pairs of its desktop entry.
var (
	diffNames   = []string{"a;touch PWN;b.json", "a$(touch PWN)b.json", "a`touch PWN`b.json", "a b.json", "-c", "--", "+", "-x.json"}
	diffEntries = [][2]string{{"App", "app"}, {"-c", ""}, {"--", "-c"}}
)

// diffJob is one expansion to run.
type diffJob struct {
	tmpl, name, shell string
	argv              []string
	want              string
}

// modelViolation is a second reading, written apart from checkShellData,
// of whether the command line argv gives a shell a caller's word (data)
// as code: for each word named like a POSIX shell (a version or -static
// after the name counts), its options are skipped the simple way
// (clusters, -o and -O with a value, -- and -, and for bash and sh a
// bash long option with one or two dashes before the first short
// option, -rcfile and -init-file with a value), and a caller word among
// them, or as the word after them with a c among them, is a violation;
// so is a -c string followed by a caller word that hands $0 or a
// positional parameter to another shell's -c or to eval, or runs one of
// them with -c after it. The word after a -c string ($0) is not read as
// a program unless the string refers to $0. For another shell, a caller
// word after an option holding a c or C, or starting with - or +, is
// one. It returns "" for none.
func modelViolation(argv []string, data func(int) bool) string {
	skip := -1
	for j, w := range argv {
		if j == skip {
			continue
		}
		n := modelShellName(w)
		if slices.Contains(otherShells, n) {
			for i := j + 1; i < len(argv); i++ {
				if !data(i) {
					continue
				}
				if argv[i] != "" && (argv[i][0] == '-' || argv[i][0] == '+') {
					return "a caller word as an option of " + n
				}
				for _, o := range argv[j+1 : i] {
					if len(o) > 1 && (o[0] == '-' || o[0] == '+') && strings.ContainsAny(o, "cC") {
						return "a caller word after a command option of " + n
					}
				}
			}
			continue
		}
		if !slices.Contains(posixShells, n) {
			continue
		}
		bashLike := n == "bash" || n == "rbash" || n == "sh"
		long := true
		dashC := false
		i := j + 1
		for ; i < len(argv); i++ {
			t := argv[i]
			if t == "--" || t == "-" {
				i++
				break
			}
			if t == "" || t[0] != '-' && t[0] != '+' {
				break
			}
			if data(i) {
				return "a caller word as an option of " + n
			}
			if name := strings.TrimPrefix(strings.TrimPrefix(t, "-"), "-"); bashLike && long && t[0] == '-' && slices.Contains(modelBashLong, name) {
				if name == "rcfile" || name == "init-file" {
					i++
					if i < len(argv) && data(i) {
						return "a caller word as an option value of " + n
					}
				}
				continue
			}
			if !strings.HasPrefix(t, "--") {
				long = false
			}
			if t[0] == '-' && !strings.HasPrefix(t, "--") && strings.Contains(t, "c") {
				dashC = true
			}
			if !strings.HasPrefix(t, "--") && (strings.HasSuffix(t, "o") || strings.HasSuffix(t, "O")) || t == "--rcfile" || t == "--init-file" {
				i++
				if i < len(argv) && data(i) {
					return "a caller word as an option value of " + n
				}
			}
		}
		if i < len(argv) && dashC {
			if data(i) {
				return "a caller word as the -c string of " + n
			}
			// A string with a backslash or an open quote is left to the
			// runs: the pattern doesn't read either.
			s := argv[i]
			if !strings.Contains(s, `\`) && strings.Count(s, `"`)%2 == 0 && strings.Count(s, "'")%2 == 0 && modelNested.MatchString(s) {
				for k := i + 1; k < len(argv); k++ {
					if data(k) {
						return "a -c string of " + n + " that hands a caller word to a shell or eval: " + argv[i]
					}
				}
			}
			if !strings.Contains(argv[i], "$0") && !strings.Contains(argv[i], "${0") {
				skip = i + 1
			}
		}
	}
	return ""
}

// modelBashLong are bash's long options, which it also reads with one dash.
var modelBashLong = []string{"debug", "debugger", "dump-po-strings", "dump-strings", "help", "init-file", "login",
	"noediting", "noprofile", "norc", "posix", "pretty-print", "rcfile", "restricted", "verbose", "version"}

// modelNested matches a -c string that gives $0 or a positional parameter
// to a shell's -c or to eval, or runs a parameter with -c and a parameter
// after it.
var modelNested = regexp.MustCompile(`(?:^|(?:^|[^\\])[ \t\n;&|(/])(?:(?:r?bash|sh|dash|zsh|m?ksh)(?:-?[0-9][0-9.]*)?(?:-static)?[ \t\n]+(?:[-+][a-zA-Z]+[ \t\n]+)*?-[a-zA-Z]*c[a-zA-Z]*[ \t\n]+(?:-[a-zA-Z-]+[ \t\n]+)*|eval[ \t\n]+)"?\$\{?[0-9@*]|(?:^|(?:^|[^\\])[ \t\n;&|(])"?\$\{?(?:[0-9@*]|[A-Za-z_]\w*)\}?"?[ \t\n]+-[a-zA-Z]*c[a-zA-Z]*[ \t\n]+"?\$\{?[0-9@*]`)

// modelShellName strips a version or -static from the end of w's base
// name (bash5, zsh-5.9, bash-static) when what is left is a listed shell.
func modelShellName(w string) string {
	n := baseName(w)
	v := strings.TrimSuffix(n, "-static")
	s := strings.TrimRight(v, "0123456789.")
	if len(s) < len(v) && (v[len(s)] < '0' || v[len(s)] > '9') {
		s = v // a version starts with a digit
	}
	if len(s) < len(v) {
		s = strings.TrimSuffix(s, "-")
	}
	if s != n && (slices.Contains(posixShells, s) || slices.Contains(otherShells, s)) {
		return s
	}
	return n
}
