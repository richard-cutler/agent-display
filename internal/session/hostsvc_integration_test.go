//go:build integration

package session

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// hostServices matches the programs a session bus with the host's
// service directories would start: portals, the document portal's FUSE
// mount, the keyring, gvfs, the accessibility bus, dconf.
var hostServices = regexp.MustCompile(`portal|fusermount|keyring|gvfs|at-spi|dconf-service|kdeconnect|xdg-permission-store`)

// The session runs under a host desktop's environment (Wayland and
// Hyprland variables, the host's XDG_CURRENT_DESKTOP). A GTK program and
// Chromium started on the desktop must not get any of the host's D-Bus
// services started for them, and nothing may appear in the runtime
// directory, which stands for the user's real /run/user/<uid> here.
func TestNoHostServices(t *testing.T) {
	host := []string{
		"WAYLAND_DISPLAY=wayland-agent-display-test", "XDG_CURRENT_DESKTOP=Hyprland", "XDG_SESSION_TYPE=wayland",
		"HYPRLAND_INSTANCE_SIGNATURE=agent-display-test", "QT_QPA_PLATFORM=wayland", "GDK_BACKEND=wayland",
	}
	// Made before the session, so it is removed after the session (and
	// the browser) stopped.
	profile := t.TempDir()
	c := startSession(t, childEnv{opts: childOptions{Name: "hostsvc"}, extraEnv: host})
	if !c.info().Bus {
		t.Skip("no private bus in this environment")
	}
	rt, _ := sessenv.Get(c.env, "XDG_RUNTIME_DIR")
	before := dirNames(t, rt)
	env := sessenv.Merge(os.Environ(), host)

	// The image installs an activatable service in the standard session
	// service directory. The session bus must not know it, so a Ping
	// fails with ServiceUnknown and the service's marker never appears.
	const fakeSvc, marker = "io.github.richard_cutler.AgentDisplayFakeHostService", "/tmp/agent-display-fake-hostsvc.started"
	if _, err := os.Stat("/usr/share/dbus-1/services/" + fakeSvc + ".service"); err == nil {
		os.Remove(marker)
		var rr proto.RunReply
		argv := []string{"/usr/bin/dbus-send", "--session", "--print-reply", "--dest=" + fakeSvc, "/", "org.freedesktop.DBus.Peer.Ping"}
		if err := c.call(proto.Request{Op: proto.OpRun, Argv: argv, Cwd: "/", Env: env}, &rr); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "dbus-send to exit", 60*time.Second, func() bool { return gone(rr.PID) })
		log, _ := os.ReadFile(rr.Log)
		if !strings.Contains(string(log), "ServiceUnknown") {
			t.Errorf("dbus-send did not fail with ServiceUnknown; its log:\n%s", log)
		}
		time.Sleep(time.Second)
		if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the session bus activated %s", fakeSvc)
		}
	} else if testutil.InContainer() {
		t.Errorf("the fake host service is not in the image: %v", err)
	}

	var browser []string
	for _, p := range []string{"/usr/bin/chromium", "/usr/bin/google-chrome"} {
		if _, err := os.Stat(p); err == nil {
			browser = []string{p, "--no-first-run", "--no-default-browser-check", "--disable-gpu", "--user-data-dir=" + profile, "about:blank"}
			if testutil.InContainer() {
				browser = append(browser, "--no-sandbox")
			}
			break
		}
	}
	apps := [][]string{{"/usr/bin/zenity", "--info", "--text=host services probe", "--title=hostsvc-gtk"}}
	if browser != nil {
		apps = append(apps, browser)
	} else if testutil.InContainer() {
		t.Fatal("no Chromium in the image")
	}
	if _, err := os.Stat(apps[0][0]); err != nil {
		t.Skip("no zenity")
	}
	var runs []int
	for _, argv := range apps {
		var rr proto.RunReply
		if err := c.call(proto.Request{Op: proto.OpRun, Argv: argv, Cwd: "/", Env: env}, &rr); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, rr.PID)
		start := time.Now()
		class := filepath.Base(argv[0])
		waitUntil(t, class+"'s window", 45*time.Second, func() bool {
			return len(c.xsearch("--onlyvisible", "--class", class)) > 0
		})
		// A program waiting for a service activation would take the
		// bus's 25 s timeout.
		if d := time.Since(start); d > 15*time.Second {
			t.Errorf("%s took %v to map a window", class, d)
		}
	}
	// Give anything activated late a moment to show up.
	time.Sleep(3 * time.Second)

	session := c.cmd.Process.Pid
	desc, err := procSys{}.Descendants(session)
	if err != nil {
		t.Fatal(err)
	}
	inRun := map[int]bool{}
	for _, r := range runs {
		inRun[r] = true
		ds, _ := procSys{}.Descendants(r)
		for _, d := range ds {
			inRun[d] = true
		}
	}
	for _, pid := range desc {
		p, err := procSys{}.Read(pid)
		if err != nil || isZombie(pid) {
			continue
		}
		name := filepath.Base(p.Exe)
		if name == "." || name == "" {
			name = p.Comm
		}
		cmdline := strings.Join(p.Argv, " ")
		helper := p.PPID == session && slices.Contains([]string{"Xtigervnc", "openbox", "dbus-daemon"}, name)
		switch {
		case hostServices.MatchString(name) || hostServices.MatchString(cmdline):
			t.Errorf("host service started: pid %d %s", pid, cmdline)
		case name == "dbus-daemon" && !strings.Contains(cmdline, "--config-file="+filepath.Join(c.p.SessionDir("hostsvc"), "bus.conf")):
			t.Errorf("unexpected bus: pid %d %s", pid, cmdline)
		case p.PPID == session && !inRun[pid] && !slices.Contains([]string{"Xtigervnc", "openbox", "dbus-daemon", "chrome_crashpad_handler", "chrome_crashpad"}, name):
			t.Errorf("unexpected child of the session: pid %d %s", pid, cmdline)
		}
		for _, e := range []string{"WAYLAND_DISPLAY=wayland-", "HYPRLAND_INSTANCE_SIGNATURE="} {
			if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ"); err == nil && helper && strings.Contains("\x00"+string(b), "\x00"+e) {
				t.Errorf("helper pid %d (%s) has %s in its environment", pid, name, e)
			}
		}
	}
	if after := dirNames(t, rt); !slices.Equal(before, after) {
		t.Errorf("the runtime directory changed: before %q, after %q", before, after)
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}
