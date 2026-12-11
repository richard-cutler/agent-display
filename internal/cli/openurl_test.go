package cli

// Tests for open-url's own arguments, classification, browser command
// lines and the xdg-settings and xdg-mime shims (openurl.go,
// openurl_browser.go, openurl_defaults.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// TestOpenURLClassify checks which arguments open on the session and
// which are refused with exit 3.
func TestOpenURLClassify(t *testing.T) {
	dir := testutil.TempDir(t)
	for _, f := range []string{"page.html", "doc.PDF", "pic.svg", "notes.txt", "x.xhtml"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "d.html"), 0o700); err != nil {
		t.Fatal(err)
	}
	ok := map[string]string{
		"http://127.0.0.1:8080/x?y=1#z":       "http://127.0.0.1:8080/x?y=1#z",
		"HTTPS://example.com":                 "HTTPS://example.com",
		"file://" + dir + "/page.html":        "file://" + dir + "/page.html",
		"file://LOCALHOST" + dir + "/x.xhtml": "file://" + dir + "/x.xhtml",
		"page.html":                           "file://" + dir + "/page.html",
		dir + "/doc.PDF":                      "file://" + dir + "/doc.PDF",
		"./pic.svg":                           "file://" + dir + "/pic.svg",
		"x.xhtml":                             "file://" + dir + "/x.xhtml",
	}
	for in, want := range ok {
		got, err := classify(in, dir)
		if err != nil || got != want {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"mailto:x@y", "ftp://h/f", "javascript:alert(1)", "about:blank", "-h", "--version",
		"http://", "http:///path", "file://otherhost/etc/passwd", "file:", "notes.txt", "missing.html", "d.html", "",
		"http://a\nb", "zoommtg://zoom.us/join",
		"file://" + dir + "/notes.txt", "file:///etc/passwd", "file://" + dir + "/missing.html", "file:relative.html"} {
		_, err := classify(in, dir)
		if ExitCode(err) != exitOpenRefused || !strings.Contains(err.Error(), "nothing was started") {
			t.Errorf("%q: %v (exit %d), want a refusal", in, err, ExitCode(err))
		}
	}
}

// TestFileURIRoundTrip: the file: URI of a name parses back to the same
// path.
func TestFileURIRoundTrip(t *testing.T) {
	for _, p := range []string{"/tmp/a b.txt", "/tmp/a#b.txt", "/tmp/a?b.txt", "/tmp/50%.txt", "/tmp/caf\xe9.txt", "/tmp/x\\y.txt", "/tmp/a;b.txt", "/tmp/é.txt"} {
		f := localHandlerFile(p)
		u, err := url.Parse(f.uri)
		if err != nil || u.Path != p {
			t.Errorf("%q -> %s: %v", p, f.uri, err)
		}
	}
}

// TestOpenURLFileQuery: a file: URL keeps its query and fragment.
func TestOpenURLFileQuery(t *testing.T) {
	dir := testutil.TempDir(t)
	p := filepath.Join(dir, "page.html")
	os.WriteFile(p, nil, 0o600)
	for in, want := range map[string]string{
		"file://" + p + "?a=1&b=2#sec": "file://" + p + "?a=1&b=2#sec",
		"file://" + p + "#x%20y":       "file://" + p + "#x%20y",
		"file://" + p:                  "file://" + p,
	} {
		if got, err := classify(in, dir); err != nil || got != want {
			t.Errorf("classify(%q) = %q %v, want %q", in, got, err, want)
		}
	}
}

// TestOpenURLBrowserArgv checks the command lines for each browser and
// for a session.browser template.
func TestOpenURLBrowserArgv(t *testing.T) {
	urls := []string{"http://a/", "http://b/"}
	dir := fakeBrowsers(t, "chromium", "firefox")
	cmds, err := browserCommands(nil, "/s/browser-profile", urls, "")
	want := [][]string{{dir + "/chromium", "--user-data-dir=/s/browser-profile", "--no-first-run", "--no-default-browser-check", "http://a/", "http://b/"}}
	if err != nil || !slices.EqualFunc(cmds, want, slices.Equal) {
		t.Errorf("chromium: %q %v", cmds, err)
	}
	// Chrome comes before Chromium, Chromium before Firefox.
	dir = fakeBrowsers(t, "firefox", "google-chrome-stable", "chromium-browser")
	if cmds, _ := browserCommands(nil, "/p", urls[:1], ""); cmds[0][0] != dir+"/google-chrome-stable" {
		t.Errorf("order: %q", cmds)
	}
	dir = fakeBrowsers(t, "firefox-esr")
	cmds, err = browserCommands(nil, "/p", urls[:1], "")
	if err != nil || !slices.Equal(cmds[0], []string{dir + "/firefox-esr", "--profile", "/p", "--no-remote", "http://a/"}) {
		t.Errorf("firefox: %q %v", cmds, err)
	}
	fakeBrowsers(t)
	if _, err := browserCommands(nil, "/p", urls, ""); ExitCode(err) != exitOpenRefused || !strings.Contains(err.Error(), "no browser found") {
		t.Errorf("none: %v", err)
	}

	// A template: {profile} and {url} substituted, once per URL; the
	// program is searched in PATH without the shim directory.
	shim := fakeShimDir(t)
	bin := t.TempDir()
	for _, d := range []string{shim, bin} {
		if err := os.WriteFile(filepath.Join(d, "mybrowser"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmds, err = browserCommands([]string{"mybrowser", "--profile-dir={profile}", "--open={url}"}, "/p", urls, shim+":"+bin)
	want = [][]string{{bin + "/mybrowser", "--profile-dir=/p", "--open=http://a/"}, {bin + "/mybrowser", "--profile-dir=/p", "--open=http://b/"}}
	if err != nil || !slices.EqualFunc(cmds, want, slices.Equal) {
		t.Errorf("template: %q %v", cmds, err)
	}
	cmds, err = browserCommands([]string{bin + "/mybrowser", "--x"}, "/p", urls[:1], "")
	if err != nil || !slices.Equal(cmds[0], []string{bin + "/mybrowser", "--x", "http://a/"}) {
		t.Errorf("template without {url}: %q %v", cmds, err)
	}
	for _, tmpl := range [][]string{{"mybrowser"}, {"rel/mybrowser"}, {"/nonexistent/b"}, {shim + "/mybrowser"}} {
		if _, err := browserCommands(tmpl, "/p", urls, shim); ExitCode(err) != exitOpenRefused {
			t.Errorf("template %q: %v", tmpl, err)
		}
	}
}

// TestBrowserCommandsNoURL: with no URL a session.browser template runs
// once without its {url} elements, and the built-in browser runs once.
func TestBrowserCommandsNoURL(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "mybrowser")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmds, err := browserCommands([]string{"mybrowser", "--profile={profile}", "--app={url}"}, "/p", nil, dir)
	if err != nil || len(cmds) != 1 || !slices.Equal(cmds[0], []string{bin, "--profile=/p"}) {
		t.Errorf("template: %q %v", cmds, err)
	}
	cmds, err = browserCommands([]string{"mybrowser", "{url}"}, "/p", []string{"http://a/"}, dir)
	if err != nil || len(cmds) != 1 || !slices.Equal(cmds[0], []string{bin, "http://a/"}) {
		t.Errorf("template with a URL: %q %v", cmds, err)
	}
}

// TestOpenURLBrowserFlags: Chrome-family templates get the flags that
// keep a fresh profile from asking to be the default, and a Firefox
// profile gets prefs for the same.
func TestOpenURLBrowserFlags(t *testing.T) {
	bin := t.TempDir()
	for _, n := range []string{"chromium", "firefox"} {
		if err := os.WriteFile(filepath.Join(bin, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmds, err := browserCommands([]string{"chromium", "--user-data-dir={profile}", "--no-first-run", "{url}"}, "/p", []string{"http://a/"}, bin)
	want := []string{bin + "/chromium", "--no-default-browser-check", "--user-data-dir=/p", "--no-first-run", "http://a/"}
	if err != nil || !slices.Equal(cmds[0], want) {
		t.Errorf("chromium template: %q %v", cmds, err)
	}
	cmds, err = browserCommands([]string{"firefox", "--profile", "{profile}", "{url}"}, "/p", []string{"http://a/"}, bin)
	if err != nil || !slices.Equal(cmds[0], []string{bin + "/firefox", "--profile", "/p", "http://a/"}) {
		t.Errorf("firefox template: %q %v", cmds, err)
	}
	profile := t.TempDir()
	writeFirefoxPrefs(profile)
	b, err := os.ReadFile(filepath.Join(profile, "user.js"))
	if err != nil || !strings.Contains(string(b), `"browser.shell.checkDefaultBrowser", false`) {
		t.Errorf("user.js %q %v", b, err)
	}
	os.WriteFile(filepath.Join(profile, "user.js"), []byte("mine"), 0o600)
	writeFirefoxPrefs(profile)
	if b, _ := os.ReadFile(filepath.Join(profile, "user.js")); string(b) != "mine" {
		t.Error("user.js overwritten")
	}
}

// TestOpenURLNoProfileTemplate: a session.browser template without
// {profile} opens the link with a warning that the browser has no
// private profile, and no profile directory is made.
func TestOpenURLNoProfileTemplate(t *testing.T) {
	o := newOpenURLEnv(t)
	cfg := filepath.Join(o.e.root, "c.toml")
	bin := filepath.Join(fakeBrowsers(t, "chromium"), "chromium")
	os.WriteFile(cfg, []byte("[session]\nbrowser = [\""+bin+"\", \"{url}\"]\n"), 0o600)
	o.e.vars["AGENT_DISPLAY_CONFIG"] = cfg
	code, msg := o.run("", "xdg-open", "https://example.invalid/")
	if code != 0 || !strings.Contains(msg, "session.browser has no {profile}") || !strings.Contains(msg, "no private profile") || strings.Contains(msg, "profile "+o.e.p.BrowserProfile("demo")) {
		t.Errorf("exit %d, %q", code, msg)
	}
	if _, err := os.Stat(o.e.p.BrowserProfile("demo")); err == nil {
		t.Error("an unused profile directory was created")
	}
}

// TestOpenURLTemplatePrograms: at open time a template program that
// links into a shim directory or to an opener is refused.
func TestOpenURLTemplatePrograms(t *testing.T) {
	shim := fakeShimDir(t)
	bin := t.TempDir()
	os.WriteFile(filepath.Join(shim, "xdg-open"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "xdg-open"), []byte("#!/bin/sh\n"), 0o755)
	if err := os.Symlink(filepath.Join(shim, "xdg-open"), filepath.Join(bin, "mybrowser")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(bin, "xdg-open"), filepath.Join(bin, "other")); err != nil {
		t.Fatal(err)
	}
	for _, prog := range []string{"mybrowser", "other", bin + "/mybrowser"} {
		if _, err := browserCommands([]string{prog, "{url}"}, "/p", []string{"http://a/"}, shim+":"+bin); ExitCode(err) != exitOpenRefused {
			t.Errorf("%s: %v", prog, err)
		}
	}
	if !isShimDir(shim) || isShimDir(bin) {
		t.Error("isShimDir")
	}
}

// TestBrowserTemplateWrappers: session.browser may not name a launch
// wrapper, neither in the file nor at run time through a link.
func TestBrowserTemplateWrappers(t *testing.T) {
	for _, w := range []string{"nohup", "setsid", "env", "timeout", "nice", "/usr/bin/stdbuf", "firejail"} {
		c := config.Defaults()
		c.Owner.Wrappers = append(c.Owner.Wrappers, "firejail")
		c.Session.Browser = []string{w, "xdg-open", "{url}"}
		if err := c.Validate(); err == nil {
			t.Errorf("%s accepted", w)
		}
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "mybrowser")
	if err := os.Symlink("/usr/bin/nohup", link); err == nil {
		if _, err := findProgram(link, ""); err == nil || !strings.Contains(err.Error(), "launch wrapper") {
			t.Errorf("a link to nohup: %v", err)
		}
	}
}

// TestOpenURLCommand runs open-url against a fake session: links start
// the session's browser through the run op, refusals start nothing, and
// gio passes other subcommands to the real gio.
func TestOpenURLCommand(t *testing.T) {
	e := newTestEnv(t)
	s := e.session("demo")
	useSession(t, s, nil)
	fs := e.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		return proto.RunReply{PID: 77, Log: "/l/1.log"}, nil
	})
	dir := fakeBrowsers(t, "chromium")
	e.vars["AGENT_DISPLAY_SESSION"] = "demo"
	run := func(args ...string) (int, string) {
		a, _, errb := e.app()
		return a.main(append([]string{"open-url", "--session-id", "4242-99"}, args...)), errb.String()
	}

	code, msg := run("--as", "xdg-open", "--", "http://127.0.0.1:5173/")
	reqs := fs.requests()
	profile := e.p.BrowserProfile("demo")
	if code != 0 || len(reqs) != 1 || reqs[0].Op != proto.OpRun ||
		!slices.Equal(reqs[0].Argv, []string{dir + "/chromium", "--user-data-dir=" + profile, "--no-first-run", "--no-default-browser-check", "http://127.0.0.1:5173/"}) {
		t.Fatalf("exit %d %q, requests %+v", code, msg, reqs)
	}
	if !strings.Contains(msg, "opened \"http://127.0.0.1:5173/\" in chromium on session demo (pid 77") {
		t.Errorf("message %q", msg)
	}
	if fi, err := os.Stat(profile); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("profile %v %v", fi, err)
	}

	for _, args := range [][]string{
		{"--as", "xdg-open", "--", "mailto:x@y"},
		{"--as", "xdg-open", "--", "--version"},
		{"--as", "xdg-open", "--"},
		{"--as", "x-www-browser", "--", "http://a/", "mailto:x@y"},
		{"--as", "gio", "--", "open", "ssh://h"},
		{"--as", "gio-launch-desktop", "--", "/usr/bin/thunderbird", "--compose"},
	} {
		code, msg := run(args...)
		if code != exitOpenRefused || strings.Count(strings.TrimSpace(msg), "\n") != 0 {
			t.Errorf("%q: exit %d %q", args, code, msg)
		}
	}
	if n := len(fs.requests()); n != 1 {
		t.Errorf("refusals sent %d requests", n-1)
	}

	// A desktop file's handler line: its links open, the handler doesn't run.
	code, msg = run("--as", "gio-launch-desktop", "--", "/usr/bin/incus", "exec", "box", "--", "google-chrome", "https://example.invalid/x")
	reqs = fs.requests()
	if code != 0 || len(reqs) != 2 || reqs[1].Argv[len(reqs[1].Argv)-1] != "https://example.invalid/x" || reqs[1].Argv[0] != dir+"/chromium" {
		t.Errorf("launcher: exit %d %q %+v", code, msg, reqs)
	}

	// gio: open is handled, anything else runs the real gio.
	var execd []string
	swap(t, &execve, func(path string, argv []string, env []string) error {
		execd = append([]string{path}, argv...)
		return errors.New("exec refused in test")
	})
	gio := filepath.Join(t.TempDir(), "gio")
	if err := os.WriteFile(gio, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	shimGio := fakeShimDir(t)
	os.WriteFile(filepath.Join(shimGio, "gio"), nil, 0o755)
	e.vars["PATH"] = shimGio + ":" + filepath.Dir(gio)
	code, _ = run("--as", "gio", "--", "--version")
	if !slices.Equal(execd, []string{gio, "gio", "--version"}) || code == 0 {
		t.Errorf("gio --version: exit %d, exec %q", code, execd)
	}
	execd = nil
	if code, _ := run("--as", "gio", "--", "open", "http://a/"); code != 0 || execd != nil {
		t.Errorf("gio open: exit %d, exec %q", code, execd)
	}

	// No session in the environment, or no browser: refused.
	delete(e.vars, "AGENT_DISPLAY_SESSION")
	if code, msg := run("--as", "xdg-open", "--", "http://a/"); code != exitOpenRefused || !strings.Contains(msg, "AGENT_DISPLAY_SESSION is not set") {
		t.Errorf("no session: %d %q", code, msg)
	}
	e.vars["AGENT_DISPLAY_SESSION"] = "demo"
	fakeBrowsers(t)
	if code, msg := run("--as", "sensible-browser", "--", "http://a/"); code != exitOpenRefused || !strings.Contains(msg, "no browser found") {
		t.Errorf("no browser: %d %q", code, msg)
	}
	if code, _ := run("--as", "nautilus", "--", "http://a/"); code != proto.ExitUsage {
		t.Errorf("bad --as: %d", code)
	}
}

// TestOpenURLCap: at most 16 links per call.
func TestOpenURLCap(t *testing.T) {
	o := newOpenURLEnv(t)
	var urls []string
	for i := range maxOpenURLs + 1 {
		urls = append(urls, fmt.Sprintf("http://h%d.invalid/", i))
	}
	for _, as := range []string{"xdg-open", "gio-launch-desktop"} {
		args := urls
		if as == "gio-launch-desktop" {
			args = append([]string{"work-run"}, urls...)
		}
		if code, msg := o.run("", as, args...); code != exitOpenRefused || !strings.Contains(msg, "at most 16") {
			t.Errorf("%s: exit %d %q", as, code, msg)
		}
	}
	if code, _ := o.run("", "gio", append([]string{"open"}, urls...)...); code != exitOpenRefused {
		t.Errorf("gio open: exit %d", code)
	}
	if code, _ := o.run("", "xdg-open", urls[:maxOpenURLs]...); code != 0 {
		t.Errorf("16 links: exit %d", code)
	}
}

// TestOpenURLStartCheck: a browser that exits non-zero within the wait
// is reported with its log, exit 1; one that exits 0 (it handed the
// link to a running browser) or is still running is fine.
func TestOpenURLStartCheck(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	fakeBrowsers(t, "chromium")
	e.vars["AGENT_DISPLAY_SESSION"] = "demo"
	swap(t, &startCheckWait, 10*time.Millisecond)
	running := false
	swap(t, &pidRunning, func(int) bool { return running })
	var exit *int
	sig := ""
	e.serve(t, "demo", func(_ context.Context, req proto.Request) (any, error) {
		if req.Op == proto.OpRun {
			return proto.RunReply{PID: 77, Log: "/l/1.log"}, nil
		}
		ended := time.Now()
		b, _ := json.Marshal(map[string]any{"runs": []proto.RunInfo{{PID: 76}, {PID: 77, EndedAt: &ended, ExitCode: exit, Signal: sig}}})
		return json.RawMessage(b), nil
	})
	one, zero := 1, 0
	for _, c := range []struct {
		exit    *int
		sig     string
		running bool
		want    int
	}{
		{&one, "", false, 1},
		{nil, "SIGSEGV", false, 1},
		{&zero, "", false, 0},
		{&one, "", true, 0},
	} {
		exit, sig, running = c.exit, c.sig, c.running
		a, _, errb := e.app()
		code := a.main([]string{"open-url", "--as", "xdg-open", "--session-id", "4242-99", "--", "https://example.invalid/"})
		if code != c.want || c.want == 1 && !strings.Contains(errb.String(), "see its log /l/1.log") {
			t.Errorf("exit code %v signal %q running %v: exit %d, %q", c.exit, c.sig, c.running, code, errb)
		}
	}
}

// TestOpenURLSessionID: a shim of an ended session refuses on a new
// session of the same name.
func TestOpenURLSessionID(t *testing.T) {
	o := newOpenURLEnv(t)
	run := func(sid string) (int, string) {
		a, _, errb := o.e.app()
		return a.main([]string{"open-url", "--as", "xdg-open", "--session-id", sid, "--", "https://example.invalid/"}), errb.String()
	}
	if code, msg := run("4242-98"); code != exitOpenRefused || !strings.Contains(msg, `session "demo" has ended`) {
		t.Errorf("old session id: exit %d, %q", code, msg)
	}
	if n := len(o.fs.requests()); n != 0 {
		t.Errorf("%d run requests", n)
	}
	if code, msg := run("4242-99"); code != 0 || len(o.fs.requests()) != 1 {
		t.Errorf("this session's id: exit %d, %q", code, msg)
	}
}

// TestOpenURLSessionIDRequired: every shim call carries a well-formed
// --session-id.
func TestOpenURLSessionIDRequired(t *testing.T) {
	o := newOpenURLEnv(t)
	for _, args := range [][]string{
		{"open-url", "--as", "xdg-open", "--", "https://example.invalid/"},
		{"open-url", "--as", "xdg-open", "--session-id", "", "--", "https://example.invalid/"},
		{"open-url", "--as", "xdg-open", "--session-id", "abc", "--", "https://example.invalid/"},
		{"open-url", "--as", "xdg-open", "--session-id", "4242-99x", "--", "https://example.invalid/"},
		{"open-url", "--as", "xdg-mime", "--", "query", "default", "text/plain"},
		{"open-url", "--as", "gio", "--", "info", "/"},
		{"open-url", "--as", "gio-launch-desktop", "--", "x"},
	} {
		a, _, errb := o.e.app()
		if code := a.main(args); code != exitOpenRefused || !strings.Contains(errb.String(), "--session-id") {
			t.Errorf("%q: exit %d, %q", args, code, errb)
		}
	}
	if n := len(o.fs.requests()); n != 0 {
		t.Errorf("%d run requests", n)
	}
}

// TestEndedSessionFirst: every route says the session has ended before
// any other refusal.
func TestEndedSessionFirst(t *testing.T) {
	t.Chdir(".") // runRealHandler changes directory before its (faked) exec
	h := newHandlerEnv(t)
	notes := h.file(t, "notes.txt", "hi\n", 0o600)
	for _, c := range [][]string{
		{"x-www-browser", notes}, {"sensible-browser", notes}, {"exo-open", "--launch", "WebBrowser", notes},
		{"exo-open", "--launch", "MailReader"}, {"kfmclient", "copy", "a", "b"}, {"qtxdg-mat", "def-app"},
		{"xdg-open", "mailto:a@b"}, {"xdg-open", "--help"}, {"gio-launch-desktop", "x"}, {"handler", "--id", "myedit.desktop", "--", notes},
		{"pcmanfm", "-w", "x"},
	} {
		a, _, errb := h.e.app()
		args := append([]string{"open-url", "--as", c[0], "--session-id", "4242-98", "--"}, c[1:]...)
		if code := a.main(args); code != exitOpenRefused || !strings.Contains(errb.String(), "has ended") {
			t.Errorf("%q: exit %d, %q", c, code, errb)
		}
	}
}

// TestOpenURLLoop: a session.browser that runs an opener again (here a
// script, which the config can't see through) is stopped after
// maxOpening levels. The fake session runs open-url for every run
// request, with the request's environment, as the script would.
func TestOpenURLLoop(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	e.vars["AGENT_DISPLAY_SESSION"] = "demo"
	loop := filepath.Join(t.TempDir(), "mybrowser")
	os.WriteFile(loop, []byte("#!/bin/sh\nexec xdg-open \"$@\"\n"), 0o755)
	cfg := filepath.Join(e.root, "home", ".config", "agent-display", "config.toml")
	os.MkdirAll(filepath.Dir(cfg), 0o700)
	os.WriteFile(cfg, []byte(`[session]
browser = ["`+loop+`", "{url}"]
`), 0o600)
	runs, refused := 0, 0
	var serveRun func(ctx context.Context, req proto.Request) (any, error)
	serveRun = func(ctx context.Context, req proto.Request) (any, error) {
		if req.Op != proto.OpRun {
			return proto.InfoReply{}, nil
		}
		runs++
		if runs > 10 {
			return nil, errors.New("loop not stopped")
		}
		vars := map[string]string{}
		for _, kv := range req.Env {
			k, v, _ := strings.Cut(kv, "=")
			vars[k] = v
		}
		a := &app{ctx: ctx, stdout: new(strings.Builder), stderr: new(strings.Builder), getenv: func(k string) string { return vars[k] }, environ: req.Env}
		if code := a.main([]string{"open-url", "--as", "xdg-open", "--session-id", "4242-99", "--", req.Argv[len(req.Argv)-1]}); code == exitOpenRefused {
			refused++
		}
		return proto.RunReply{PID: 1}, nil
	}
	e.serve(t, "demo", serveRun)
	a, _, errb := e.app()
	a.main([]string{"open-url", "--as", "xdg-open", "--session-id", "4242-99", "--", "https://example.invalid/"})
	if runs != maxOpening || refused != 1 {
		t.Errorf("%d runs, %d refused, want %d and 1: %s", runs, refused, maxOpening, errb)
	}
}

// TestOpeningInvalid: an AGENT_DISPLAY_OPENING that is not a valid
// depth is refused.
func TestOpeningInvalid(t *testing.T) {
	o := newOpenURLEnv(t)
	for _, v := range []string{"abc", "-1", "99999999999999999999999"} {
		o.e.vars[envOpening] = v
		if code, msg := o.run("", "xdg-open", "https://example.invalid/"); code != exitOpenRefused || !strings.Contains(msg, "not a valid depth") {
			t.Errorf("%s: exit %d, %q", v, code, msg)
		}
	}
}

// TestOpenURLLaunchDesktop covers GIO launches: a browser's desktop file
// (or an unknown one) sends links to the session; an editor asked to
// open an .html file runs as given; a browser handler is never run.
func TestOpenURLLaunchDesktop(t *testing.T) {
	e := newTestEnv(t)
	useSession(t, e.session("demo"), nil)
	fs := e.serve(t, "demo", func(context.Context, proto.Request) (any, error) { return proto.RunReply{PID: 1}, nil })
	fakeBrowsers(t, "chromium")
	e.vars["AGENT_DISPLAY_SESSION"] = "demo"
	dir := t.TempDir()
	page := filepath.Join(dir, "page.html")
	editor := filepath.Join(dir, "editor")
	browserDesk := filepath.Join(dir, "web.desktop")
	editorDesk := filepath.Join(dir, "edit.desktop")
	os.WriteFile(page, nil, 0o600)
	os.WriteFile(editor, []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(browserDesk, []byte("[Desktop Entry]\nExec=work-run %u\nMimeType=text/html;x-scheme-handler/http;\n"), 0o600)
	os.WriteFile(editorDesk, []byte("[Desktop Entry]\nExec="+editor+" %f\nMimeType=text/plain;text/x-csrc;\n"), 0o600)
	var execd []string
	swap(t, &execve, func(path string, argv []string, env []string) error {
		execd = append([]string{path}, argv...)
		return errors.New("exec refused in test")
	})
	run := func(desk string, args ...string) int {
		e.vars["GIO_LAUNCHED_DESKTOP_FILE"] = desk
		a, _, _ := e.app()
		return a.main(append([]string{"open-url", "--session-id", "4242-99", "--as", "gio-launch-desktop", "--"}, args...))
	}
	if code := run(browserDesk, "/home/u/.local/bin/work-run", page); code != 0 || execd != nil || len(fs.requests()) != 1 {
		t.Errorf("browser handler: exit %d, exec %q, %d requests", code, execd, len(fs.requests()))
	}
	if code := run("", "work-run", page); code != 0 || execd != nil || len(fs.requests()) != 2 {
		t.Errorf("unknown handler: exit %d, exec %q", code, execd)
	}
	if code := run(editorDesk, editor, page); code == 0 || len(execd) != 3 || execd[0] != editor || execd[2] != page || len(fs.requests()) != 2 {
		t.Errorf("editor: exit %d, exec %q", code, execd)
	}
	execd = nil
	if code := run(editorDesk, editor, "https://example.invalid/"); code != 0 || execd != nil || len(fs.requests()) != 3 {
		t.Errorf("http to a non-browser: exit %d, exec %q", code, execd)
	}
	if code := run(browserDesk, "work-run", filepath.Join(dir, "missing.html")); code != exitOpenRefused || execd != nil || len(fs.requests()) != 3 {
		t.Errorf("browser with nothing openable: exit %d, exec %q", code, execd)
	}
}

// TestOpenURLLaunchSchemes: the GIO launcher never runs a handler for a
// scheme other than http, https or file, whatever the handler, and
// nothing starts.
func TestOpenURLLaunchSchemes(t *testing.T) {
	o := newOpenURLEnv(t)
	browser := o.file(t, "web.desktop", "[Desktop Entry]\nMimeType=text/html;x-scheme-handler/http;\n", 0o600)
	mail := o.file(t, "mail.desktop", "[Desktop Entry]\nMimeType=x-scheme-handler/mailto;\n", 0o600)
	slack := o.file(t, "slack.desktop", "[Desktop Entry]\nMimeType=x-scheme-handler/slack;\n", 0o600)
	editor := o.file(t, "editor", "#!/bin/sh\n", 0o755)
	for _, c := range []struct{ desk, handler, arg string }{
		{browser, "work-run", "mailto:a@b"},
		{mail, "thunderbird", "mailto:a@b"},
		{slack, "work-run", "slack://open?team=T1"},
		{"", "work-run", "zoommtg://zoom.us/join?x=1"},
		{slack, editor, "vscode://file/x"},
		{browser, "work-run", "SLACK:x"},
	} {
		code, msg := o.run(c.desk, "gio-launch-desktop", c.handler, "--flag", c.arg)
		if code != exitOpenRefused || o.execd != nil || strings.Count(strings.TrimSpace(msg), "\n") != 0 || !strings.Contains(msg, "nothing was started") {
			t.Errorf("%q to %s: exit %d, exec %q, %q", c.arg, filepath.Base(c.desk), code, o.execd, msg)
		}
	}
	// One bad scheme refuses a launch that also has a web link.
	if code, _ := o.run(browser, "gio-launch-desktop", "work-run", "https://a.invalid/", "mailto:x@y"); code != exitOpenRefused {
		t.Errorf("mixed: exit %d", code)
	}
	if n := len(o.fs.requests()); n != 0 {
		t.Errorf("%d run requests", n)
	}
}

// TestOpenURLLaunchFiles: local files to a browser or unknown handler
// open in the session's browser after the same checks as paths
// (mixed-case extensions, symlinks resolved); local files to another
// handler run it; a non-browser handler with nothing to open does not
// run.
func TestOpenURLLaunchFiles(t *testing.T) {
	o := newOpenURLEnv(t)
	browser := o.file(t, "web.desktop", "[Desktop Entry]\nMimeType=text/html;\n", 0o600)
	editor := o.file(t, "editor", "#!/bin/sh\n", 0o755)
	viewer := o.file(t, "view.desktop", "[Desktop Entry]\nExec="+editor+" --new %U\nMimeType=application/pdf;text/plain;\n", 0o600)
	upper := o.file(t, "PAGE.XHTML", "", 0o600)
	pdf := o.file(t, "doc.Pdf", "", 0o600)
	notes := o.file(t, "notes.txt", "", 0o600)
	link := filepath.Join(o.dir, "evil.html")
	if err := os.Symlink(notes, link); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(o.dir, "good.txt")
	if err := os.Symlink(upper, good); err != nil {
		t.Fatal(err)
	}

	n := 0
	for _, arg := range []string{upper, pdf, "file://" + pdf, "file://localhost" + upper, good} {
		code, msg := o.run(browser, "gio-launch-desktop", "work-run", arg)
		n++
		reqs := o.fs.requests()
		if code != 0 || o.execd != nil || len(reqs) != n || !strings.HasPrefix(reqs[n-1].Argv[len(reqs[n-1].Argv)-1], "file://"+o.dir) {
			t.Errorf("%s: exit %d, exec %q, %q", arg, code, o.execd, msg)
			n = len(reqs)
		}
	}
	// A symlinked name is judged by what it points at.
	for _, arg := range []string{link, "file://" + link, notes, "file:///etc/passwd"} {
		if code, msg := o.run(browser, "gio-launch-desktop", "work-run", arg); code != exitOpenRefused || o.execd != nil {
			t.Errorf("%s: exit %d, exec %q, %q", arg, code, o.execd, msg)
		}
	}
	if len(o.fs.requests()) != n {
		t.Error("a refusal started something")
	}

	// A viewer runs for local files, on the session; %U gets file: URIs.
	for _, arg := range []string{notes, "file://" + notes, pdf} {
		code, _ := o.run(viewer, "gio-launch-desktop", editor, "--new", arg)
		if code == 0 || !slices.Equal(o.execd, []string{editor, editor, "--new", "file://" + strings.TrimPrefix(arg, "file://")}) {
			t.Errorf("viewer %s: exit %d, exec %q", arg, code, o.execd)
		}
	}
	// With only the Exec line's fixed options it is an app start.
	if code, _ := o.run(viewer, "gio-launch-desktop", editor, "--new"); code == 0 || !slices.Equal(o.execd, []string{editor, editor, "--new"}) {
		t.Errorf("viewer app start: exit %d, exec %q", code, o.execd)
	}
	// ... but not for a remote file: URL or a missing file.
	for _, args := range [][]string{{editor, "--new", "file://otherhost/x.txt"}, {editor, "--new", filepath.Join(o.dir, "missing.txt")}} {
		if code, _ := o.run(viewer, "gio-launch-desktop", args...); code != exitOpenRefused || o.execd != nil {
			t.Errorf("viewer %q: exit %d, exec %q", args, code, o.execd)
		}
	}
	if len(o.fs.requests()) != n {
		t.Error("a viewer launch sent a run request")
	}
}

// TestOpenURLLaunchNoArgs: a GIO launch with no arguments at all is an
// app start. A non-browser handler runs as given on the session, a
// browser's starts the session's browser with the private profile, and
// an unknown handler is refused. With the session gone nothing runs.
func TestOpenURLLaunchNoArgs(t *testing.T) {
	o := newOpenURLEnv(t)
	browser := o.file(t, "web.desktop", "[Desktop Entry]\nMimeType=text/html;x-scheme-handler/https;\n", 0o600)
	editor := o.file(t, "editor", "#!/bin/sh\n", 0o755)
	viewer := o.file(t, "view.desktop", "[Desktop Entry]\nExec="+editor+"\nMimeType=application/pdf;\n", 0o600)

	if code, msg := o.run(viewer, "gio-launch-desktop", editor); code == 0 || !slices.Equal(o.execd, []string{editor, editor}) {
		t.Errorf("viewer: exit %d, exec %q, %q", code, o.execd, msg)
	}
	if n := len(o.fs.requests()); n != 0 {
		t.Errorf("viewer sent %d run requests", n)
	}

	code, msg := o.run(browser, "gio-launch-desktop", "/usr/bin/firefox")
	reqs := o.fs.requests()
	if code != 0 || o.execd != nil || len(reqs) != 1 || !strings.Contains(msg, "started chromium on session demo") {
		t.Fatalf("browser: exit %d, exec %q, %d requests, %q", code, o.execd, len(reqs), msg)
	}
	argv := reqs[0].Argv
	if filepath.Base(argv[0]) != "chromium" || !slices.ContainsFunc(argv, func(s string) bool { return strings.HasPrefix(s, "--user-data-dir=") }) || strings.Contains(argv[len(argv)-1], "://") {
		t.Errorf("browser argv %q", argv)
	}

	if code, _ := o.run("", "gio-launch-desktop", "work-run"); code != exitOpenRefused || o.execd != nil || len(o.fs.requests()) != 1 {
		t.Errorf("unknown: exit %d, exec %q", code, o.execd)
	}

	useSession(t, proto.SessionInfo{}, errors.New("no session named demo"))
	for _, desk := range []string{viewer, browser} {
		if code, msg := o.run(desk, "gio-launch-desktop", editor); code != exitOpenRefused || o.execd != nil || !strings.Contains(msg, "has ended or is not ready") {
			t.Errorf("%s without a session: exit %d, exec %q, %q", filepath.Base(desk), code, o.execd, msg)
		}
	}
}

// TestOpenURLDefaultsTools: xdg-settings and xdg-mime may read the
// defaults but never change them, and the real tools are found outside
// shim directories.
func TestOpenURLDefaultsTools(t *testing.T) {
	o := newOpenURLEnv(t)
	shim := fakeShimDir(t)
	real := t.TempDir()
	for _, d := range []string{shim, real} {
		for _, n := range []string{"xdg-settings", "xdg-mime"} {
			if err := os.WriteFile(filepath.Join(d, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	o.e.vars["PATH"] = "relative:" + shim + ":" + real
	for _, args := range [][]string{
		{"xdg-settings", "set", "default-web-browser", "google-chrome.desktop"},
		{"xdg-settings", "set", "default-url-scheme-handler", "slack", "x.desktop"},
		{"xdg-mime", "default", "chrome.desktop", "x-scheme-handler/https"},
		{"xdg-mime", "install", "--mode", "user", "x.xml"},
		{"xdg-mime", "uninstall", "x.xml"},
	} {
		code, msg := o.run("", args[0], args[1:]...)
		if code != exitOpenRefused || o.execd != nil || !strings.Contains(msg, "does not let programs change the user's default applications") {
			t.Errorf("%q: exit %d, exec %q, %q", args, code, o.execd, msg)
		}
	}
	for _, args := range [][]string{
		{"xdg-settings", "get", "default-web-browser"},
		{"xdg-settings", "check", "default-web-browser", "x.desktop"},
		{"xdg-mime", "query", "filetype", "x.pdf"},
	} {
		code, _ := o.run("", args[0], args[1:]...)
		want := append([]string{filepath.Join(real, args[0])}, args...)
		if code == 0 || !slices.Equal(o.execd, want) {
			t.Errorf("%q: exit %d, exec %q", args, code, o.execd)
		}
	}

	o.e.vars["PATH"] = shim
	if code, _ := o.run("", "xdg-mime", "query", "filetype", "x.pdf"); code != proto.ExitNotFound || o.execd != nil {
		t.Errorf("only a shim: exit %d, exec %q", code, o.execd)
	}
}

// TestOpenURLMimeDefault: `xdg-mime query default` never names an id
// that resolves to the user's real desktop file.
func TestOpenURLMimeDefault(t *testing.T) {
	h := newHandlerEnv(t)
	real := t.TempDir()
	// The real xdg-mime answers TYPE's last part, or nothing for "none".
	script := "#!/bin/sh\ncase $3 in */none) ;; *) echo \"${3##*/}.desktop\" ;; esac\n"
	if err := os.WriteFile(filepath.Join(real, "xdg-mime"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.e.vars["PATH"] = fakeShimDir(t) + ":" + real
	h.desktop(t, "plain.desktop", "Exec=myedit %f\nMimeType=text/plain;\n")
	h.desktop(t, "home.desktop", "Exec=myedit %f\nMimeType=text/plain;\n")
	home := filepath.Join(h.e.vars["XDG_DATA_HOME"], "applications")
	os.MkdirAll(home, 0o700)
	os.WriteFile(filepath.Join(home, "inhome.desktop"), []byte("[Desktop Entry]\nExec=myedit %f\nMimeType=text/plain;\n"), 0o600)
	shadows := filepath.Join(h.e.p.ShimData("demo", 4242, 99), "applications")
	for typ, want := range map[string]string{
		"text/plain":                      "plain.desktop",
		"x-scheme-handler/myedit":         "myedit.desktop",
		"x-scheme-handler/fakebrowser":    sessenv.OpenDesktopID,
		"application/chromish":            sessenv.OpenDesktopID,
		"x-scheme-handler/fakemail":       "fakemail.desktop",
		"x-scheme-handler/nonesuch":       sessenv.OpenDesktopID,
		"text/inhome":                     "inhome.desktop",
		"text/none":                       "",
		"x-scheme-handler/" + "bad..name": sessenv.OpenDesktopID,
	} {
		a, out, errb := h.e.app()
		code := a.main([]string{"open-url", "--as", "xdg-mime", "--session-id", "4242-99", "--", "query", "default", typ})
		if want != "" && want != sessenv.OpenDesktopID {
			want = sessenv.ShadowAlias(want)
		}
		w := want + "\n"
		if want == "" {
			w = ""
		}
		if code != 0 || out.String() != w {
			t.Errorf("query default %s: exit %d %q %q, want %q", typ, code, out, errb, want)
			continue
		}
		if want != "" && want != sessenv.OpenDesktopID {
			b, err := os.ReadFile(filepath.Join(shadows, want))
			if err != nil || !strings.Contains(string(b), sessenv.HandlerShim+" --id "+strings.TrimPrefix(want, sessenv.ShadowAlias(""))+" -- %U") {
				t.Errorf("%s: no shadow for %s: %v %q", typ, want, err, b)
			}
		}
	}
	// A nested session's xdg-mime answers an alias: not a real id.
	os.WriteFile(filepath.Join(real, "xdg-mime"), []byte("#!/bin/sh\necho "+sessenv.ShadowAlias("plain.desktop")+"\n"), 0o755)
	if a, out, _ := h.e.app(); a.main([]string{"open-url", "--as", "xdg-mime", "--session-id", "4242-99", "--", "query", "default", "text/plain"}) != 0 || out.String() != sessenv.OpenDesktopID+"\n" {
		t.Errorf("an alias answer: %q", out)
	}
	os.WriteFile(filepath.Join(real, "xdg-mime"), []byte(script), 0o755)
	// A session that isn't the shim's gets no shadow and no real id.
	a, out, _ := h.e.app()
	if code := a.main([]string{"open-url", "--as", "xdg-mime", "--session-id", "1-2", "--", "query", "default", "text/plain"}); code != 0 || out.String() != sessenv.OpenDesktopID+"\n" {
		t.Errorf("another session's shim: exit %d %q", code, out)
	}
}

// TestOpenURLGioMime: the set form of `gio mime` is refused; the query
// form runs the real gio.
func TestOpenURLGioMime(t *testing.T) {
	o := newOpenURLEnv(t)
	real := t.TempDir()
	os.WriteFile(filepath.Join(real, "gio"), []byte("#!/bin/sh\n"), 0o755)
	o.e.vars["PATH"] = fakeShimDir(t) + ":" + real
	for _, args := range [][]string{{"mime", "text/plain", "evil.desktop"}, {"mime", "x-scheme-handler/https", "evil.desktop", "x"}} {
		if code, msg := o.run("", "gio", args...); code != exitOpenRefused || o.execd != nil || !strings.Contains(msg, "does not let programs change the user's default applications") {
			t.Errorf("%q: exit %d, exec %q, %q", args, code, o.execd, msg)
		}
	}
	if code, _ := o.run("", "gio", "mime", "text/plain"); code == 0 || !slices.Equal(o.execd, []string{filepath.Join(real, "gio"), "gio", "mime", "text/plain"}) {
		t.Errorf("gio mime query: exit %d, exec %q", code, o.execd)
	}
}

// TestDesktopPinnedForMime: open-url's own xdg-mime runs with the
// session's desktop variables, whatever the caller set.
func TestDesktopPinnedForMime(t *testing.T) {
	o := newOpenURLEnv(t)
	bin := t.TempDir()
	out := filepath.Join(bin, "env.out")
	os.WriteFile(filepath.Join(bin, "xdg-mime"), []byte("#!/bin/sh\nenv > '"+out+"'\necho text/plain\n"), 0o755)
	o.e.vars["PATH"] = bin + ":/usr/bin:/bin"
	o.e.vars["XDG_CURRENT_DESKTOP"] = "LXQt"
	o.e.vars["DE"] = "lxqt"
	o.e.vars["KDE_FULL_SESSION"] = "true"
	o.e.vars["DESKTOP_SESSION"] = "lxqt"
	a, _, _ := o.e.app()
	if got := realMimeQuery(a, "query", "filetype", "/x"); got != "text/plain" {
		t.Fatalf("mimeQuery = %q", got)
	}
	b, _ := os.ReadFile(out)
	env := "\n" + string(b)
	for _, want := range []string{"\nXDG_CURRENT_DESKTOP=openbox\n", "\nDESKTOP_SESSION=openbox\n", "\nXDG_SESSION_DESKTOP=openbox\n"} {
		if !strings.Contains(env, want) {
			t.Errorf("xdg-mime's environment lacks %q", strings.TrimSpace(want))
		}
	}
	for _, bad := range []string{"\nDE=", "\nKDE_FULL_SESSION="} {
		if strings.Contains(env, bad) {
			t.Errorf("xdg-mime's environment has %q", strings.TrimSpace(bad))
		}
	}
}

// TestQtxdgMatQueries: qtxdg-mat's type and default-app queries run the
// real qtxdg-mat, or exit 3 without one; setting a default is refused.
func TestQtxdgMatQueries(t *testing.T) {
	o := newOpenURLEnv(t)
	real := t.TempDir()
	o.e.vars["PATH"] = fakeShimDir(t) + ":" + real
	for _, args := range [][]string{{"mimetype", "/x.txt"}, {"defapp", "text/plain"}, {"mimetype", "--help"}} {
		if code, msg := o.run("", "qtxdg-mat", args...); code != exitOpenRefused || o.execd != nil {
			t.Errorf("qtxdg-mat %q without a real one: exit %d, exec %q, %q", args, code, o.execd, msg)
		}
	}
	os.WriteFile(filepath.Join(real, "qtxdg-mat"), []byte("#!/bin/sh\n"), 0o755)
	for _, args := range [][]string{{"mimetype", "/x.txt"}, {"defapp", "text/plain"}, {"defapp", "--help"}} {
		if code, msg := o.run("", "qtxdg-mat", args...); code == 0 || !slices.Equal(o.execd, append([]string{filepath.Join(real, "qtxdg-mat"), "qtxdg-mat"}, args...)) {
			t.Errorf("qtxdg-mat %q: exit %d, exec %q, %q", args, code, o.execd, msg)
		}
	}
	for _, args := range [][]string{{"defapp", "--set", "text/plain", "x.desktop"}, {"defapp", "-s", "x"}, {"mimetype"}} {
		if code, msg := o.run("", "qtxdg-mat", args...); code != exitOpenRefused || o.execd != nil {
			t.Errorf("qtxdg-mat %q: exit %d, exec %q, %q", args, code, o.execd, msg)
		}
	}
}
