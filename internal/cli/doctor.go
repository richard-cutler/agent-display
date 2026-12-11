package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/docker"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/deps"
	"github.com/richard-cutler/agent-display/internal/paths"
	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/web"
)

// Check results.
const (
	checkOK   = "ok"
	checkWarn = "warn"
	checkFail = "FAIL"
)

type checkResult struct {
	status string
	what   string
}

// doctorProbes is everything doctor looks at on the host, so tests can
// fake it.
type doctorProbes struct {
	// goos is the system doctor reports on (runtime.GOOS), which decides
	// the checks: pidfds on Linux, the sysctl process table on macOS.
	goos     string
	missing  func([]deps.Dep) []deps.Dep
	tigervnc func(path string) (major, minor, patch int, err error)
	lstat    func(path string) (fs.FileInfo, error)
	pidfd    func() bool
	// procTable reads the calling process from the process table, which
	// the owner walk and the session lookup need; nil skips the check.
	procTable func() error
	// port reports on the dashboard's listen address: free, held by an
	// agent-display dashboard (with its version), or in use by something
	// else.
	port func(ctx context.Context, listen string) (free bool, dashboard string, err error)
	// frontend reports whether the binary embeds the built dashboard
	// frontend; nil skips the check.
	frontend func() bool
	// docker checks the Docker backend (docker.Check) when
	// session.backend is docker; nil skips the check.
	docker func(ctx context.Context, env []string) (string, error)
	// dockerImage is the warning about the user's desktop Dockerfile
	// (docker.DoctorImage), "" for none; nil skips it.
	dockerImage func(p paths.Paths) string
}

var hostProbes = doctorProbes{
	goos:        runtime.GOOS,
	missing:     deps.Missing,
	tigervnc:    deps.TigerVNCVersion,
	lstat:       os.Lstat,
	pidfd:       proc.PidfdSupported,
	procTable:   readSelf,
	port:        probePort,
	frontend:    web.Built,
	docker:      docker.Check,
	dockerImage: docker.DoctorImage,
}

// readSelf reads this process from proc.Host and checks the result
// against what the system calls say.
func readSelf() error {
	p, err := proc.Host.Read(os.Getpid())
	switch {
	case err != nil:
		return err
	case p.PPID != os.Getppid():
		return fmt.Errorf("it gives this process the parent %d, not %d", p.PPID, os.Getppid())
	case p.Start == 0 || p.Name() == "":
		return errors.New("it gives this process no start time or name")
	}
	return nil
}

// x11UnixDir is where X servers put their sockets.
const x11UnixDir = "/tmp/.X11-unix"

// cmdDoctor is `doctor`. With the x11 backend it checks every file in
// deps.All (deps.Missing, deps.AptLine), TigerVNC 1.15 or later
// (deps.TigerVNCVersion) and /tmp/.X11-unix root-owned and sticky; with
// the docker backend it asks docker.Check about the docker CLI, the
// daemon and the desktop image instead, since the X stack is in the
// container. On every backend it checks the runtime directory, pidfd
// support on Linux (proc.PidfdSupported) or the process table on macOS,
// the config, and the dashboard port free or held by a running
// agent-display dashboard. It prints one `sudo apt install ...` line for
// what's missing and exits 1 if anything is. deps reads the TigerVNC
// version string from the binary because Debian trixie's Xtigervnc
// 1.15.0 prints nothing for -version.
func cmdDoctor(a *app, args []string) error {
	f := a.flags("doctor", "")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	return a.doctor(hostProbes)
}

func (a *app) doctor(pr doctorProbes) error {
	var results []checkResult
	add := func(status, format string, args ...any) {
		results = append(results, checkResult{status, fmt.Sprintf(format, args...)})
	}

	// The backend decides which checks apply. With a broken config it is
	// the system's default (config.DefaultBackend), so the host checks
	// still run.
	c, err := a.config()
	backendName := config.BackendX11
	if pr.goos == "darwin" {
		backendName = config.BackendDocker
	}
	if err == nil {
		backendName = c.Session.Backend
	}
	native := backendName == config.BackendX11 && pr.goos == "linux"

	var missing []deps.Dep
	switch {
	case native:
		missing = checkX11Host(pr, add)
	case backendName == config.BackendX11:
		add(checkFail, "session.backend %q needs Linux; set it to %q (the default on macOS) to run the desktops in a Docker container", config.BackendX11, config.BackendDocker)
	}

	st, what := a.checkRuntime(pr.lstat, pr.goos)
	add(st, "%s", what)

	if pr.frontend != nil {
		if pr.frontend() {
			add(checkOK, "the dashboard frontend is embedded")
		} else {
			add(checkWarn, "this binary was built without the dashboard frontend: the dashboard answers 503; build with `make all`, which runs pnpm build first")
		}
	}

	// Sessions watch their owner with a pidfd on Linux, whatever the
	// backend; macOS has kqueue, which always works, and reads the
	// process table with sysctl.
	if pr.goos == "linux" {
		if pr.pidfd() {
			add(checkOK, "pidfd_open works")
		} else {
			add(checkFail, "pidfd_open is not available; Linux 5.3 or later is needed")
		}
	} else if pr.procTable != nil {
		if err := pr.procTable(); err != nil {
			add(checkFail, "the process table can't be read (%v): sessions can't find their owner, and commands can't find their session", err)
		} else {
			add(checkOK, "the process table can be read")
		}
	}

	if err != nil {
		// The dashboard address isn't known, so it isn't probed: the
		// default would be the wrong address.
		add(checkFail, "config: %v", err)
	} else {
		p, _ := a.rawPaths()
		add(checkOK, "config %s", configLabel(p.ConfigPath, pr.lstat))
		if len(c.Owner.Shells) == 0 {
			add(checkWarn, "owner.shells is empty: a session started through `sh -c ...`, as agents run commands, gets that shell as its owner and ends when the command returns")
		}
		// In the container, links open in the image's Chromium.
		if native {
			st, what := a.checkBrowser(c.Session.Browser)
			add(st, "%s", what)
		}
	}
	if backendName == config.BackendDocker && pr.docker != nil {
		ctx, cancel := context.WithTimeout(a.ctx, 20*time.Second)
		if what, err := pr.docker(ctx, a.environ); err != nil {
			add(checkFail, "Docker backend: %v", err)
		} else {
			add(checkOK, "Docker backend: %s", what)
		}
		cancel()
		if p, perr := a.rawPaths(); perr == nil && pr.dockerImage != nil {
			if w := pr.dockerImage(p); w != "" {
				add(checkWarn, "%s", w)
			}
		}
	}
	var free bool
	var dash string
	if err == nil {
		ctx, cancel := context.WithTimeout(a.ctx, 3*time.Second)
		free, dash, err = pr.port(ctx, c.Dashboard.Listen)
		cancel()
	}
	switch {
	case c.Dashboard.Listen == "":
		add(checkWarn, "dashboard address not checked: fix the config first")
	case free:
		add(checkOK, "dashboard address %s is free", c.Dashboard.Listen)
	case dash != "":
		add(checkOK, "dashboard address %s is held by a running agent-display dashboard (%s)", c.Dashboard.Listen, dash)
	default:
		add(checkFail, "dashboard address %s: %v; set dashboard.listen in the config or AGENT_DISPLAY_LISTEN", c.Dashboard.Listen, err)
	}

	if a2, ok := a.spawnMarker(c.Dashboard.Listen, free, time.Now()); ok {
		results = append(results, a2)
	}

	failed := false
	for _, r := range results {
		fmt.Fprintf(a.stdout, "%-4s  %s\n", r.status, r.what)
		if r.status == checkFail {
			failed = true
		}
	}
	if line := deps.AptLine(missing); line != "" {
		fmt.Fprintf(a.stdout, "\nInstall the missing packages with:\n  %s\n", line)
	}
	if failed {
		return &proto.ExitError{Code: proto.ExitFailure}
	}
	return nil
}

// checkX11Host checks what the x11 backend runs on this machine: the
// programs, the TigerVNC version and /tmp/.X11-unix. It returns the
// missing programs, for the apt line.
func checkX11Host(pr doctorProbes, add func(status, format string, args ...any)) []deps.Dep {
	missing := pr.missing(deps.All)
	isMissing := map[string]bool{}
	for _, d := range missing {
		isMissing[d.Path] = true
	}
	for _, d := range deps.All {
		switch {
		case !isMissing[d.Path]:
			add(checkOK, "%s", d.Path)
		case d.Optional:
			add(checkWarn, "%s is missing (package %s; optional)", d.Path, d.Package)
		default:
			add(checkFail, "%s is missing (package %s)", d.Path, d.Package)
		}
	}

	const xvnc = "/usr/bin/Xtigervnc"
	if !isMissing[xvnc] {
		maj, min, patch, err := pr.tigervnc(xvnc)
		switch {
		case err != nil:
			add(checkFail, "TigerVNC version: %v", err)
		case !deps.TigerVNCOK(maj, min):
			add(checkFail, "TigerVNC %d.%d.%d is too old; %d.%d or later is needed for -rfbport -1", maj, min, patch, deps.MinTigerVNC[0], deps.MinTigerVNC[1])
		default:
			add(checkOK, "TigerVNC %d.%d.%d", maj, min, patch)
		}
	}

	if st, what := checkX11Unix(pr.lstat); st != "" {
		add(st, "%s", what)
	}
	return missing
}

func configLabel(path string, lstat func(string) (fs.FileInfo, error)) string {
	if _, err := lstat(path); err != nil {
		return path + " (not present; using defaults)"
	}
	return path
}

// checkX11Unix checks that /tmp/.X11-unix is a root-owned directory with
// the sticky bit, which Xtigervnc and the X11 backend expect.
func checkX11Unix(lstat func(string) (fs.FileInfo, error)) (string, string) {
	fi, err := lstat(x11UnixDir)
	if errors.Is(err, fs.ErrNotExist) {
		return checkFail, x11UnixDir + " doesn't exist; create it with: sudo install -d -m 1777 " + x11UnixDir
	}
	if err != nil {
		return checkFail, err.Error()
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return checkFail, x11UnixDir + " is not a directory"
	case !ok || st.Uid != 0:
		return checkFail, x11UnixDir + " is not owned by root"
	case fi.Mode()&fs.ModeSticky == 0:
		return checkFail, x11UnixDir + " doesn't have the sticky bit; fix with: sudo chmod 1777 " + x11UnixDir
	}
	return checkOK, x11UnixDir + " is root-owned with the sticky bit"
}

// checkRuntime checks XDG_RUNTIME_DIR: set, absolute, a directory owned
// by the user and closed to others. Without it agent-display falls back
// to paths.FallbackRuntime, which works but is a warning on Linux. macOS
// has no XDG_RUNTIME_DIR, and the fallback under its per-user TMPDIR is
// the normal place there.
func (a *app) checkRuntime(lstat func(string) (fs.FileInfo, error), goos string) (string, string) {
	rt := a.getenv(paths.EnvRuntimeDir)
	if rt == "" || !strings.HasPrefix(rt, "/") {
		fb := paths.FallbackRuntime(a.getenv, os.Getuid())
		fi, err := lstat(fb)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return checkFail, fmt.Sprintf("XDG_RUNTIME_DIR is not set, and the fallback %s: %v", fb, err)
		}
		if err == nil {
			if why := notPrivate(fi); why != "" {
				return checkFail, fmt.Sprintf("XDG_RUNTIME_DIR is not set, and the fallback %s %s; remove it or set XDG_RUNTIME_DIR", fb, why)
			}
		}
		if goos == "darwin" {
			return checkOK, fmt.Sprintf("runtime directory %s", fb)
		}
		return checkWarn, fmt.Sprintf("XDG_RUNTIME_DIR is not set; using %s instead", fb)
	}
	fi, err := lstat(rt)
	if err != nil {
		return checkFail, fmt.Sprintf("XDG_RUNTIME_DIR %s: %v", rt, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case !fi.IsDir():
		return checkFail, fmt.Sprintf("XDG_RUNTIME_DIR %s is not a directory", rt)
	case !ok || int(st.Uid) != os.Getuid():
		return checkFail, fmt.Sprintf("XDG_RUNTIME_DIR %s is not owned by you", rt)
	case fi.Mode().Perm()&0o077 != 0:
		return checkFail, fmt.Sprintf("XDG_RUNTIME_DIR %s is open to other users (mode %v)", rt, fi.Mode())
	}
	return checkOK, fmt.Sprintf("XDG_RUNTIME_DIR %s is private", rt)
}

// notPrivate says what is wrong with a runtime directory, or "".
func notPrivate(fi fs.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return "is a symbolic link"
	case !fi.IsDir():
		return "is not a directory"
	case !ok || int(st.Uid) != os.Getuid():
		return "is not owned by you"
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Sprintf("is open to other users (mode %v)", fi.Mode())
	}
	return ""
}

// probePort tries to listen on the dashboard address. If that fails it
// asks whatever holds it for /api/info, which only an agent-display
// dashboard answers with a version.
func probePort(ctx context.Context, listen string) (bool, string, error) {
	l, err := net.Listen("tcp", listen)
	if err == nil {
		l.Close()
		return true, "", nil
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		return false, "", err
	}
	base, berr := proto.DashboardBase(listen)
	if berr != nil {
		return false, "", berr
	}
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+proto.PathInfo, nil)
	if rerr != nil {
		return false, "", rerr
	}
	resp, herr := http.DefaultClient.Do(req)
	if herr != nil {
		return false, "", fmt.Errorf("in use by another program")
	}
	defer resp.Body.Close()
	var info proto.APIInfo
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&info) != nil || info.Version == "" {
		return false, "", fmt.Errorf("in use by another program")
	}
	return false, "version " + info.Version, nil
}

// spawnRecord is the JSON of paths.SpawnFailed, as internal/dashboard
// writes it.
type spawnRecord struct {
	At      time.Time     `json:"at"`
	Backoff time.Duration `json:"backoff"`
	Listen  string        `json:"listen"`
	Taken   bool          `json:"taken"`
}

// spawnMarker reports the record of a failed dashboard start, if there
// is one: when it failed and when sessions start a dashboard again.
func (a *app) spawnMarker(listen string, free bool, now time.Time) (checkResult, bool) {
	p, err := a.rawPaths()
	if err != nil {
		return checkResult{}, false
	}
	b, err := paths.ReadFileNoFollow(p.SpawnFailed(), 4096)
	if err != nil {
		return checkResult{}, false
	}
	var r spawnRecord
	if json.Unmarshal(b, &r) != nil || r.Backoff <= 0 {
		return checkResult{checkWarn, p.SpawnFailed() + " can't be read; the next session ignores it"}, true
	}
	at := r.At.Local().Format(time.DateTime)
	until := r.At.Add(r.Backoff)
	why := ""
	if r.Taken {
		why = fmt.Sprintf(" because %s was taken", r.Listen)
	}
	switch {
	case !now.Before(until) || now.Before(r.At):
		return checkResult{checkOK, fmt.Sprintf("the last dashboard start failed at %s%s; its backoff is over, so the next session starts one", at, why)}, true
	case r.Taken && r.Listen == listen && free:
		return checkResult{checkOK, fmt.Sprintf("the last dashboard start failed at %s%s; the address is free now, so the next session starts one", at, why)}, true
	}
	msg := fmt.Sprintf("the last dashboard start failed at %s%s; sessions don't start another until %s (in %v)",
		at, why, until.Local().Format(time.TimeOnly), until.Sub(now).Round(time.Second))
	if r.Taken {
		msg += ", or as soon as the address is free"
	}
	return checkResult{checkWarn, msg + "; see " + p.DashboardLog()}, true
}

// checkBrowser reports the browser the session's link shims start: the
// session.browser template's program or the first built-in browser.
// Without one, links that programs on a session open are refused.
func (a *app) checkBrowser(template []string) (string, string) {
	if len(template) > 0 {
		bin, err := findProgram(template[0], a.getenv("PATH"))
		if err != nil {
			return checkWarn, fmt.Sprintf("session.browser: %v; links that programs on a session open are refused until it is fixed", err)
		}
		name := filepath.Base(bin)
		if (isChrome(bin) || isFirefox(bin)) && !slices.ContainsFunc(template[1:], func(s string) bool { return strings.Contains(s, "{profile}") }) {
			return checkWarn, fmt.Sprintf("session.browser runs %s without {profile}: it would use your own profile, and a browser already running with it takes the link onto your desktop; add --user-data-dir={profile} (Chrome) or --profile {profile} --no-remote (Firefox)", name)
		}
		return checkOK, fmt.Sprintf("links opened on a session start %s (session.browser)", bin)
	}
	cmds, err := browserCommands(nil, "", []string{"x"}, "")
	if err != nil {
		return checkWarn, fmt.Sprintf("no browser for links opened on a session (looked for %s in %s): they are refused; install Chromium or Firefox, or set session.browser",
			strings.Join(append(slices.Clone(chromeFamily), firefoxFamily...), ", "), strings.Join(browserDirs, ", "))
	}
	return checkOK, fmt.Sprintf("links opened on a session start %s with a private profile", cmds[0][0])
}
