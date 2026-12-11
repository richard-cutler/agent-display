package cli

// open-url: the hidden command behind the session's URL opener shims
// (sessenv.ShimNames and sessenv.LaunchShim). A program on the desktop
// that runs xdg-open, $BROWSER, `gio open`, a desktop's own opener or a
// GIO launcher ends up here. A web link opens in a browser on the
// session, with a private profile, never on the user's desktop; a local
// file opens there too, or in its app on the session (see the decision
// table in openurl_handler.go). A link the caller supplies with any
// scheme but http, https and file is refused with exit 3, and the real
// xdg-open is never run. xdg-settings and xdg-mime may read the user's default
// applications but not change them.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// exitOpenRefused is open-url's exit code for a link it won't open and
// for a missing browser or session: nothing was started.
const exitOpenRefused = 3

// maxOpenURLs bounds the links one open-url call opens.
const maxOpenURLs = 16

// openableExt are the local files open-url opens, by extension (any
// case) of the file after resolving symlinks.
var openableExt = []string{".html", ".htm", ".xhtml", ".pdf", ".svg"}

var schemeRE = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

func refusef(format string, args ...any) error {
	return &proto.ExitError{Code: exitOpenRefused, Err: fmt.Errorf("open-url: "+format+"; nothing was started", args...)}
}

// cmdOpenURL is `open-url --as NAME --session-id ID -- ARGS...`.
func cmdOpenURL(a *app, args []string) error {
	f := a.flags("open-url", "--as NAME --session-id PID-START -- ARGS...")
	var as string
	f.StringVar(&as, "as", "xdg-open", "the shim this runs for")
	f.StringVar(&a.openSID, strings.TrimPrefix(sessenv.SessionIDFlag, "--"), "", "the session the shim belongs to, PID-START")
	rest, err := f.parseHead(args)
	if err != nil {
		return err
	}
	known := append(slices.Clone(sessenv.ShimNames), sessenv.LaunchShim, sessenv.AsHandler, asXDGSettings, asXDGMime)
	if !slices.Contains(known, as) {
		return usageErrorf("open-url: --as must be one of %s", strings.Join(known, ", "))
	}
	if !sessionIDRE.MatchString(a.openSID) {
		return refusef("%s %s is missing or not PID-START; every agent-display shim passes the id of its session", sessenv.SessionIDFlag, strconv.Quote(fence.OneLine(a.openSID)))
	}
	switch {
	case as == asXDGSettings || as == asXDGMime:
		return defaultsTool(a, as, rest)
	case as == "gio" && len(rest) > 0 && rest[0] == "mime" && len(rest) >= 3:
		return refuseDefaults("gio", "mime")
	case as == "gio" && (len(rest) == 0 || rest[0] != "open"):
		return execReal(a, "gio", rest)
	}
	if desktopOpenerProbe(as, rest) {
		// xdg-open runs `pcmanfm --help`, `exo-open --help` and the like
		// to see whether the opener is there; the shim answers itself, so
		// the real program never runs and the link then comes here.
		_, err := fmt.Fprintf(a.stdout, "%s: agent-display's link shim for this session\n", as)
		return err
	}
	// The session and its id come before any other refusal, so a shim
	// left from an ended session always says so.
	if _, err := openURLSession(a, quoteArgs(rest)); err != nil {
		return err
	}
	if err := openingGuard(a); err != nil {
		return err
	}
	cwd, _ := os.Getwd()
	given := rest
	rest, cwd, err = openerOptions(as, rest, cwd)
	if err != nil {
		return err
	}
	switch as {
	case "gio":
		return openGeneral(a, as, rest[1:], cwd)
	case sessenv.LaunchShim:
		return launchDesktop(a, rest, cwd)
	case sessenv.AsHandler:
		return handlerRoute(a, as, rest, nil, cwd)
	case "x-www-browser", "sensible-browser", "gnome-www-browser", "www-browser":
		return openWebOnly(a, as, rest, cwd)
	case "kfmclient":
		// kfmclient exec|openURL|newTab URL [MIMETYPE]
		if len(rest) < 2 || len(rest) > 3 || !slices.Contains([]string{"exec", "openURL", "newTab"}, rest[0]) {
			return refusef("kfmclient %s: on the session only `kfmclient exec|openURL|newTab URL` opens a link", quoteArgs(rest))
		}
		return openGeneral(a, as, rest[1:2], cwd)
	case "qtxdg-mat":
		if len(rest) == 2 && (rest[0] == "mimetype" || rest[0] == "defapp") && (rest[1] == "--help" || !strings.HasPrefix(rest[1], "-")) {
			// xdg-mime's LXQt branch asks qtxdg-mat for a file's type and a
			// type's default app: queries, which the real one answers.
			if _, err := lookReal(as, a.getenv("PATH")); err != nil {
				return refusef("qtxdg-mat %s: %v", rest[0], err)
			}
			return execReal(a, as, rest)
		}
		if len(rest) == 0 || rest[0] != "open" {
			return refusef("qtxdg-mat %s: on the session only `qtxdg-mat open ARG` opens a link or file", quoteArgs(rest))
		}
		return openGeneral(a, as, rest[1:], cwd)
	case "exo-open":
		if len(rest) > 0 && (rest[0] == "--launch" || strings.HasPrefix(rest[0], "--launch=")) {
			typ, params := strings.TrimPrefix(rest[0], "--launch="), rest[1:]
			if rest[0] == "--launch" && len(rest) > 1 {
				typ, params = rest[1], rest[2:]
			}
			if strings.EqualFold(typ, "WebBrowser") && len(params) > 0 {
				return openWebOnly(a, as, params, cwd)
			}
			return refusef("exo-open %s: on the session exo-open only opens links and files, and --launch only WebBrowser with a URL", quoteArgs(rest))
		}
		return openGeneral(a, as, rest, cwd)
	case "pcmanfm", "pcmanfm-qt":
		for _, arg := range rest {
			if !strings.HasPrefix(arg, "-") {
				return openGeneral(a, as, rest, cwd)
			}
		}
		// The file manager itself, with no file or link: the real program.
		if _, err := lookReal(as, a.getenv("PATH")); err != nil {
			return refusef("%v", err)
		}
		return execReal(a, as, given)
	}
	return openGeneral(a, as, rest, cwd)
}

// openerFlags are the options of each opener that open-url drops, and
// openerValueOpts those that take a value as the next word or after =.
// exo-open's --working-directory is where relative files are. Any other
// option is refused later, as an argument that looks like an option.
var (
	openerFlags = map[string][]string{
		"pcmanfm": {"-n", "--new-win"}, "pcmanfm-qt": {"-n", "--new-window"},
		"kde-open": {"--noninteractive", "-noninteractive"}, "kde-open5": {"--noninteractive", "-noninteractive"},
		"kde-open6": {"--noninteractive", "-noninteractive"}, "kfmclient": {"--noninteractive", "-noninteractive"},
	}
	openerValueOpts = map[string][]string{
		"pcmanfm": {"-p", "--profile"}, "pcmanfm-qt": {"-p", "--profile"},
		"exo-open": {"--working-directory"},
	}
)

// openerOptions drops the leading options of as in openerFlags and
// openerValueOpts from args, and returns the working directory
// exo-open's --working-directory names (made absolute against cwd).
func openerOptions(as string, args []string, cwd string) ([]string, string, error) {
	for len(args) > 0 {
		o := args[0]
		if slices.Contains(openerFlags[as], o) {
			args = args[1:]
			continue
		}
		name, val, eq := strings.Cut(o, "=")
		if !slices.Contains(openerValueOpts[as], name) {
			break
		}
		if !eq {
			if len(args) < 2 {
				return nil, "", refusef("%s %s needs a value", as, o)
			}
			val, args = args[1], args[1:]
		}
		args = args[1:]
		if name == "--working-directory" {
			if !filepath.IsAbs(val) {
				val = filepath.Join(cwd, val)
			}
			if fi, err := os.Stat(val); err != nil || !fi.IsDir() {
				return nil, "", refusef("exo-open --working-directory %s is not a directory", strconv.Quote(fence.OneLine(val)))
			}
			cwd = val
		}
	}
	return args, cwd, nil
}

// sessionIDRE is the form of sessenv.SessionID.
var sessionIDRE = regexp.MustCompile(`^[0-9]{1,10}-[0-9]{1,20}$`)

// openWebOnly is for a browser name (x-www-browser and the like): every
// argument must be a web link or a local web page or document, and all
// of them open in the session's browser.
func openWebOnly(a *app, as string, args []string, cwd string) error {
	urls, err := classifyAll(args, cwd)
	if err != nil {
		return err
	}
	if len(urls) == 0 {
		return refusef("%s was given nothing to open", as)
	}
	return openOnSession(a, as, urls, cwd)
}

// openGeneral is a general opener (xdg-open, gio open, kde-open and the
// other desktops' openers): web links open in the session's browser, and
// a local file goes by the decision table in openurl_handler.go, with
// the handler the real xdg-mime names for its type. A browser handler
// or no handler sends a web page or document to the session's browser
// and refuses anything else; another app runs on the session with the
// file. One call runs at most one app.
func openGeneral(a *app, as string, args []string, cwd string) error {
	if len(args) == 0 {
		return refusef("%s was given nothing to open", as)
	}
	if len(args) > maxOpenURLs {
		return refusef("%d links in one call; at most %d open at once", len(args), maxOpenURLs)
	}
	for _, arg := range args {
		if err := schemeAllowed(arg); err != nil {
			return err
		}
	}
	// An ended session refuses before any handler is looked up.
	if _, err := openURLSession(a, quoteArgs(args)); err != nil {
		return err
	}
	var plan launchPlan
	var app deskEntry
	for _, arg := range args {
		if isWebURL(arg) || arg == "" || strings.HasPrefix(arg, "-") || fence.HasControl(arg) {
			u, err := classify(arg, cwd)
			if err != nil {
				return err
			}
			plan.web = append(plan.web, u)
			continue
		}
		f, err := handlerLocal(arg, cwd)
		if err != nil {
			return err
		}
		e, kind := localHandler(a, f.path)
		p, err := decideLaunch(kind, []string{arg}, cwd)
		if err != nil {
			return err
		}
		plan.web = append(plan.web, p.web...)
		if p.runHandler {
			if app.path != "" && app.path != e.path {
				return refusef("%s: these files open in different apps; open them one at a time", quoteArgs(args))
			}
			app = e
			plan.files = append(plan.files, p.files...)
			plan.runHandler = true
		}
	}
	return runPlan(a, as, plan, app, cwd)
}

// envOpening is set by open-url in the environment of every program it
// starts, to how many open-url calls deep that program is. A program
// that open-url started and that runs an opener again (a session.browser
// wrapper script that calls xdg-open, say) would otherwise loop.
const envOpening = "AGENT_DISPLAY_OPENING"

// maxOpening is the depth at which open-url refuses. An editor started
// for a file can still open a link in the browser, and that browser can
// still hand a document to its viewer.
const maxOpening = 3

func openingDepth(a *app) int {
	n, err := strconv.Atoi(a.getenv(envOpening))
	if err != nil || n < 0 {
		if a.getenv(envOpening) != "" {
			return maxOpening
		}
		return 0
	}
	return n
}

// openingGuard refuses a call made by a program that open-url started
// maxOpening levels deep.
func openingGuard(a *app) error {
	if v := a.getenv(envOpening); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 0 {
			return refusef("%s=%s is not a valid depth (a number from 0); something on the session set it", envOpening, strconv.Quote(fence.OneLine(v)))
		}
	}
	if n := openingDepth(a); n >= maxOpening {
		return refusef("%s=%s: the program asking was itself started by open-url %d levels deep, which looks like a loop (a session.browser, or a handler whose own code runs an opener?)", envOpening, strconv.Quote(fence.OneLine(a.getenv(envOpening))), n)
	}
	return nil
}

// openingEnv is env for a program open-url starts.
func openingEnv(a *app, env []string) []string {
	return sessenv.Merge(env, []string{envOpening + "=" + strconv.Itoa(openingDepth(a)+1)})
}

// classifyAll classifies every argument; one that can't be opened
// refuses the whole call.
func classifyAll(args []string, cwd string) ([]string, error) {
	if len(args) > maxOpenURLs {
		return nil, refusef("%d links in one call; at most %d open at once", len(args), maxOpenURLs)
	}
	var urls []string
	for _, arg := range args {
		u, err := classify(arg, cwd)
		if err != nil {
			return nil, err
		}
		urls = append(urls, u)
	}
	return urls, nil
}

// classify returns the URL the session's browser should open for arg:
// an http or https URL with a host, or a local file (a path or a file:
// URL) that localFile accepts, as a file: URL. Anything else is a
// refusal (exit 3).
func classify(arg, cwd string) (string, error) {
	shown := strconv.Quote(fence.OneLine(arg))
	switch {
	case arg == "":
		return "", refusef("an empty argument is not a link")
	case strings.HasPrefix(arg, "-"):
		return "", refusef("%s looks like an option; agent-display's URL opener takes only links and file names", shown)
	case fence.HasControl(arg):
		return "", refusef("%s holds control characters", shown)
	}
	if schemeRE.MatchString(arg) {
		u, err := url.Parse(arg)
		if err != nil {
			return "", refusef("%s is not a valid URL: %v", shown, err)
		}
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			if u.Host == "" {
				return "", refusef("%s has no host", shown)
			}
			return arg, nil
		case "file":
			p, err := fileURLPath(arg)
			if err != nil {
				return "", err
			}
			f, err := localFile(p, arg)
			if err != nil {
				return "", err
			}
			// The query and fragment stay: a page may read them.
			if u.RawQuery != "" {
				f += "?" + u.RawQuery
			}
			if u.Fragment != "" {
				f += "#" + u.EscapedFragment()
			}
			return f, nil
		}
		return "", refusef("%s is a %s: link; on the session only http, https and file links open, in a browser", shown, strings.ToLower(u.Scheme))
	}
	p := arg
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return localFile(p, arg)
}

func isFileURL(arg string) bool {
	return len(arg) >= 5 && strings.EqualFold(arg[:5], "file:")
}

// fileURLPath returns the local path of a file: URL: no host, or
// localhost in any case, and an absolute path.
func fileURLPath(arg string) (string, error) {
	shown := strconv.Quote(fence.OneLine(arg))
	u, err := url.Parse(arg)
	if err != nil {
		return "", refusef("%s is not a valid URL: %v", shown, err)
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", refusef("%s names another host", shown)
	}
	if u.Path == "" || !filepath.IsAbs(u.Path) {
		return "", refusef("%s has no absolute path", shown)
	}
	if _, err := os.Stat(u.Path); err != nil {
		return "", refusef("%s: %s doesn't exist", shown, u.Path)
	}
	return u.Path, nil
}

// localFile checks the absolute path p (from arg) for the browser: after
// resolving symlinks it must be a regular file whose name ends in one of
// openableExt, in any case. It returns the resolved file as a file: URL.
func localFile(p, arg string) (string, error) {
	shown := strconv.Quote(fence.OneLine(arg))
	rp, err := filepath.EvalSymlinks(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", refusef("%s doesn't exist", shown)
	}
	if err != nil {
		return "", refusef("%s: %v", shown, err)
	}
	fi, err := os.Stat(rp)
	if err != nil {
		return "", refusef("%s: %v", shown, err)
	}
	if !fi.Mode().IsRegular() || !slices.Contains(openableExt, strings.ToLower(filepath.Ext(rp))) {
		return "", refusef("%s is not a web page or document (%s) that a browser on the session could show", shown, strings.Join(openableExt, ", "))
	}
	return (&url.URL{Scheme: "file", Path: filepath.Clean(rp)}).String(), nil
}

// quoteArgs quotes args for a one-line message.
func quoteArgs(args []string) string {
	q := make([]string, len(args))
	for i, s := range args {
		q[i] = strconv.Quote(fence.OneLine(s))
	}
	return strings.Join(q, " ")
}

// openOnSession starts the session's browser for urls through the
// session's run op, so the browser is the session's program, on its
// desktop, ended with it.
func openOnSession(a *app, as string, urls []string, cwd string) error {
	what := quoteArgs(urls)
	if len(urls) == 0 {
		what = "a browser"
	}
	s, err := openURLSession(a, what)
	if err != nil {
		return err
	}
	p, err := a.paths()
	if err != nil {
		return refusef("%v", err)
	}
	c, err := a.config()
	if err != nil {
		return refusef("%v", err)
	}
	if len(urls) > maxOpenURLs {
		return refusef("%d links in one call; at most %d open at once", len(urls), maxOpenURLs)
	}
	if ok, err := openInManaged(a, as, s.Name, p.CDPInfo(s.Name), urls); ok || err != nil {
		return err
	}
	bin, err := browserProgram(c.Session.Browser, a.getenv("PATH"))
	if err != nil {
		return err
	}
	profile, snap := p.BrowserProfile(s.Name), snapName(bin)
	if snap != "" {
		// A snap browser can't write a hidden directory in HOME, which
		// the state directory usually is under.
		if sp := p.SnapBrowserProfile(snap, s.Name); sp != "" {
			profile = sp
		}
	}
	cmds := browserArgv(c.Session.Browser, bin, profile, urls)
	usesProfile := len(c.Session.Browser) == 0 || slices.ContainsFunc(c.Session.Browser, func(t string) bool { return strings.Contains(t, "{profile}") })
	profileNote := "profile " + profile
	if snap != "" {
		profileNote = "snap " + snap + ", profile " + profile
	}
	if !usesProfile {
		fmt.Fprintln(a.stderr, "agent-display: warning: session.browser has no {profile}, so the browser runs with its own default profile and may hand the link to a copy running on your real desktop; add --user-data-dir={profile} (Chrome, Chromium) or --profile {profile} --no-remote (Firefox)")
		profileNote = "no private profile"
	} else {
		if err := os.MkdirAll(profile, 0o700); err != nil {
			return refusef("profile directory %s: %v", profile, err)
		}
		if fi, err := os.Lstat(profile); err != nil || !fi.IsDir() {
			return refusef("profile directory %s is not a directory", profile)
		}
		if profile != p.BrowserProfile(s.Name) {
			if err := paths.RecordBrowserProfile(p, s.Name, profile); err != nil {
				fmt.Fprintf(a.stderr, "agent-display: warning: could not record the profile %s for removal when the session ends: %v\n", profile, err)
			}
		}
		if isFirefox(cmds[0][0]) {
			writeFirefoxPrefs(profile)
		}
	}
	if usesProfile && isFirefox(cmds[0][0]) && firefoxRunning(profile) {
		if len(urls) == 0 {
			return refusef("Firefox is already running on session %s with its profile; use that window", s.Name)
		}
		return refusef("Firefox is already running on session %s with its profile, and agent-display starts it with --no-remote, so it can't take another link; open %s in that window, or set session.browser to a Chrome or Chromium", s.Name, quoteArgs(urls))
	}
	if cwd == "" {
		cwd = "/"
	}
	sock := p.ControlSock(s.Name)
	env := openingEnv(a, a.environ)
	var started []proto.RunReply
	for i, argv := range cmds {
		shown := urls
		if len(cmds) > 1 {
			shown = urls[i : i+1]
		}
		var r proto.RunReply
		if err := proto.Call(a.ctx, sock, proto.Request{Op: proto.OpRun, Argv: argv, Cwd: cwd, Env: env}, &r); err != nil {
			return fmt.Errorf("open-url: starting %s on session %s: %w", filepath.Base(argv[0]), s.Name, err)
		}
		started = append(started, r)
		if len(urls) == 0 {
			fmt.Fprintf(a.stderr, "agent-display: %s started %s on session %s (pid %d, log %s, %s)\n", as, filepath.Base(argv[0]), s.Name, r.PID, r.Log, profileNote)
			continue
		}
		fmt.Fprintf(a.stderr, "agent-display: %s opened %s in %s on session %s (pid %d, log %s, %s)\n", as, quoteArgs(shown), filepath.Base(argv[0]), s.Name, r.PID, r.Log, profileNote)
	}
	return checkStarted(a, sock, started)
}

// openInManaged opens urls in new tabs of the session's managed browser
// (`agent-display browser`) when one runs, so a program's links land
// in the browser the agent drives. It reports whether it handled them.
// Without a managed browser, or when it can't be reached, open-url
// starts its own browser as before.
func openInManaged(a *app, as, session, infoPath string, urls []string) (bool, error) {
	info, err := cdp.ReadInfo(infoPath)
	if err != nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Second)
	defer cancel()
	for i, u := range urls {
		if err := cdp.OpenTab(ctx, info, u); err != nil {
			if i == 0 {
				fmt.Fprintf(a.stderr, "agent-display: warning: the managed browser on session %s did not open the link (%s); starting another browser\n", session, firstLine(err))
				return false, nil
			}
			return true, fmt.Errorf("open-url: the managed browser on session %s opened %s but not %s: %w", session, quoteArgs(urls[:i]), quoteArgs(urls[i:]), err)
		}
	}
	if len(urls) == 0 {
		fmt.Fprintf(a.stderr, "agent-display: %s: the managed browser already runs on session %s\n", as, session)
		return true, nil
	}
	fmt.Fprintf(a.stderr, "agent-display: %s opened %s in the managed browser on session %s\n", as, quoteArgs(urls), session)
	return true, nil
}

// startCheckWait is how long open-url waits before it looks whether the
// browser it started has already failed.
var startCheckWait = time.Second

// checkStarted waits startCheckWait and fails when a browser it started
// has already exited with a non-zero status or a signal, as the
// session's run list reports it. A browser that handed the link to
// one already running exits 0 and is fine.
func checkStarted(a *app, sock string, started []proto.RunReply) error {
	select {
	case <-time.After(startCheckWait):
	case <-a.ctx.Done():
		return nil
	}
	var gone []proto.RunReply
	for _, r := range started {
		if r.PID > 0 && !pidRunning(r.PID) {
			gone = append(gone, r)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	var info struct {
		Runs []proto.RunInfo `json:"runs"`
	}
	if err := proto.Call(a.ctx, sock, proto.Request{Op: proto.OpInfo}, &info); err != nil {
		return nil
	}
	for _, r := range gone {
		for _, ri := range info.Runs {
			if ri.PID != r.PID || ri.EndedAt == nil {
				continue
			}
			how := ""
			switch {
			case ri.Signal != "":
				how = "was killed by " + ri.Signal
			case ri.ExitCode != nil && *ri.ExitCode != 0:
				how = "exited with status " + strconv.Itoa(*ri.ExitCode)
			}
			if how != "" {
				return &proto.ExitError{Code: 1, Err: fmt.Errorf("open-url: the browser (pid %d) %s within a second of starting; see its log %s", r.PID, how, r.Log)}
			}
		}
	}
	return nil
}

// pidRunning reports whether pid is a process that has not exited.
var pidRunning = func(pid int) bool {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// The state follows the command name in parentheses.
	i := strings.LastIndexByte(string(b), ')')
	return i < 0 || i+2 >= len(b) || (b[i+2] != 'Z' && b[i+2] != 'X')
}

// openURLSession returns the session named by AGENT_DISPLAY_SESSION, or a
// refusal (exit 3) saying it has ended: a shim left in a shell's PATH
// after its session stopped must never fall through to the real opener.
// With --session-id it must also be the session the shim was written
// for, not a newer one that took the name.
func openURLSession(a *app, what string) (proto.SessionInfo, error) {
	name := a.getenv(sessenv.EnvSession)
	if name == "" {
		return proto.SessionInfo{}, refusef("%s is not set, so there is no session to open %s on (open-url only runs from programs on a session)", sessenv.EnvSession, what)
	}
	s, err := findSession(a, name)
	if err != nil {
		return proto.SessionInfo{}, refusef("session %s has ended or is not ready (%s)", strconv.Quote(fence.OneLine(name)), firstLine(err))
	}
	if a.openSID != "" && a.openSID != sessenv.SessionID(s.PID, s.Start) {
		return proto.SessionInfo{}, refusef("session %s has ended (this program belongs to an earlier session of that name; the one running now is another)", strconv.Quote(fence.OneLine(name)))
	}
	return s, nil
}

func firstLine(err error) string {
	l, _, _ := strings.Cut(err.Error(), "\n")
	return l
}

// desktopOpeners are the --as values of the desktops' own openers.
var desktopOpeners = []string{"gnome-open", "kde-open", "kde-open5", "kde-open6", "kfmclient", "exo-open", "qtxdg-mat",
	"enlightenment_open", "dde-open", "pcmanfm", "pcmanfm-qt", "mate-open", "gvfs-open"}

// desktopOpenerProbe reports whether args are the check xdg-open makes
// that a desktop's opener is installed: `--help`, `--version` or
// `-version` alone, or `qtxdg-mat open --help`.
func desktopOpenerProbe(as string, args []string) bool {
	if !slices.Contains(desktopOpeners, as) {
		return false
	}
	if as == "qtxdg-mat" && len(args) == 2 && args[0] == "open" {
		args = args[1:]
	}
	return len(args) == 1 && slices.Contains([]string{"--help", "--version", "-version"}, args[0])
}
