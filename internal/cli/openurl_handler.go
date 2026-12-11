package cli

// open-url's handler launches: deciding whether a desktop file's handler
// runs or the session's browser opens the arguments, finding the
// handler's real program outside the shim directories, and running its
// Exec line on the session.

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// The decision for a handler launch, shared by --as handler (a shadow
// desktop file's Exec), --as gio-launch-desktop (GIO and GTK launches)
// and the general openers for local files (openGeneral). "Supplied"
// arguments are the files and URLs the caller asked the handler to
// open; for a GIO launch, the ones that come from the Exec line's file
// and URL codes, not its fixed arguments. The handler is the user's
// real desktop file for the id; for a general opener, the one the real
// xdg-mime names for the file's type.
//
//	supplied arguments      browser handler        other handler            handler unknown
//	URI, scheme not         refuse the whole       refuse the whole         refuse the whole
//	  http/https/file         launch                 launch                   launch
//	http, https             session's browser      session's browser        session's browser
//	local file (path or     session's browser      the real handler's Exec  session's browser
//	  file: URL)              (web page or           on the session, with     (web page or
//	                          document; else         the files (must exist)   document; else
//	                          refuse)                                         refuse)
//	none                    session's browser,     the real handler's Exec  refuse
//	                          no URL                 on the session, no files
//
// The first row is checked for every argument before anything starts.
// A browser handler is one whose MimeType declares http, https,
// text/html or application/xhtml+xml, or whose program is a browser
// open-url knows; it never runs, since it would use the user's own
// profile. --as handler refuses an id whose real file can't be found or
// read before it gets here, so "unknown" only happens for a GIO launch
// without a readable GIO_LAUNCHED_DESKTOP_FILE.

// launchPlan is the decision table's outcome for one launch.
type launchPlan struct {
	// web are URLs to open in the session's browser.
	web []string
	// startBrowser starts the session's browser with no URL.
	startBrowser bool
	// files are local files for the real handler, none for an app start.
	files []handlerFile
	// runHandler runs the real handler's Exec on the session.
	runHandler bool
	// term is the terminal emulator command GLib put in front of a
	// Terminal=true handler, kept in front of the handler's command.
	term []string
}

// decideLaunch applies the decision table above.
func decideLaunch(kind int, supplied []string, cwd string) (launchPlan, error) {
	var plan launchPlan
	if len(supplied) > maxOpenURLs {
		return plan, refusef("%d links in one call; at most %d open at once", len(supplied), maxOpenURLs)
	}
	for _, arg := range supplied {
		if err := schemeAllowed(arg); err != nil {
			return plan, err
		}
	}
	if len(supplied) == 0 {
		switch kind {
		case handlerBrowser:
			plan.startBrowser = true
		case handlerOther:
			plan.runHandler = true
		default:
			return plan, refusef("an app start with no desktop file to tell what the app is")
		}
		return plan, nil
	}
	for _, arg := range supplied {
		if isWebURL(arg) || kind != handlerOther {
			u, err := classify(arg, cwd)
			if err != nil {
				return plan, err
			}
			plan.web = append(plan.web, u)
			continue
		}
		f, err := handlerLocal(arg, cwd)
		if err != nil {
			return plan, err
		}
		plan.files = append(plan.files, f)
	}
	plan.runHandler = len(plan.files) > 0
	return plan, nil
}

// schemeAllowed refuses a URI whose scheme is not http, https or file.
func schemeAllowed(arg string) error {
	if !schemeRE.MatchString(arg) {
		return nil
	}
	scheme, _, _ := strings.Cut(arg, ":")
	switch strings.ToLower(scheme) {
	case "http", "https", "file":
		return nil
	}
	return refusef("%s is a %s: link; on the session only http, https and file links open, in a browser", strconv.Quote(fence.OneLine(arg)), strings.ToLower(scheme))
}

func isWebURL(arg string) bool {
	scheme, _, ok := strings.Cut(arg, ":")
	return ok && schemeRE.MatchString(arg) && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https"))
}

// handlerLocal checks a local file for a non-browser handler: a path
// (relative to cwd) or a local file: URL, which must exist. The file is
// made absolute here, before the handler's Path= can change the working
// directory: %f gets the absolute path and %u a file: URI of it.
func handlerLocal(arg, cwd string) (handlerFile, error) {
	shown := strconv.Quote(fence.OneLine(arg))
	switch {
	case arg == "":
		return handlerFile{}, refusef("an empty argument is not a file")
	case fence.HasControl(arg):
		return handlerFile{}, refusef("%s holds control characters", shown)
	case isFileURL(arg):
		p, err := fileURLPath(arg)
		if err != nil {
			return handlerFile{}, err
		}
		return localHandlerFile(p), nil
	case strings.HasPrefix(arg, "-"):
		return handlerFile{}, refusef("%s looks like an option, not a file", shown)
	}
	p := arg
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	if !filepath.IsAbs(p) {
		return handlerFile{}, refusef("%s is a relative path and the working directory is unknown", shown)
	}
	if _, err := os.Stat(p); err != nil {
		return handlerFile{}, refusef("%s doesn't exist", shown)
	}
	return localHandlerFile(p), nil
}

func localHandlerFile(p string) handlerFile {
	p = filepath.Clean(p)
	return handlerFile{path: p, uri: (&url.URL{Scheme: "file", Path: p}).String()}
}

// localHandler returns the user's default app for the local file p and
// what kind it is, as the real xdg-mime names it (`query filetype`, then
// `query default`), read from the real desktop file. Anything that
// fails on the way, or an answer that is agent-display's own desktop
// file, is handlerUnknown.
func localHandler(a *app, p string) (deskEntry, int) {
	typ := mimeQuery(a, "query", "filetype", p)
	if typ == "" || strings.HasPrefix(typ, "-") {
		return deskEntry{}, handlerUnknown
	}
	id := mimeQuery(a, "query", "default", typ)
	if sessenv.ValidHandlerID(id) != nil || id == sessenv.OpenDesktopID {
		return deskEntry{}, handlerUnknown
	}
	real, err := sessenv.FindDesktopFile(a.environ, id)
	if err != nil {
		return deskEntry{}, handlerUnknown
	}
	e, kind, err := readEntry(real)
	if err != nil || kind == handlerOther && len(e.exec) == 0 {
		return deskEntry{}, handlerUnknown
	}
	return e, kind
}

// runPlan carries out plan for the real handler e: the browser part
// first, then the handler, which replaces this process.
func runPlan(a *app, as string, plan launchPlan, e deskEntry, cwd string) error {
	if plan.startBrowser || len(plan.web) > 0 {
		if err := openOnSession(a, as, plan.web, cwd); err != nil {
			return err
		}
	}
	if !plan.runHandler {
		return nil
	}
	return runRealHandler(a, e, plan.files, plan.term, cwd)
}

// handlerRoute is `--as handler -- --id ID [--] ARGS...`, the Exec of a
// shadow desktop file: ID is the desktop id it shadows.
func handlerRoute(a *app, as string, rest, term []string, cwd string) error {
	var id string
	switch {
	case len(rest) >= 2 && rest[0] == "--id":
		id, rest = rest[1], rest[2:]
	case len(rest) >= 1 && strings.HasPrefix(rest[0], "--id="):
		id, rest = strings.TrimPrefix(rest[0], "--id="), rest[1:]
	default:
		return refusef("%s was run without --id", sessenv.HandlerShim)
	}
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if err := sessenv.ValidHandlerID(id); err != nil {
		return refusef("%s is not a desktop id: %v", strconv.Quote(fence.OneLine(id)), err)
	}
	real, err := sessenv.FindDesktopFile(a.environ, id)
	if err != nil {
		return refusef("the desktop file for %s was not found outside the session's shim directories", id)
	}
	e, kind, err := readEntry(real)
	if err != nil {
		return refusef("the desktop file %s can't be read: %v", real, err)
	}
	if kind == handlerOther && len(e.exec) == 0 {
		return refusef("the desktop file %s has no usable Exec line", real)
	}
	plan, err := decideLaunch(kind, rest, cwd)
	if err != nil {
		return err
	}
	if e.terminal {
		plan.term = term
	}
	return runPlan(a, as, plan, e, cwd)
}

// launchDesktop handles a GIO desktop-file launch: args is the command
// line GLib built from the desktop file GIO_LAUNCHED_DESKTOP_FILE. A
// shadow desktop file's command line (the handler shim) goes to
// handlerRoute. Otherwise the arguments the caller supplied are told
// from the Exec line's fixed ones by matching args against that Exec
// line, and the decision table above applies, with the launched file
// as the real handler. When the file can't be read, or its Exec doesn't
// match, the supplied arguments are taken to be every link and every
// existing file in args after the program (everything else is a handler
// option); a handler other than a browser is then refused, since what it
// would be asked to open can't be told.
func launchDesktop(a *app, args []string, cwd string) error {
	if len(args) == 0 {
		return refusef("%s was given no command", sessenv.LaunchShim)
	}
	// A Terminal=true shadow has the terminal emulator in front.
	for k := 0; k < len(args) && k <= maxTermPrefix; k++ {
		if baseName(args[k]) == sessenv.HandlerShim {
			if !validTerm(args[:k]) {
				return refusef("%s in front of %s is not a terminal emulator command (a known terminal with -e, -x or --)", quoteArgs(args[:k]), sessenv.HandlerShim)
			}
			return handlerRoute(a, sessenv.LaunchShim, args[k+1:], args[:k], cwd)
		}
	}
	e, kind, err := readEntry(a.getenv("GIO_LAUNCHED_DESKTOP_FILE"))
	if err != nil {
		kind = handlerUnknown
	}
	supplied, k, ok := matchExec(e, args, e.terminal)
	if !ok {
		if kind == handlerOther {
			return refusef("%s does not match the Exec line of %s, so the files it was asked to open can't be told from its options", quoteArgs(args), e.path)
		}
		supplied = guessSupplied(args[1:], cwd)
	}
	plan, err := decideLaunch(kind, supplied, cwd)
	if err != nil {
		return err
	}
	if !validTerm(args[:k]) {
		return refusef("%s in front of %s is not a terminal emulator command (a known terminal with -e, -x or --)", quoteArgs(args[:k]), baseName(args[k]))
	}
	plan.term = args[:k]
	return runPlan(a, sessenv.LaunchShim, plan, e, cwd)
}

// guessSupplied picks the links and existing files out of a command
// line whose template is unknown.
func guessSupplied(args []string, cwd string) []string {
	var out []string
	for _, arg := range args {
		if schemeRE.MatchString(arg) {
			out = append(out, arg)
			continue
		}
		if arg == "" || fence.HasControl(arg) || strings.HasPrefix(arg, "-") {
			continue
		}
		p := arg
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		if _, err := os.Stat(p); err == nil {
			out = append(out, arg)
		}
	}
	return out
}

// runRealHandler runs the real handler e for files on the session, once
// the session is known to be live: its Exec with the field codes
// expanded, exec'd in place of open-url, so the program stays in the run
// that started the launch. A handler whose Exec takes one file is run
// once per file; all but the last of those start through the session's
// run op. Every command line is built and checked before any starts.
// A Terminal=true handler with no terminal in front gets one
// (findTerminal).
func runRealHandler(a *app, e deskEntry, files []handlerFile, term []string, cwd string) error {
	what := "the app " + strconv.Quote(fence.OneLine(e.name))
	if len(files) > 0 {
		args := make([]string, len(files))
		for i, f := range files {
			args[i] = f.path
		}
		what = quoteArgs(args)
	}
	s, err := openURLSession(a, what)
	if err != nil {
		return err
	}
	if e.dir != "" {
		if fi, err := os.Stat(e.dir); err == nil && fi.IsDir() {
			cwd = e.dir
		}
	}
	env := openingEnv(a, sessenv.Merge(a.environ, []string{
		"GIO_LAUNCHED_DESKTOP_FILE=" + e.path,
		"GIO_LAUNCHED_DESKTOP_FILE_PID=" + strconv.Itoa(os.Getpid()),
	}))
	runs := [][]handlerFile{files}
	if len(files) > 1 && !hasListCode(e.exec) {
		runs = nil
		for _, f := range files {
			runs = append(runs, []handlerFile{f})
		}
	}
	if e.terminal && len(term) == 0 {
		if term = findTerminal(a); term == nil {
			return refusef("%s has Terminal=true and no terminal emulator (%s) was found outside agent-display's shim directories", e.path, strings.Join(terminalCmds, ", "))
		}
	}
	var argvs [][]string
	for _, r := range runs {
		x, src, err := expandExecSrc(e, r)
		if err != nil {
			return refusef("the Exec line of %s has %v, where a file name could become shell syntax", e.path, err)
		}
		if len(x) == 0 {
			return refusef("the Exec line of %s is empty", e.path)
		}
		if x, err = resolveHandler(a, e, x, what); err != nil {
			return err
		}
		// The check again on the command line that runs: the terminal in
		// front, and the paths resolveHandler put in (it keeps the
		// words' places).
		argv := append(slices.Clone(term), x...)
		if err := checkShellData(argv, append(make([]argSource, len(term)), src...)); err != nil {
			return refusef("the Exec line of %s has %v, where a file name could become shell syntax", e.path, err)
		}
		argvs = append(argvs, argv)
	}
	path, err := realProgram(a, argvs[0][0], cwd)
	if err != nil {
		return &proto.ExitError{Code: proto.ExitNotFound, Err: fmt.Errorf("open-url: %s: %w", e.path, err)}
	}
	p, err := a.paths()
	if err != nil {
		return refusef("%v", err)
	}
	for _, argv := range argvs[:len(argvs)-1] {
		var reply proto.RunReply
		argv = append([]string{path}, argv[1:]...)
		if err := proto.Call(a.ctx, p.ControlSock(s.Name), proto.Request{Op: proto.OpRun, Argv: argv, Cwd: cwd, Env: env}, &reply); err != nil {
			return fmt.Errorf("open-url: starting %s on session %s: %w", baseName(argv[0]), s.Name, err)
		}
	}
	argv := argvs[len(argvs)-1]
	// VS Code and the like pass the file to a copy already running on the
	// real desktop; open-url can't stop that, so it says so, as run does.
	if w := sessenv.ChromeWarning(unwrapArgv(argv[len(term):])); w != "" {
		fmt.Fprintln(a.stderr, "agent-display: "+w)
	}
	if cwd != "" {
		_ = os.Chdir(cwd)
	}
	err = execve(path, argv, env)
	return &proto.ExitError{Code: proto.ExitNotExecutable, Err: fmt.Errorf("open-url: %s: %s: %w", e.path, path, err)}
}

// terminalCmds are the terminal emulators a Terminal=true handler runs
// in when nothing put one in front, in the order findTerminal tries
// them, as GIO does: xdg-terminal-exec takes the command as is, the
// others after -e.
var terminalCmds = []string{"xdg-terminal-exec", "x-terminal-emulator", "xterm"}

// findTerminal returns the terminal command for a Terminal=true
// handler, found outside the shim directories, or nil.
func findTerminal(a *app) []string {
	for _, n := range terminalCmds {
		if p, err := lookReal(n, a.getenv("PATH")); err == nil {
			if n == "xdg-terminal-exec" {
				return []string{p}
			}
			return []string{p, "-e"}
		}
	}
	return nil
}

// openerNames are programs that open a file or link with some other
// app: a handler that is one would hand the file back to open-url's
// shims, or to the user's real desktop.
var openerNames = []string{"xdg-open", "gio", "gnome-open", "kfmclient", "exo-open", "mate-open", "gvfs-open",
	"qtxdg-mat", "enlightenment_open", "dde-open", "x-www-browser", "sensible-browser", "gnome-www-browser", "www-browser"}

func isOpenerName(n string) bool {
	return slices.Contains(openerNames, n) || strings.HasPrefix(n, "kde-open")
}

// realProgram resolves a handler's program: a path as is (relative to
// cwd), a bare name in PATH outside every shim directory, so a handler
// named like a shim (pcmanfm) runs the real program and not open-url
// again.
func realProgram(a *app, name, cwd string) (string, error) {
	if strings.Contains(name, "/") {
		return sessenv.LookPath(name, nil, cwd)
	}
	return lookReal(name, a.getenv("PATH"))
}

// resolveHandler refuses a handler command line whose program, after
// the launch wrappers, is an opener, and gives that program its real
// path when it is a bare name behind a wrapper (so env and the others
// don't find a shim in PATH). The first command of a POSIX shell's -c
// string (shellFirstWords, then the wrappers) gets the same: an opener
// there is refused, and a bare name the shell would find first in a
// shim directory becomes the real program's path, quoted. what names
// the files.
func resolveHandler(a *app, e deskEntry, argv []string, what string) ([]string, error) {
	off := max(innerIndex(argv), 0)
	if n := baseName(argv[off]); isOpenerName(n) {
		return nil, refusef("the handler for %s is an opener (%s, from %s)", what, n, e.path)
	}
	notFound := func(err error) error {
		return &proto.ExitError{Code: proto.ExitNotFound, Err: fmt.Errorf("open-url: %s: %w", e.path, err)}
	}
	if off > 0 && !strings.Contains(argv[off], "/") {
		p, err := lookReal(argv[off], a.getenv("PATH"))
		if err != nil {
			return nil, notFound(err)
		}
		argv = slices.Clone(argv)
		argv[off] = p
	}
	sh := shellCmdIndex(argv)
	if sh < 0 {
		return argv, nil
	}
	words := shellFirstWords(argv[sh])
	if len(words) == 0 {
		return argv, nil
	}
	w := words[max(innerIndex(wordTexts(words)), 0)]
	if n := baseName(w.text); isOpenerName(n) {
		return nil, refusef("the handler for %s is an opener (%s, in the shell command of %s)", what, n, e.path)
	}
	if !strings.Contains(w.text, "/") && plainShellWord(argv[sh], w) && shimFirst(w.text, a.getenv("PATH")) {
		p, err := lookReal(w.text, a.getenv("PATH"))
		if err != nil {
			return nil, notFound(err)
		}
		argv = slices.Clone(argv)
		argv[sh] = argv[sh][:w.i] + shellQuote(p) + argv[sh][w.i+len(w.text):]
	}
	return argv, nil
}

// readEntry reads the desktop file at path (symlinks followed, regular
// files only) and says what kind of handler it is. A file whose Exec is
// not UTF-8, or has more than one file or URL code (whose expansion
// can't be told apart), is an error.
func readEntry(path string) (deskEntry, int, error) {
	if path == "" || !filepath.IsAbs(path) {
		return deskEntry{}, handlerUnknown, errors.New("no absolute path")
	}
	b, err := sessenv.ReadDesktopFile(path)
	if err != nil {
		return deskEntry{}, handlerUnknown, err
	}
	kv := sessenv.ParseDesktopEntry(b)
	if !utf8.ValidString(kv["Exec"]) {
		return deskEntry{}, handlerUnknown, errors.New("its Exec line is not valid UTF-8")
	}
	e := deskEntry{path: path, name: unescapeValue(kv["Name"]), icon: unescapeValue(kv["Icon"]), dir: unescapeValue(kv["Path"])}
	for k, v := range kv {
		if strings.HasPrefix(k, "Name[") {
			e.names = append(e.names, unescapeValue(v))
		}
	}
	e.terminal = strings.EqualFold(strings.TrimSpace(kv["Terminal"]), "true")
	if !filepath.IsAbs(e.dir) {
		e.dir = ""
	}
	if x := strings.TrimSpace(kv["Exec"]); x != "" {
		if args, err := splitExec(unescapeValue(x)); err == nil && len(args) > 0 {
			e.exec = args
		}
	}
	if fileCodes(e.exec) > 1 {
		return deskEntry{}, handlerUnknown, errors.New("its Exec line has more than one file or URL field code")
	}
	kind := handlerOther
	for m := range strings.SplitSeq(kv["MimeType"], ";") {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "x-scheme-handler/http", "x-scheme-handler/https", "text/html", "application/xhtml+xml":
			kind = handlerBrowser
		}
	}
	argv := make([]string, len(e.exec))
	for i, a := range e.exec {
		argv[i] = a.text
	}
	if execBrowser(argv) {
		kind = handlerBrowser
	}
	// GLib, KDE and xdg-open append the file to an Exec without a file
	// or URL code.
	if len(e.exec) > 0 && fileCodes(e.exec) == 0 {
		e.exec = append(e.exec, execArg{text: "%f"})
	}
	return e, kind, nil
}

// execReal runs the real tool name (gio, xdg-settings, xdg-mime) found
// in PATH outside every agent-display shim directory.
func execReal(a *app, name string, args []string) error {
	bin, err := lookReal(name, a.getenv("PATH"))
	if err != nil {
		return &proto.ExitError{Code: proto.ExitNotFound, Err: fmt.Errorf("%s: %w", name, err)}
	}
	env := a.environ
	if name == asXDGMime {
		// The file type and default app never depend on desktop variables
		// a program on the session set.
		env = sessenv.PinDesktop(env)
	}
	err = execve(bin, append([]string{name}, args...), env)
	return &proto.ExitError{Code: proto.ExitNotExecutable, Err: fmt.Errorf("%s: %s: %w", name, bin, err)}
}

// lookReal finds the executable name in path (DefaultPath when empty),
// skipping relative entries and agent-display shim directories, whether
// this session's, an outer session's or a stopped one's.
func lookReal(name, path string) (string, error) {
	if path == "" {
		path = sessenv.DefaultPath
	}
	for _, d := range filepath.SplitList(path) {
		if d == "" || !filepath.IsAbs(d) || isShimDir(d) {
			continue
		}
		if p, ok := inDirs(name, []string{d}); ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found in PATH (agent-display's shim directories skipped)", name)
}

// shimMarker is in every agent-display launcher shim.
const shimMarker = "open-url --as"

// isShimDir reports whether dir is an agent-display shim directory: it
// holds a gio-launch-desktop file that runs open-url.
func isShimDir(dir string) bool {
	f, err := os.Open(filepath.Join(dir, sessenv.LaunchShim))
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	b := make([]byte, 4<<10)
	n, _ := io.ReadFull(f, b)
	return strings.Contains(string(b[:n]), shimMarker)
}

// shimDirs returns the shim directories of the session named by
// AGENT_DISPLAY_SESSION, when it is live and matches --session-id.
func shimDirs(a *app) (sessenv.Display, bool) {
	name := a.getenv(sessenv.EnvSession)
	if name == "" {
		return sessenv.Display{}, false
	}
	s, err := findSession(a, name)
	if err != nil || a.openSID != "" && a.openSID != sessenv.SessionID(s.PID, s.Start) {
		return sessenv.Display{}, false
	}
	p, err := a.paths()
	if err != nil {
		return sessenv.Display{}, false
	}
	d := sessenv.ForSession(s, p)
	return d, d.Data != "" && d.Shims != ""
}
