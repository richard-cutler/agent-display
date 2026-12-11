package session

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/cdp"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/sessenv"
)

// With envFakeBrowser=1 the test binary acts as Chromium started with
// --remote-debugging-pipe, and writes its arguments to
// $AGENT_DISPLAY_TEST_BROWSER_ARGS, one per line.
const envFakeBrowser = "AGENT_DISPLAY_FAKE_BROWSER"

// runFakeBrowser answers Browser.getVersion, Target.attachToBrowserTarget,
// Target.getTargets (one page) and Target.createTarget on fds 3 and 4.
func runFakeBrowser() int {
	if f := os.Getenv("AGENT_DISPLAY_TEST_BROWSER_ARGS"); f != "" {
		os.WriteFile(f, []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o600)
	}
	in, out := bufio.NewReader(os.NewFile(3, "cdp-in")), os.NewFile(4, "cdp-out")
	targets := []string{"page-1"}
	for {
		msg, err := in.ReadBytes(0)
		if err != nil {
			return 0
		}
		var m struct {
			ID        int64           `json:"id"`
			Method    string          `json:"method"`
			SessionID string          `json:"sessionId"`
			Params    json.RawMessage `json:"params"`
		}
		if json.Unmarshal(bytes.TrimSuffix(msg, []byte{0}), &m) != nil {
			continue
		}
		var result any = map[string]any{}
		switch m.Method {
		case "Browser.getVersion":
			result = map[string]any{"product": "FakeChrome/1.0", "protocolVersion": "1.3"}
		case "Target.attachToBrowserTarget":
			result = map[string]any{"sessionId": fmt.Sprintf("S%d", m.ID)}
		case "Target.createTarget":
			targets = append(targets, fmt.Sprintf("page-%d", len(targets)+1))
			result = map[string]any{"targetId": targets[len(targets)-1]}
		case "Target.getTargets":
			var infos []map[string]any
			for _, t := range targets {
				infos = append(infos, map[string]any{"targetId": t, "type": "page", "url": "about:blank"})
			}
			result = map[string]any{"targetInfos": infos}
		}
		reply := map[string]any{"id": m.ID, "result": result}
		if m.SessionID != "" {
			reply["sessionId"] = m.SessionID
		}
		b, _ := json.Marshal(reply)
		out.Write(append(b, 0))
	}
}

// browserHarness is a harness whose session.cdp_browser is the test
// binary, with the environment a browser request must carry to make it
// the fake browser.
func browserHarness(t *testing.T) (*harness, []string, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(o *Options) {
		o.Config.Session.CDPBrowser = exe
		o.Config.Session.CDPBase = 20000 + os.Getpid()%20000
	})
	h.waitReady()
	argsFile := filepath.Join(t.TempDir(), "args")
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), envFakeBrowser + "=1", "AGENT_DISPLAY_TEST_BROWSER_ARGS=" + argsFile}
	return h, env, argsFile
}

func targets(t *testing.T, info cdp.Info) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := cdp.Call(ctx, info, "Target.getTargets", nil)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		TargetInfos []json.RawMessage `json:"targetInfos"`
	}
	json.Unmarshal(res, &v)
	return len(v.TargetInfos)
}

// The browser op starts the managed browser with its CDP proxy on TCP
// and on cdp.sock, writes cdp.json, puts the endpoint in the
// environment of later runs, reuses it, and browser_stop ends it.
func TestBrowserOp(t *testing.T) {
	h, env, argsFile := browserHarness(t)
	var r proto.BrowserReply
	if err := h.call(proto.Request{Op: proto.OpBrowser, Env: env, URL: "https://example.org/", Flags: []string{"--lang=de"}}, &r); err != nil {
		t.Fatalf("browser: %v\n%s", err, h.stderr.String())
	}
	if r.Starting || r.Reused || r.PID == 0 || r.Browser != "FakeChrome/1.0" || r.Profile != h.p.ManagedProfile(h.name) || r.Fresh ||
		r.Socket != h.p.CDPSock(h.name) || r.Port < 20042 || r.Token == "" {
		t.Errorf("reply %+v", r)
	}
	if want := fmt.Sprintf("ws://127.0.0.1:%d/%s/devtools/browser", r.Port, r.Token); r.URL != want {
		t.Errorf("url %q, want %q", r.URL, want)
	}
	args, _ := os.ReadFile(argsFile)
	for _, a := range []string{"--remote-debugging-pipe", "--user-data-dir=" + r.Profile, "--lang=de", "https://example.org/"} {
		if !slices.Contains(strings.Split(string(args), "\n"), a) {
			t.Errorf("browser args lack %q:\n%s", a, args)
		}
	}
	info, err := cdp.ReadInfo(h.p.CDPInfo(h.name))
	if err != nil || info.URL != r.URL || info.Socket != r.Socket {
		t.Fatalf("cdp.json %+v %v", info, err)
	}
	if fi, _ := os.Stat(h.p.CDPInfo(h.name)); fi.Mode().Perm() != 0o600 {
		t.Errorf("cdp.json mode %v", fi.Mode())
	}
	if n := targets(t, info); n != 1 {
		t.Errorf("%d targets over the socket", n)
	}
	tcp := info
	tcp.Socket = ""
	if n := targets(t, tcp); n != 1 {
		t.Errorf("%d targets over TCP", n)
	}

	// A detached run gets the endpoint.
	out := filepath.Join(t.TempDir(), "cdp-url")
	var rr proto.RunReply
	if err := h.call(proto.Request{Op: proto.OpRun, Argv: []string{"sh", "-c", "echo \"$" + sessenv.EnvCDPURL + "\" > " + out}, Cwd: "/", Env: env}, &rr); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the run's output", func() bool {
		b, _ := os.ReadFile(out)
		return strings.TrimSpace(string(b)) == r.URL
	})

	// A second request reuses the browser.
	var r2 proto.BrowserReply
	if err := h.call(proto.Request{Op: proto.OpBrowser, Env: env}, &r2); err != nil {
		t.Fatal(err)
	}
	if !r2.Reused || r2.URL != r.URL || r2.PID != r.PID {
		t.Errorf("second reply %+v", r2)
	}
	// The caller that started it, asking again for the same, is not told
	// it was reused.
	var r3 proto.BrowserReply
	if err := h.call(proto.Request{Op: proto.OpBrowser, Env: env, URL: "https://example.org/", Flags: []string{"--lang=de"}}, &r3); err != nil || r3.Reused || r3.URL != r.URL {
		t.Errorf("same request again: %+v %v", r3, err)
	}

	var sr proto.BrowserStopReply
	if err := h.call(proto.Request{Op: proto.OpBrowserStop}, &sr); err != nil || !sr.Stopped {
		t.Fatalf("stop: %+v %v", sr, err)
	}
	if alive(r.PID) {
		t.Error("the browser still runs after browser_stop")
	}
	for _, f := range []string{h.p.CDPInfo(h.name), h.p.CDPSock(h.name)} {
		if _, err := os.Lstat(f); err == nil {
			t.Errorf("%s left after browser_stop", f)
		}
	}
	if _, err := os.Stat(r.Profile); err != nil {
		t.Errorf("the kept profile is gone: %v", err)
	}
	if err := h.call(proto.Request{Op: proto.OpBrowserStop}, &sr); err != nil || sr.Stopped {
		t.Errorf("second stop: %+v %v", sr, err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

// A fresh profile lives in the session directory and goes with the
// browser; the session's teardown ends the browser.
func TestBrowserFreshAndTeardown(t *testing.T) {
	h, env, _ := browserHarness(t)
	var r proto.BrowserReply
	if err := h.call(proto.Request{Op: proto.OpBrowser, Env: env, Fresh: true}, &r); err != nil {
		t.Fatalf("browser: %v\n%s", err, h.stderr.String())
	}
	if !r.Fresh || filepath.Dir(r.Profile) != h.p.SessionDir(h.name) || !strings.HasPrefix(filepath.Base(r.Profile), freeProfilePrefix) {
		t.Errorf("fresh profile %q", r.Profile)
	}
	var sr proto.BrowserStopReply
	if err := h.call(proto.Request{Op: proto.OpBrowserStop}, &sr); err != nil || !sr.Stopped {
		t.Fatalf("stop: %+v %v", sr, err)
	}
	if _, err := os.Stat(r.Profile); err == nil {
		t.Error("the fresh profile is left after the browser exited")
	}

	if err := h.call(proto.Request{Op: proto.OpBrowser, Env: env}, &r); err != nil {
		t.Fatalf("browser again: %v", err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	if c := h.wait(); c != 0 {
		t.Errorf("exit %d", c)
	}
	if alive(r.PID) {
		t.Error("the browser outlived the session")
	}
}

// Refused flags and a missing browser fail the request and leave
// nothing running.
func TestBrowserRefusals(t *testing.T) {
	h, env, _ := browserHarness(t)
	err := h.call(proto.Request{Op: proto.OpBrowser, Env: env, Flags: []string{"--remote-debugging-port=9222"}}, nil)
	if re, ok := err.(*proto.RemoteError); !ok || re.Code != proto.CodeBadRequest || !strings.Contains(re.Message, "not allowed") {
		t.Errorf("refused flag: %v", err)
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()

	h = newHarness(t, func(o *Options) { o.Config.Session.CDPBrowser = "no-such-chromium" })
	h.waitReady()
	if err := h.call(proto.Request{Op: proto.OpBrowser, Env: env}, nil); err == nil || !strings.Contains(err.Error(), "session.cdp_browser") {
		t.Errorf("missing browser: %v", err)
	}
	if _, err := os.Stat(h.p.CDPInfo(h.name)); err == nil {
		t.Error("cdp.json written for a browser that never started")
	}
	h.call(proto.Request{Op: proto.OpStop}, nil)
	h.wait()
}

func TestPlaywrightChromium(t *testing.T) {
	dir := t.TempDir()
	for _, p := range []string{"chromium-1100/chrome-linux/chrome", "chromium-1187/chrome-linux/chrome", "chromium-999/chrome-linux64/chrome", "chromium_headless_shell-1200/chrome-linux/headless_shell"} {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
		os.WriteFile(filepath.Join(dir, p), nil, 0o755)
	}
	if got, want := playwrightChromium(dir), filepath.Join(dir, "chromium-1187/chrome-linux/chrome"); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := playwrightChromium(t.TempDir()); got != "" {
		t.Errorf("empty dir: %q", got)
	}
}
