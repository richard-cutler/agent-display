package proto

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

func TestNames(t *testing.T) {
	for _, n := range []string{"a", "demo-2", "0", strings.Repeat("a", 32)} {
		if !ValidName(n) {
			t.Errorf("%q refused", n)
		}
	}
	for _, n := range []string{"", "-a", "A", "a_b", strings.Repeat("a", 33), "a.b"} {
		if ValidName(n) {
			t.Errorf("%q accepted", n)
		}
	}
	root := t.TempDir()
	repo := filepath.Join(root, "Web_Shop")
	sub := filepath.Join(repo, "web", "src")
	os.MkdirAll(sub, 0o700)
	os.WriteFile(filepath.Join(repo, ".git"), []byte("gitdir: x"), 0o600)
	if got := DefaultName(sub); got != "web-shop" {
		t.Errorf("repo subdir: %q", got)
	}
	plain := filepath.Join(root, "--Héllo World--")
	os.Mkdir(plain, 0o700)
	if got := DefaultName(plain); got != "h-llo-world" {
		t.Errorf("plain dir: %q", got)
	}
	if got := DefaultName("/"); got != FallbackName {
		t.Errorf("root: %q", got)
	}
	long := strings.Repeat("ab", 20)
	if got := sanitize(long); len(got) != 32 || !ValidName(got) {
		t.Errorf("long: %q", got)
	}
	if got := NameCandidate("demo", 1); got != "demo" {
		t.Error(got)
	}
	if got := NameCandidate("demo", 3); got != "demo-3" {
		t.Error(got)
	}
	if got := NameCandidate(strings.Repeat("a", 31)+"b", 12); len(got) != 32 || !strings.HasSuffix(got, "a-12") || !ValidName(got) {
		t.Errorf("suffix on long name: %q", got)
	}
}

func TestReadyLine(t *testing.T) {
	r := Ready{Name: "web-shop", Display: ":101", Width: 1600, Height: 900, DashboardURL: "http://127.0.0.1:7390/#/s/web-shop", PID: 7}
	want := `agent-display: session "web-shop" ready on :101 (1600x900); dashboard http://127.0.0.1:7390/#/s/web-shop`
	if r.Line() != want {
		t.Errorf("got  %s\nwant %s", r.Line(), want)
	}
	r.DashboardURL, r.DashboardError = "", "port 7390 in use"
	if !strings.HasSuffix(r.Line(), "; dashboard unavailable (port 7390 in use)") {
		t.Error(r.Line())
	}
	if j := r.JSON(); !strings.Contains(j, `"dashboard_url":""`) || !strings.Contains(j, `"pid":7`) {
		t.Error(j)
	}
}

func TestDashboardURL(t *testing.T) {
	for listen, want := range map[string]string{
		"127.0.0.1:7390": "http://127.0.0.1:7390/#/s/demo",
		"0.0.0.0:80":     "http://127.0.0.1:80/#/s/demo",
		":7390":          "http://127.0.0.1:7390/#/s/demo",
		"[::1]:7390":     "http://[::1]:7390/#/s/demo",
	} {
		if got, err := DashboardURL(listen, "demo", ""); err != nil || got != want {
			t.Errorf("%s: %q %v", listen, got, err)
		}
	}
	if got, _ := DashboardURL("127.0.0.1:7390", "", "a+b"); got != "http://127.0.0.1:7390/#/?token=a%2Bb" {
		t.Error(got)
	}
}

func TestValidate(t *testing.T) {
	ok := []Request{
		{Op: OpInfo}, {Op: OpRun, Argv: []string{"xterm"}, Cwd: "/", Env: []string{"A=b", "C="}},
		{Op: OpRegister, PID: 3}, {Op: OpClipSet}, {Op: OpFocus, ID: "0x1a"}, {Op: OpFocus, ID: "123"},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := []Request{
		{Op: "nope"}, {Op: OpRun, Cwd: "/"}, {Op: OpRun, Argv: []string{"x"}, Cwd: "rel"},
		{Op: OpRun, Argv: []string{"x"}, Cwd: "/", Env: []string{"noequals"}}, {Op: OpRegister},
		{Op: OpClipSet, Text: "\xff"}, {Op: OpFocus, ID: "0x"}, {Op: OpFocus, ID: "abc"},
	}
	for _, r := range bad {
		if err := r.Validate(); err == nil {
			t.Errorf("%+v passed", r)
		}
	}
}

func TestCallAndServe(t *testing.T) {
	sock := filepath.Join(testutil.ShortTempDir(t), "control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	stopped := make(chan struct{})
	go Serve(ctx, l, func(ctx context.Context, req Request) (any, error) {
		switch req.Op {
		case OpInfo:
			return InfoReply{SessionInfo: SessionInfo{Name: "demo"}, Viewers: 2}, nil
		case OpStop:
			return AfterReply(Empty{}, func() { close(stopped) }), nil
		}
		return nil, errors.New("boom")
	}, nil)

	var info InfoReply
	if err := Call(ctx, sock, Request{Op: OpInfo}, &info); err != nil || info.Name != "demo" || info.Viewers != 2 {
		t.Fatalf("info %+v %v", info, err)
	}
	if err := Call(ctx, sock, Request{Op: OpStop}, nil); err != nil {
		t.Fatal(err)
	}
	<-stopped
	var re *RemoteError
	if err := Call(ctx, sock, Request{Op: OpWindows}, nil); !errors.As(err, &re) || re.Code != CodeFailed || re.Message != "boom" {
		t.Errorf("handler error: %v", err)
	}
	if err := Call(ctx, sock, Request{Op: "bogus"}, nil); !errors.As(err, &re) || re.Code != CodeUnknownOp {
		t.Errorf("unknown op: %v", err)
	}
	if err := Call(ctx, sock, Request{Op: OpFocus, ID: strings.Repeat("1", MaxRequestBytes)}, nil); !errors.As(err, &re) || re.Code != CodeBadRequest {
		t.Errorf("oversized focus: %v", err)
	}

	// Unknown fields are refused.
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	c.Write([]byte(`{"op":"info","extra":1}` + "\n"))
	line, err := NewLineReader(c, 4096).Next()
	c.Close()
	if err != nil || !strings.Contains(string(line), "bad_request") {
		t.Errorf("unknown field: %s %v", line, err)
	}
}

func TestLineReader(t *testing.T) {
	r := NewLineReader(strings.NewReader("ab\n"+strings.Repeat("x", 100)+"\nc"), 50)
	if l, err := r.Next(); err != nil || string(l) != "ab" {
		t.Fatal(string(l), err)
	}
	if _, err := r.Next(); !errors.Is(err, ErrLineTooLong) {
		t.Errorf("long line: %v", err)
	}
	r = NewLineReader(strings.NewReader("c"), 50)
	if _, err := r.Next(); err == nil {
		t.Error("unterminated line passed")
	}
}

func TestCapArgv(t *testing.T) {
	short := []string{"a", "bc"}
	if got := CapArgv(short, 10); len(got) != 2 {
		t.Errorf("short argv changed: %q", got)
	}
	got := CapArgv([]string{"abc", "défgh", "zzz"}, 5)
	if len(got) != 2 || got[0] != "abc" || got[1] != "d"+TruncatedMark {
		t.Errorf("capped %q", got)
	}
}

// A request whose client closed the connection before the server read it
// is dropped, not handled.
func TestHandleConnDropsGoneClient(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "c.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	WriteLine(c, Request{Op: OpRun, Argv: []string{"true"}, Cwd: "/"})
	c.Close()
	sc, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	called := false
	HandleConn(context.Background(), sc, func(context.Context, Request) (any, error) { called = true; return Empty{}, nil }, nil)
	if called {
		t.Error("handled the request of a client that had gone")
	}
	// A client still waiting is served.
	go func() {
		sc, err := l.Accept()
		if err == nil {
			HandleConn(context.Background(), sc, func(context.Context, Request) (any, error) { return Empty{}, nil }, nil)
		}
	}()
	if err := Call(context.Background(), sock, Request{Op: OpInfo}, nil); err != nil {
		t.Fatal(err)
	}
}

// A client that half-closes after its request still waits for the
// reply; only a closed client is gone.
func TestPeerGoneHalfClose(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accept := func() (client *net.UnixConn, server net.Conn) {
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		s, err := l.Accept()
		if err != nil {
			t.Fatal(err)
		}
		return c.(*net.UnixConn), s
	}
	c, s := accept()
	if PeerGone(s) {
		t.Error("an open client is gone")
	}
	c.CloseWrite()
	time.Sleep(10 * time.Millisecond)
	if PeerGone(s) {
		t.Error("a half-closed client counts as gone")
	}
	c.Close()
	s.Close()
	c, s = accept()
	c.Close()
	time.Sleep(10 * time.Millisecond)
	if !PeerGone(s) {
		t.Error("a closed client is not gone")
	}
	s.Close()
}

func TestForeign(t *testing.T) {
	if BootID() == "" || PIDNamespace() == "" {
		t.Skip("no boot id or pid namespace here")
	}
	local := SessionInfo{BootID: BootID(), PIDNS: PIDNamespace()}
	if f := local.Foreign(); f != "" {
		t.Errorf("local: %q", f)
	}
	if f := (SessionInfo{}).Foreign(); f != "" {
		t.Errorf("a file without the fields: %q", f)
	}
	if f := (SessionInfo{BootID: "x", PIDNS: PIDNamespace()}).Foreign(); f != ForeignBoot {
		t.Errorf("other boot: %q", f)
	}
	if f := (SessionInfo{BootID: BootID(), PIDNS: "pid:[1]"}).Foreign(); f != ForeignPIDNS {
		t.Errorf("other namespace: %q", f)
	}
}

// A foreground run's argv is display only: register never refuses it
// for its count, and CapArgv keeps the request far below the limit.
func TestRegisterArgvNotLimited(t *testing.T) {
	many := make([]string, 5000)
	for i := range many {
		many[i] = "file.py"
	}
	if err := (Request{Op: OpRegister, PID: 3, Argv: many}).Validate(); err != nil {
		t.Errorf("register with %d arguments: %v", len(many), err)
	}
	big := []string{"pytest", strings.Repeat("x", 70000)}
	r := Request{Op: OpRegister, PID: 3, Argv: CapArgv(big, MaxStoredArgv)}
	b, _ := json.Marshal(r)
	if len(b) > RequestLimit(OpRegister) {
		t.Errorf("a capped register request is %d bytes, over %d", len(b), RequestLimit(OpRegister))
	}
}
