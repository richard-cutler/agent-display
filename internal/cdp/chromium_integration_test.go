//go:build integration

package cdp

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/testutil"
)

// findChromium returns Playwright's newest Chromium, or chromium on
// PATH, or "".
func findChromium() string {
	if home, err := os.UserHomeDir(); err == nil {
		matches, _ := filepath.Glob(filepath.Join(home, ".cache/ms-playwright/chromium-*/chrome-linux*/chrome"))
		slices.Sort(matches)
		if len(matches) > 0 {
			return matches[len(matches)-1]
		}
	}
	for _, name := range []string{"chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// TestChromium drives a real headless Chromium through the proxy: the
// version endpoint, the target list, and a navigation on a page session
// attached through the browser endpoint.
func TestChromium(t *testing.T) {
	path := findChromium()
	if path == "" {
		if testutil.InContainer() {
			t.Fatal("no Chromium in the test container")
		}
		t.Skip("no Chromium: neither Playwright's nor chromium on PATH")
	}
	flags := []string{"--headless=new", "--disable-gpu"}
	if os.Getuid() == 0 || testutil.InContainer() {
		// The test container has no usable Chromium sandbox.
		flags = append(flags, "--no-sandbox")
	}
	b, err := NewBrowser(BrowserOptions{Path: path, ProfileDir: t.TempDir(),
		Flags: flags, URL: "about:blank"})
	if err != nil {
		t.Fatal(err)
	}
	logf, err := os.Create(filepath.Join(t.TempDir(), "chromium.log"))
	if err != nil {
		t.Fatal(err)
	}
	b.Cmd.Stdout, b.Cmd.Stderr = logf, logf
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.Cmd.Process.Kill()
		b.Cmd.Wait()
		if t.Failed() {
			out, _ := os.ReadFile(logf.Name())
			t.Logf("chromium output:\n%s", out)
		}
	})
	p, err := NewProxy(Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	r, w := b.Pipe()
	a, err := p.Attach(context.Background(), r, w)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.Browser(), "Chrome/") {
		t.Errorf("browser %q", a.Browser())
	}
	l, err := ListenLoopback(0)
	if err != nil {
		t.Fatal(err)
	}
	go p.Serve(l)
	info := p.Info(l.Addr(), "")

	resp, err := http.Get(info.HTTP + "/json/version/")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]string
	json.NewDecoder(resp.Body).Decode(&v)
	resp.Body.Close()
	if v["webSocketDebuggerUrl"] != info.URL {
		t.Errorf("json/version %v, want url %s", v, info.URL)
	}

	c := dial(t, info.URL)
	send(t, c, 1, "Target.getTargets", nil, "")
	m := recvReply(t, c, 1)
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(m.Result, &targets); err != nil || m.Error != nil {
		t.Fatalf("getTargets: %s %v", m.Result, m.Error)
	}
	var page string
	for _, ti := range targets.TargetInfos {
		if ti.Type == "page" {
			page = ti.TargetID
		}
	}
	if page == "" {
		t.Fatalf("no page in %s", m.Result)
	}

	send(t, c, 2, "Target.attachToTarget", map[string]any{"targetId": page, "flatten": true}, "")
	m = recvReply(t, c, 2)
	var att struct {
		SessionID string `json:"sessionId"`
	}
	json.Unmarshal(m.Result, &att)
	if att.SessionID == "" {
		t.Fatalf("attachToTarget: %s %v", m.Result, m.Error)
	}
	s := att.SessionID
	send(t, c, 3, "Page.enable", nil, s)
	recvReply(t, c, 3)
	send(t, c, 4, "Page.navigate", map[string]string{"url": "data:text/html,<title>through the proxy</title>"}, s)
	if m := recvReply(t, c, 4); m.Error != nil {
		t.Fatalf("navigate: %s", m.Error.Message)
	}
	testutil.Eventually(t, 10*time.Second, 100*time.Millisecond, "the page title", func() bool {
		send(t, c, 5, "Runtime.evaluate", map[string]any{"expression": "document.title", "returnByValue": true}, s)
		var r struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		json.Unmarshal(recvReply(t, c, 5).Result, &r)
		return r.Result.Value == "through the proxy"
	})

	// The page also shows in /json/list, and its endpoint works.
	code, body := get(t, info.HTTP+"/json/list", nil)
	if code != http.StatusOK || !strings.Contains(body, "/devtools/page/"+page) {
		t.Errorf("json/list: %d %s", code, body)
	}
	pc := dial(t, "ws://"+l.Addr().String()+"/"+p.Token()+"/devtools/page/"+page)
	send(t, pc, 1, "Runtime.evaluate", map[string]any{"expression": "document.title", "returnByValue": true}, "")
	if m := recvReply(t, pc, 1); !strings.Contains(string(m.Result), "through the proxy") {
		t.Errorf("page endpoint: %s", m.Result)
	}

	// Browser.close ends the pipe and the clients.
	send(t, c, 6, "Browser.close", nil, "")
	if code, _ := closeStatus(t, c); code != websocket.StatusGoingAway {
		t.Errorf("closed with %d", code)
	}
	select {
	case <-a.Done():
	case <-time.After(10 * time.Second):
		t.Error("the attachment did not end after Browser.close")
	}
}
