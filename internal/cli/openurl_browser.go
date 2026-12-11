package cli

// open-url's browsers: telling a web browser from another program by
// its name, Flatpak id or command line, and building the command lines
// and private profiles for the session's browser.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
)

// browserDirs are the directories open-url looks in for a built-in
// browser, by absolute path, so no shim directory is ever searched.
var browserDirs = []string{"/usr/local/bin", "/usr/bin", "/bin"}

// Built-in browsers in the order open-url tries them.
var (
	chromeFamily  = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}
	firefoxFamily = []string{"firefox", "firefox-esr"}
)

// chromeFlags keep a Chrome-family browser with a fresh profile from
// asking to become the default browser, which would rewrite the user's
// mimeapps.list through xdg-settings.
var chromeFlags = []string{"--no-first-run", "--no-default-browser-check"}

// firefoxPrefs is the user.js open-url writes into a Firefox profile,
// for the same reason.
const firefoxPrefs = `user_pref("browser.shell.checkDefaultBrowser", false);
user_pref("browser.shell.skipDefaultBrowserCheckOnFirstRun", true);
`

// What a desktop file says about its program.
const (
	handlerUnknown = iota // no desktop file, or it can't be read
	handlerBrowser        // a web browser
	handlerOther
)

// browserPrograms are program names that are web browsers whatever
// their desktop file's MimeType says. browserFamilies are names that are
// browsers with any "-SUFFIX" too (google-chrome-canary, vivaldi-stable).
var (
	browserPrograms = slices.Concat(chromeFamily, firefoxFamily, []string{
		"chrome", "ungoogled-chromium", "thorium-browser", "brave", "firefox-developer-edition",
		"firefox-nightly", "librewolf", "waterfox", "epiphany", "epiphany-browser", "falkon", "qutebrowser",
		"konqueror", "midori", "zen", "zen-browser", "floorp", "mullvad-browser", "tor-browser", "torbrowser-launcher",
		"chromium-freeworld",
	})
	browserFamilies = []string{"google-chrome", "brave-browser", "microsoft-edge", "vivaldi", "opera", "yandex-browser"}
)

// browserAppIDs are the Flatpak application ids of web browsers;
// browserAppPrefixes are id prefixes that are browsers whatever follows
// (release channels such as com.google.ChromeDev or
// org.mozilla.FirefoxNightly).
var (
	browserAppIDs = []string{"org.chromium.Chromium", "io.github.ungoogled_software.ungoogled_chromium",
		"org.mozilla.firefox", "com.brave.Browser", "com.vivaldi.Vivaldi", "com.opera.Opera", "org.gnome.Epiphany",
		"org.torproject.torbrowser-launcher", "io.gitlab.librewolf-community", "net.waterfox.waterfox",
		"org.qutebrowser.qutebrowser", "org.kde.falkon", "app.zen_browser.zen", "one.ablaze.floorp",
		"com.github.Eloston.UngoogledChromium", "net.mullvad.MullvadBrowser"}
	browserAppPrefixes = []string{"com.google.Chrome", "org.mozilla.Firefox", "com.microsoft.Edge"}
)

// notBrowserSuffixes end the names of a browser family's other programs
// (opera-mail, microsoft-edge-updater, yandex-browser-helper).
var notBrowserSuffixes = []string{"-updater", "-helper", "-remote-desktop", "-mail", "-driver"}

func isBrowserName(name string) bool {
	for _, s := range notBrowserSuffixes {
		if strings.HasSuffix(name, s) {
			return false
		}
	}
	if slices.Contains(browserPrograms, name) {
		return true
	}
	for _, f := range browserFamilies {
		if name == f || strings.HasPrefix(name, f+"-") {
			return true
		}
	}
	return false
}

func isBrowserAppID(id string) bool {
	if slices.Contains(browserAppIDs, id) {
		return true
	}
	for _, p := range browserAppPrefixes {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	return false
}

// flatpakValueOpts are the options of `flatpak run` that take a value,
// from `flatpak run --help` (flatpak 1.16.6), --commit and
// --runtime-commit among them though its help shows no value for them.
var flatpakValueOpts = []string{"--installation", "--arch", "--command", "--cwd", "--branch", "--runtime",
	"--runtime-version", "--commit", "--runtime-commit", "--parent-pid", "--instance-id-fd", "--app-path", "--app-fd",
	"--usr-path", "--usr-fd", "--bind-fd", "--ro-bind-fd", "--share", "--unshare", "--socket", "--nosocket", "--device",
	"--nodevice", "--allow", "--disallow", "--filesystem", "--nofilesystem", "--env", "--env-fd", "--unset-env",
	"--own-name", "--talk-name", "--no-talk-name", "--system-own-name", "--system-talk-name", "--system-no-talk-name",
	"--a11y-own-name", "--add-policy", "--remove-policy", "--usb", "--nousb", "--usb-list", "--usb-list-file",
	"--persist"}

// flatpakBrowser reports whether `flatpak run ARGS` runs a web browser:
// its app id, or the program of --command. flatpak itself takes the
// first word without a leading - as the app, so a value must follow =
// (`--branch stable` fails with "Missing argument for --branch"); a
// browser found by reading the next word as the value of an option in
// flatpakValueOpts counts too, so a later flatpak that accepts that
// form doesn't hide one.
func flatpakBrowser(args []string) bool {
	read := func(nextWordValues bool) bool {
		rest := args
		for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
			if c, ok := strings.CutPrefix(rest[0], "--command="); ok && isBrowserName(baseName(c)) {
				return true
			}
			if nextWordValues && slices.Contains(flatpakValueOpts, rest[0]) && len(rest) > 1 {
				if rest[0] == "--command" && isBrowserName(baseName(rest[1])) {
					return true
				}
				rest = rest[1:] // the option's value
			}
			rest = rest[1:]
		}
		return len(rest) > 0 && isBrowserAppID(strings.SplitN(rest[0], "/", 2)[0])
	}
	return read(false) || read(true)
}

// shellAssignRE is a shell variable assignment word.
var shellAssignRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// shellWord is a word of a shell command string, at byte i of it.
type shellWord struct {
	text string
	i    int
}

func wordTexts(w []shellWord) []string {
	out := make([]string, len(w))
	for i, x := range w {
		out[i] = x.text
	}
	return out
}

// shellFirstWords returns the words of the shell command string s from
// its first command on, as the browser check and resolveHandler read it:
// quotes and the separators ; & | ( count as blanks, and leading
// variable assignments and `cd DIR` are dropped.
func shellFirstWords(s string) []shellWord {
	r := strings.NewReplacer(`"`, " ", `'`, " ", ";", " ", "&", " ", "|", " ", "(", " ").Replace(s)
	var w []shellWord
	start := -1
	for i, c := range r {
		switch {
		case unicode.IsSpace(c) && start >= 0:
			w = append(w, shellWord{r[start:i], start})
			start = -1
		case !unicode.IsSpace(c) && start < 0:
			start = i
		}
	}
	if start >= 0 {
		w = append(w, shellWord{r[start:], start})
	}
	for len(w) > 0 {
		if shellAssignRE.MatchString(w[0].text) {
			w = w[1:]
		} else if w[0].text == "cd" && len(w) > 1 {
			w = w[2:]
		} else {
			break
		}
	}
	return w
}

// plainShellWord reports whether w is a whole unquoted word of s that a
// path can replace: outside every quote, without $, backslashes or
// backticks, and between blanks, separators or the ends of s.
func plainShellWord(s string, w shellWord) bool {
	if strings.ContainsAny(w.text, "$`\\\"'") {
		return false
	}
	free := shellFree(s)
	for j := w.i; j < w.i+len(w.text); j++ {
		if !free[j] {
			return false
		}
	}
	sep := func(j int) bool {
		return j < 0 || j >= len(s) || free[j] && strings.IndexByte(" \t\n;&|()", s[j]) >= 0
	}
	return sep(w.i-1) && sep(w.i+len(w.text))
}

// shimFirst reports whether name, looked up in path as a shell would,
// is found first in one of agent-display's shim directories.
func shimFirst(name, path string) bool {
	for _, d := range filepath.SplitList(path) {
		if d == "" || !filepath.IsAbs(d) {
			continue
		}
		if _, ok := inDirs(name, []string{d}); ok {
			return isShimDir(d)
		}
	}
	return false
}

// execBrowser reports whether the command line argv runs a web browser,
// looking through the wrappers that only start their argument: env and
// the others `run` looks through (unwrapArgv), `sh -c "PROG ..."` (the
// first command of the command string, after variable assignments, exec
// and `cd DIR &&` or `cd DIR;`), `flatpak run [options] APPID` (the app
// id, or the program of --command), and /snap/bin/NAME (NAME.APP only
// when APP is NAME).
func execBrowser(argv []string) bool {
	for range 8 {
		argv = unwrapArgv(argv)
		if len(argv) == 0 {
			return false
		}
		prog := baseName(argv[0])
		if strings.HasPrefix(argv[0], "/snap/bin/") {
			if name, app, ok := strings.Cut(prog, "."); ok && app != name {
				return false
			}
			prog, _, _ = strings.Cut(prog, ".")
		}
		if isBrowserName(prog) {
			return true
		}
		rest := argv[1:]
		switch {
		case prog == "exec":
			rest, _, _ = skipWrapper("exec", rest)
		case prog == "flatpak":
			for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
				rest = rest[1:] // flatpak's own options (-v, --verbose)
			}
			return len(rest) > 0 && rest[0] == "run" && flatpakBrowser(rest[1:])
		case isPosixShell(prog):
			i := shellCmdIndex(argv)
			if i < 0 {
				return false
			}
			rest = wordTexts(shellFirstWords(argv[i]))
		default:
			return false
		}
		argv = rest
	}
	return false
}

// browserCommands returns the command lines that open urls: the
// session.browser template, run once per URL, or the first built-in
// browser found, run once with every URL. With no URLs, either runs
// once, the template without its {url} elements. path is the caller's
// PATH, searched for a template's program outside every shim directory.
// Chrome-family browsers always get chromeFlags.
func browserCommands(template []string, profile string, urls []string, path string) ([][]string, error) {
	bin, err := browserProgram(template, path)
	if err != nil {
		return nil, err
	}
	return browserArgv(template, bin, profile, urls), nil
}

// browserProgram is the browser browserCommands runs: the template's
// program, or the first built-in browser found.
func browserProgram(template []string, path string) (string, error) {
	if len(template) > 0 {
		bin, err := findProgram(template[0], path)
		if err != nil {
			return "", refusef("session.browser: %v", err)
		}
		return bin, nil
	}
	for _, name := range append(slices.Clone(chromeFamily), firefoxFamily...) {
		if bin, ok := inDirs(name, browserDirs); ok {
			return bin, nil
		}
	}
	return "", refusef("no browser found (looked for %s in %s); install one or set session.browser in the config file",
		strings.Join(append(slices.Clone(chromeFamily), firefoxFamily...), ", "), strings.Join(browserDirs, ", "))
}

// browserArgv builds browserCommands' command lines for bin.
func browserArgv(template []string, bin, profile string, urls []string) [][]string {
	if len(template) == 0 {
		var argv []string
		if isFirefox(bin) {
			argv = []string{bin, "--profile", profile, "--no-remote"}
		} else {
			argv = append([]string{bin, "--user-data-dir=" + profile}, chromeFlags...)
		}
		return [][]string{append(argv, urls...)}
	}
	var out [][]string
	runs := urls
	if len(urls) == 0 {
		runs = []string{""}
	}
	for _, u := range runs {
		argv := []string{bin}
		if isChrome(bin) {
			for _, fl := range chromeFlags {
				if !slices.Contains(template[1:], fl) {
					argv = append(argv, fl)
				}
			}
		}
		hasURL := false
		for _, t := range template[1:] {
			if strings.Contains(t, "{url}") {
				hasURL = true
				if u == "" {
					continue
				}
			}
			argv = append(argv, strings.NewReplacer("{profile}", profile, "{url}", u).Replace(t))
		}
		if !hasURL && u != "" {
			argv = append(argv, u)
		}
		out = append(out, argv)
	}
	return out
}

// snapBinRE finds the snap a wrapper script runs.
var snapBinRE = regexp.MustCompile(`/snap/bin/([a-z0-9][a-z0-9-]*)`)

// snapRoot is where snapd mounts snaps; tests change it.
var snapRoot = "/snap"

// snapName returns the snap a browser program belongs to, or "": the
// program is in /snap/bin (usually a link to /usr/bin/snap), resolves
// to a file under /snap/NAME/, or is a script whose first 4 KiB exec
// /snap/bin/NAME (Ubuntu's /usr/bin/firefox and chromium-browser).
func snapName(bin string) string {
	valid := func(n string) string {
		n, _, _ = strings.Cut(n, ".") // NAME.APP
		if paths.ValidSnapName(n) {
			return n
		}
		return ""
	}
	if dir, name := filepath.Split(bin); filepath.Clean(dir) == filepath.Join(snapRoot, "bin") {
		return valid(name)
	}
	real, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return ""
	}
	if rest, ok := strings.CutPrefix(real, snapRoot+"/"); ok {
		if n, _, ok := strings.Cut(rest, "/"); ok && n != "bin" {
			return valid(n)
		}
	}
	f, err := os.Open(real)
	if err != nil {
		return ""
	}
	defer f.Close()
	b := make([]byte, 4<<10)
	n, _ := io.ReadFull(f, b)
	if n < 2 || string(b[:2]) != "#!" {
		return ""
	}
	if m := snapBinRE.FindSubmatch(b[:n]); m != nil {
		return valid(string(m[1]))
	}
	return ""
}

func isChrome(bin string) bool {
	return slices.Contains(chromeFamily, filepath.Base(bin))
}

// writeFirefoxPrefs writes firefoxPrefs as the profile's user.js unless
// one is there. A failure only costs the default-browser prompt.
func writeFirefoxPrefs(profile string) {
	p := filepath.Join(profile, "user.js")
	if _, err := os.Lstat(p); err == nil {
		return
	}
	_ = paths.WriteFileAtomic(p, []byte(firefoxPrefs), 0o600)
}

// inDirs finds an executable regular file name in dirs.
func inDirs(name string, dirs []string) (string, bool) {
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if isExecutable(p) {
			return p, true
		}
	}
	return "", false
}

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// findProgram resolves a template's program: an absolute path as is,
// else a search of path outside every shim directory. A program that
// is, or links to, a file in a shim directory, or whose real name is an
// opener or a shell (config.BrowserRefused), is refused.
func findProgram(name, path string) (string, error) {
	var bin string
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) {
			return "", fmt.Errorf("%q must be an absolute path or a program name", name)
		}
		if !isExecutable(name) {
			return "", fmt.Errorf("%s is not an executable file", name)
		}
		bin = name
	} else {
		p, err := lookReal(name, path)
		if err != nil {
			return "", err
		}
		bin = p
	}
	real, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return "", err
	}
	for _, p := range []string{bin, real} {
		if isShimDir(filepath.Dir(p)) {
			return "", fmt.Errorf("%s is an agent-display link shim, not a browser", p)
		}
	}
	if b := filepath.Base(real); slices.Contains(config.BrowserRefused, b) {
		return "", fmt.Errorf("%s is %s, an opener or a shell, not a browser", bin, b)
	} else if slices.Contains(config.LaunchWrappers, b) {
		return "", fmt.Errorf("%s is %s, a launch wrapper, not a browser", bin, b)
	}
	return bin, nil
}

func isFirefox(bin string) bool {
	b := filepath.Base(bin)
	return slices.Contains(firefoxFamily, b)
}

// firefoxRunning reports whether a Firefox holds profile: its lock
// symlink points at "HOST:+PID" with PID running.
func firefoxRunning(profile string) bool {
	target, err := os.Readlink(filepath.Join(profile, "lock"))
	if err != nil {
		return false
	}
	_, pid, ok := strings.Cut(target, ":+")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(pid)
	if err != nil || n <= 0 {
		return false
	}
	_, err = os.Stat(filepath.Join("/proc", strconv.Itoa(n)))
	return err == nil
}
