package cdp

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestNewBrowserArgs(t *testing.T) {
	b, err := NewBrowser(BrowserOptions{Path: "/usr/bin/chromium", ProfileDir: "/p",
		Flags: []string{"--headless=new", "-incognito"}, URL: "https://example.com/", Env: []string{"DISPLAY=:100"}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	want := []string{"/usr/bin/chromium", "--remote-debugging-pipe", "--user-data-dir=/p", "--no-first-run",
		"--no-default-browser-check", "--password-store=basic", "--headless=new", "-incognito", "https://example.com/"}
	if !slices.Equal(b.Cmd.Args, want) {
		t.Errorf("args %q", b.Cmd.Args)
	}
	if !slices.Equal(b.Cmd.Env, []string{"DISPLAY=:100"}) || len(b.Cmd.ExtraFiles) != 2 {
		t.Errorf("env %q, %d extra files", b.Cmd.Env, len(b.Cmd.ExtraFiles))
	}
	b2, err := NewBrowser(BrowserOptions{Path: "chromium", ProfileDir: "/p"})
	if err != nil {
		t.Fatal(err)
	}
	b2.Close()
	if n := len(b2.Cmd.Args); b2.Cmd.Args[n-1] != "--password-store=basic" {
		t.Errorf("no url: %q", b2.Cmd.Args)
	}
}

func TestNewBrowserRefuses(t *testing.T) {
	ok := BrowserOptions{Path: "chromium", ProfileDir: "/p"}
	for name, mod := range map[string]func(*BrowserOptions){
		"no path":         func(o *BrowserOptions) { o.Path = "" },
		"no profile":      func(o *BrowserOptions) { o.ProfileDir = "" },
		"url flag":        func(o *BrowserOptions) { o.URL = "--renderer-cmd-prefix=sh" },
		"url dash":        func(o *BrowserOptions) { o.URL = "-x" },
		"port":            func(o *BrowserOptions) { o.Flags = []string{"--remote-debugging-port=9222"} },
		"port bare":       func(o *BrowserOptions) { o.Flags = []string{"--remote-debugging-port"} },
		"port one dash":   func(o *BrowserOptions) { o.Flags = []string{"-remote-debugging-port=0"} },
		"port case":       func(o *BrowserOptions) { o.Flags = []string{"--Remote-Debugging-Port=1"} },
		"address":         func(o *BrowserOptions) { o.Flags = []string{"--remote-debugging-address=0.0.0.0"} },
		"origins":         func(o *BrowserOptions) { o.Flags = []string{"--remote-allow-origins=*"} },
		"pipe cbor":       func(o *BrowserOptions) { o.Flags = []string{"--remote-debugging-pipe=cbor"} },
		"user data dir":   func(o *BrowserOptions) { o.Flags = []string{"--user-data-dir=/other"} },
		"not a flag":      func(o *BrowserOptions) { o.Flags = []string{"https://example.com"} },
		"bare dashes":     func(o *BrowserOptions) { o.Flags = []string{"--"} },
		"later in a list": func(o *BrowserOptions) { o.Flags = []string{"--headless", "--remote-debugging-port=1"} },
	} {
		o := ok
		mod(&o)
		if b, err := NewBrowser(o); err == nil {
			b.Close()
			t.Errorf("%s: accepted %q", name, b.Cmd.Args)
		}
	}
}

func TestBrowserStartFailureClosesPipe(t *testing.T) {
	b, err := NewBrowser(BrowserOptions{Path: "/nonexistent/chromium", ProfileDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Start(); err == nil {
		t.Fatal("started a missing executable")
	}
	r, _ := b.Pipe()
	if _, err := r.Read(make([]byte, 1)); err == nil {
		t.Error("pipe still open")
	}
}

func TestPipeFraming(t *testing.T) {
	big := bytes.Repeat([]byte("y"), 200<<10)
	in := slices.Concat([]byte("{}\x00"), big, []byte("\x00\x00{\"a\":1}\x00partial"))
	pr := newPipeReader(bytes.NewReader(in))
	for i, want := range [][]byte{[]byte("{}"), big, {}, []byte(`{"a":1}`)} {
		got, err := pr.next()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("message %d: %d bytes, %v", i, len(got), err)
		}
	}
	if _, err := pr.next(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("partial message: %v", err)
	}
	if _, err := newPipeReader(strings.NewReader("")).next(); !errors.Is(err, io.EOF) {
		t.Errorf("empty pipe: %v", err)
	}

	old := maxMessage
	maxMessage = 100 << 10
	defer func() { maxMessage = old }()
	pr = newPipeReader(bytes.NewReader(slices.Concat(big, []byte{0})))
	if _, err := pr.next(); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("oversized message: %v", err)
	}
	exact := slices.Concat(bytes.Repeat([]byte("z"), maxMessage), []byte{0})
	if got, err := newPipeReader(bytes.NewReader(exact)).next(); err != nil || len(got) != maxMessage {
		t.Errorf("message at the limit: %d %v", len(got), err)
	}

	var out bytes.Buffer
	pw := &pipeWriter{w: &out}
	if err := pw.send([]byte(`{"id":1}`)); err != nil || out.String() != "{\"id\":1}\x00" {
		t.Errorf("send: %q %v", out.String(), err)
	}
	if err := pw.send([]byte("a\x00b")); err == nil {
		t.Error("sent a NUL")
	}
	if err := pw.send(big); err == nil {
		t.Error("sent an oversized message")
	}
}
