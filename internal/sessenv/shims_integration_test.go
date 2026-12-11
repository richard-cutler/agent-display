//go:build integration

package sessenv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// gioEnv is an environment with a fake home whose mimeapps.list makes a
// logging handler the default browser, the way the user's own default
// would be. XDG_DATA_DIRS names only an empty directory, so no system
// desktop file (a real browser) can be picked; PATH has no browsers.
func gioEnv(t *testing.T, shims string) (env []string, handlerLog string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	apps := filepath.Join(home, ".local/share/applications")
	for _, d := range []string{apps, filepath.Join(home, ".config"), filepath.Join(root, "sys/applications")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	handlerLog = filepath.Join(root, "handler")
	h := filepath.Join(root, "handler.sh")
	os.WriteFile(h, []byte("#!/bin/sh\necho \"$*\" >> "+shQuote(handlerLog)+"\n"), 0o700)
	os.WriteFile(filepath.Join(home, ".config/mimeapps.list"), []byte("[Default Applications]\nx-scheme-handler/http=userbrowser.desktop\nx-scheme-handler/https=userbrowser.desktop\ntext/html=userbrowser.desktop\n"), 0o600)
	os.WriteFile(filepath.Join(apps, "userbrowser.desktop"), []byte("[Desktop Entry]\nType=Application\nName=User browser\nExec="+h+" %u\nMimeType=x-scheme-handler/http;x-scheme-handler/https;text/html;\n"), 0o600)
	base := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"), "XDG_DATA_HOME=" + filepath.Join(home, ".local/share"),
		"XDG_DATA_DIRS=" + filepath.Join(root, "sys"), "XDG_CONFIG_DIRS=" + filepath.Join(root, "sysconf"), "PATH=/usr/bin:/bin", "LANG=C.UTF-8"}
	return Build(base, Display{Name: "demo", Display: ":1999", XAuthority: "/nonexistent", Shims: shims}), handlerLog
}

func waitFile(path string, d time.Duration) []byte {
	var b []byte
	testutil.Poll(d, 20*time.Millisecond, func() bool {
		var err error
		b, err = os.ReadFile(path)
		return err == nil && len(b) > 0
	})
	return b
}

// TestGIOLaunchGoesToShim runs the real gio binary and GIO through
// python3-gi: GIO picks the user's default handler from mimeapps.list,
// and GIO_LAUNCH_DESKTOP hands its argv to the launcher shim instead.
func TestGIOLaunchGoesToShim(t *testing.T) {
	if !testutil.InContainer() {
		t.Skip("runs GIO launches, so only in the test container (scripts/itest.sh)")
	}
	type tool struct {
		name string
		argv []string
	}
	var tools []tool
	if _, err := os.Stat("/usr/bin/gio"); err == nil {
		tools = append(tools, tool{"gio open", []string{"/usr/bin/gio", "open", "http://example.invalid/gio"}})
	}
	if exec.Command("python3", "-c", "import gi; gi.require_version('Gio', '2.0'); from gi.repository import Gio").Run() == nil {
		tools = append(tools, tool{"Gio.AppInfo.launch_default_for_uri", []string{"python3", "-c",
			"from gi.repository import Gio; Gio.AppInfo.launch_default_for_uri('https://example.invalid/py', None)"}})
	}
	gtk := exec.Command("python3", "-c", "import gi; gi.require_version('Gtk', '3.0'); from gi.repository import Gtk").Run() == nil
	if display := startXvfb(t); gtk && display != "" {
		tools = append(tools, tool{"Gtk.show_uri_on_window", []string{"env", "DISPLAY=" + display, "GDK_BACKEND=x11", "python3", "-c",
			"import gi; gi.require_version('Gtk', '3.0'); from gi.repository import Gtk; Gtk.show_uri_on_window(None, 'https://example.invalid/gtk', 0)"}})
	}
	if len(tools) == 0 {
		t.Skip("neither gio nor python3-gi is installed")
	}
	for _, tl := range tools {
		t.Run(tl.name, func(t *testing.T) {
			shims, logf := fakeOpener(t)
			env, handlerLog := gioEnv(t, shims)
			// Control: without GIO_LAUNCH_DESKTOP the user's handler
			// would run. This proves the fake chain is what GIO picks.
			ctl := exec.Command(tl.argv[0], tl.argv[1:]...)
			ctl.Env = slices.DeleteFunc(slices.Clone(env), func(e string) bool { return strings.HasPrefix(e, EnvGIOLaunch+"=") })
			if out, err := ctl.CombinedOutput(); err != nil {
				t.Fatalf("control run: %v %s", err, out)
			}
			if b := waitFile(handlerLog, 3*time.Second); !strings.Contains(string(b), "example.invalid") {
				t.Fatalf("control: the fake user handler did not run: %q", b)
			}
			os.Remove(handlerLog)

			cmd := exec.Command(tl.argv[0], tl.argv[1:]...)
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			b := waitFile(logf, 3*time.Second)
			if !strings.Contains(string(b), "open-url --as gio-launch-desktop --session-id 7-8 -- ") || !strings.Contains(string(b), "example.invalid") {
				t.Errorf("the launcher shim did not get the URL: %q", b)
			}
			time.Sleep(200 * time.Millisecond)
			if b, _ := os.ReadFile(handlerLog); len(b) > 0 {
				t.Errorf("the user's handler ran: %q", b)
			}
		})
	}
}

// startXvfb starts a private Xvfb for the GTK case and returns its
// display, or "" when Xvfb isn't installed.
func startXvfb(t *testing.T) string {
	if _, err := os.Stat("/usr/bin/Xvfb"); err != nil {
		return ""
	}
	n, ok := testutil.FreeDisplay(420, 520)
	if !ok {
		return ""
	}
	cmd := exec.Command("/usr/bin/Xvfb", fmt.Sprintf(":%d", n), "-nolisten", "tcp", "-screen", "0", "320x200x24")
	if err := cmd.Start(); err != nil {
		return ""
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if !testutil.Poll(5*time.Second, 20*time.Millisecond, func() bool {
		_, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n))
		return err == nil
	}) {
		return ""
	}
	return fmt.Sprintf(":%d", n)
}
