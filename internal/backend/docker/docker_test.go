package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/des"
	"encoding/binary"
	"errors"
	"io"
	"math/bits"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helperbin"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
)

func testSpec() spec {
	return spec{
		Name: "agent-display-1000", Image: "agent-display-desktop:abc", User: "1000:1000",
		Home: "/home/u", Mounts: []string{"/home/u", "/work"}, Grace: time.Minute,
		Helper:     helperbin.Helper{Data: []byte("\x7fELF"), Hash: "1234"},
		HelperPath: "/opt/agent-display/agent-display-1234",
	}
}

func TestCreateArgs(t *testing.T) {
	s := testSpec()
	got := strings.Join(s.createArgs(), " ")
	for _, want := range []string{
		"create --rm --init --name agent-display-1000 --net=host --shm-size=1g --security-opt seccomp=unconfined --user 1000:1000 --workdir / --env HOME=/home/u",
		"--label " + LabelApp + "=1",
		"--label " + LabelImage + "=agent-display-desktop:abc",
		"--label " + LabelSettings + "=" + s.settingsHash(),
		"--label " + LabelHelper + "=1234",
		"--mount type=bind,source=/home/u,target=/home/u --mount type=bind,source=/work,target=/work",
		"agent-display-desktop:abc /opt/agent-display/agent-display-1234 helper container --grace 1m0s",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if !strings.HasSuffix(got, "--grace 1m0s") {
		t.Errorf("args end %q", got)
	}
}

func TestSettingsHash(t *testing.T) {
	base := testSpec()
	h := base.settingsHash()
	if len(h) != 16 {
		t.Errorf("hash %q", h)
	}
	// The helper is copied in, not a setting: a new helper keeps the container.
	same := base
	same.Helper = helperbin.Helper{Hash: "other"}
	same.HelperPath = "/opt/agent-display/agent-display-other"
	if same.settingsHash() != h {
		t.Error("helper changed the settings hash")
	}
	for name, mod := range map[string]func(*spec){
		"image":  func(s *spec) { s.Image = "agent-display-desktop:def" },
		"mounts": func(s *spec) { s.Mounts = []string{"/home/u"} },
		"order":  func(s *spec) { s.Mounts = []string{"/work", "/home/u"} },
		"grace":  func(s *spec) { s.Grace = time.Hour },
		"user":   func(s *spec) { s.User = "1001:1001" },
	} {
		s := base
		s.Mounts = slices.Clone(base.Mounts)
		mod(&s)
		if s.settingsHash() == h {
			t.Errorf("%s: same hash", name)
		}
	}
}

func TestHelperTar(t *testing.T) {
	h := helperbin.Helper{Data: []byte("binary"), Hash: "abcd"}
	tr := tar.NewReader(bytes.NewReader(helperTar(h)))
	hdr, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(tr)
	if hdr.Name != helper.BinaryName("abcd") || hdr.Mode != 0o755 || string(data) != "binary" {
		t.Errorf("%+v %q", hdr, data)
	}
}

func TestImageSource(t *testing.T) {
	a := imageSource{Dockerfile: []byte("FROM a\n")}
	b := imageSource{Dockerfile: []byte("FROM b\n")}
	if a.Tag() == b.Tag() || !strings.HasPrefix(a.Tag(), ImageRepo+":") || len(a.Hash()) != 12 {
		t.Errorf("%s %s", a.Tag(), b.Tag())
	}
	if len(defaultImageSource().Dockerfile) == 0 {
		t.Error("no built-in Dockerfile")
	}
}

func TestInsideMounts(t *testing.T) {
	m := []string{"/home/u", "/work"}
	for dir, want := range map[string]bool{
		"/home/u": true, "/home/u/src": true, "/work/x/y": true,
		"/home/user2": false, "/home": false, "/tmp": false, "/": false,
	} {
		if got := insideMounts(dir, m); got != want {
			t.Errorf("%s: %v", dir, got)
		}
	}
}

func TestBusyDisplays(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	// Display 0 of a base one below the bound port is busy on VNC.
	if port < 2 {
		t.Skip("odd port")
	}
	got := busyDisplays(1, port-1, 60000)
	if len(got) == 0 || got[0] != 1 {
		t.Errorf("busy %v (port %d)", got, port)
	}
}

func TestBackoff(t *testing.T) {
	b := New(config.Defaults(), paths.Paths{Runtime: filepath.Join(t.TempDir(), "rt")})
	if err := b.p.EnsureRuntime(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(10000, 0)
	if b.blocked("k", now) != nil {
		t.Fatal("blocked with no record")
	}
	b.recordFailure("k", errors.New("boom"), now)
	if err := b.blocked("k", now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("not blocked: %v", err)
	}
	if b.blocked("other", now.Add(time.Second)) != nil {
		t.Error("another image or settings is blocked too")
	}
	if b.blocked("k", now.Add(minBackoff)) != nil {
		t.Error("blocked after the backoff")
	}
	// Failing again doubles the backoff, up to maxBackoff.
	b.recordFailure("k", errors.New("boom"), now)
	if b.blocked("k", now.Add(minBackoff+time.Second)) == nil {
		t.Error("backoff did not double")
	}
	for range 10 {
		b.recordFailure("k", errors.New("boom"), now)
	}
	if b.blocked("k", now.Add(maxBackoff)) != nil {
		t.Error("backoff past the maximum")
	}
	// A clock that went backwards doesn't block forever.
	if b.blocked("k", now.Add(-time.Hour)) != nil {
		t.Error("blocked before the failure")
	}
}

// fakeDocker writes a docker script that prints out and exits with code.
func fakeDocker(t *testing.T, script string) *client {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "docker")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &client{path: p, env: []string{"PATH=/usr/bin:/bin"}}
}

func TestPreflight(t *testing.T) {
	b := New(config.Defaults(), paths.Paths{})
	ctx := context.Background()
	for _, tc := range []struct {
		script  string
		runtime string
		arch    string
		err     string
	}{
		{script: "echo 'Docker Desktop|aarch64|linux'", runtime: "Docker Desktop", arch: "arm64"},
		{script: "echo 'OrbStack|x86_64|linux'", runtime: "OrbStack", arch: "amd64"},
		{script: "echo 'Debian GNU/Linux 13 (trixie)|x86_64|linux'", arch: "amd64"},
		{script: "echo 'Windows|x86_64|windows'", err: "runs windows containers"},
		{script: "echo 'Debian|s390x|linux'", err: "architecture is s390x"},
		{script: "echo 'permission denied while trying to connect to the docker API' >&2; exit 1", err: "permission denied"},
		{script: "echo 'Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?' >&2; exit 1", err: "not running"},
		{script: "echo 'something odd' >&2; exit 1", err: "something odd"},
	} {
		s, err := b.preflight(ctx, fakeDocker(t, tc.script))
		if tc.err != "" {
			var ue *UnusableError
			if err == nil || !strings.Contains(err.Error(), tc.err) || !errors.As(err, &ue) {
				t.Errorf("%s: err %v", tc.script, err)
			}
			continue
		}
		if err != nil || s.Runtime != tc.runtime || s.Arch != tc.arch {
			t.Errorf("%s: %+v %v", tc.script, s, err)
		}
	}
}

func TestFindDocker(t *testing.T) {
	if _, err := findDocker([]string{"PATH=" + t.TempDir()}); !errors.Is(err, errNoCLI) {
		t.Errorf("no docker: %v", err)
	}
	c := fakeDocker(t, "")
	got, err := findDocker([]string{"PATH=relative:" + filepath.Dir(c.path)})
	if err != nil || got != c.path {
		t.Errorf("%q %v", got, err)
	}
}

// fakeXvnc serves the server side of RFB 3.8 with VNC authentication
// for password, then expects ClientInit and sends a ServerInit.
func fakeXvnc(t *testing.T, c net.Conn, password string) {
	defer c.Close()
	r := bufio.NewReader(c)
	io.WriteString(c, rfbVersion)
	v := make([]byte, 12)
	if _, err := io.ReadFull(r, v); err != nil {
		return
	}
	c.Write([]byte{1, secVNCAuth})
	sel, _ := r.ReadByte()
	if sel != secVNCAuth {
		t.Errorf("client chose %d", sel)
		return
	}
	challenge := []byte("fedcba9876543210")
	c.Write(challenge)
	resp := make([]byte, 16)
	if _, err := io.ReadFull(r, resp); err != nil {
		return
	}
	key := make([]byte, 8)
	copy(key, password)
	for i := range key {
		key[i] = bits.Reverse8(key[i])
	}
	ciph, _ := des.NewCipher(key)
	want := make([]byte, 16)
	ciph.Encrypt(want[:8], challenge[:8])
	ciph.Encrypt(want[8:], challenge[8:])
	if !bytes.Equal(resp, want) {
		reason := "Authentication failure"
		c.Write(binary.BigEndian.AppendUint32([]byte{0, 0, 0, 1}, uint32(len(reason))))
		io.WriteString(c, reason)
		return
	}
	c.Write([]byte{0, 0, 0, 0})
	shared, err := r.ReadByte()
	if err != nil || shared != 1 {
		return
	}
	init := binary.BigEndian.AppendUint16(nil, 640)
	init = binary.BigEndian.AppendUint16(init, 480)
	init = append(init, make([]byte, 16)...)
	init = binary.BigEndian.AppendUint32(init, 4)
	c.Write(append(init, "test"...))
	io.Copy(io.Discard, r)
}

// noneClient does the client side of a None handshake and ClientInit,
// and returns the framebuffer size.
func noneClient(c net.Conn) (int, int, error) {
	c.SetDeadline(time.Now().Add(5 * time.Second))
	r := bufio.NewReader(c)
	v := make([]byte, 12)
	if _, err := io.ReadFull(r, v); err != nil {
		return 0, 0, err
	}
	io.WriteString(c, rfbVersion)
	n, _ := r.ReadByte()
	types := make([]byte, n)
	io.ReadFull(r, types)
	if !bytes.Equal(types, []byte{secNone}) {
		return 0, 0, errors.New("types " + string(types))
	}
	c.Write([]byte{secNone})
	res := make([]byte, 4)
	if _, err := io.ReadFull(r, res); err != nil || binary.BigEndian.Uint32(res) != 0 {
		return 0, 0, errors.New("security result")
	}
	c.Write([]byte{1})
	init := make([]byte, 24)
	if _, err := io.ReadFull(r, init); err != nil {
		return 0, 0, err
	}
	return int(binary.BigEndian.Uint16(init)), int(binary.BigEndian.Uint16(init[2:])), nil
}

func TestVNCBridge(t *testing.T) {
	up, srv := net.Pipe()
	go fakeXvnc(t, srv, "pw123456")
	if err := vncAuth(up, "pw123456"); err != nil {
		t.Fatal(err)
	}
	client := bridgeNone(up)
	defer client.Close()
	w, h, err := noneClient(client)
	if err != nil || w != 640 || h != 480 {
		t.Fatalf("%dx%d %v", w, h, err)
	}
}

func TestVNCAuthWrongPassword(t *testing.T) {
	up, srv := net.Pipe()
	go fakeXvnc(t, srv, "right")
	err := vncAuth(up, "wrong")
	var ae *AuthError
	if !errors.As(err, &ae) || ae.Reason != "Authentication failure" {
		t.Errorf("err %v", err)
	}
}

func TestVNCAuthNotOffered(t *testing.T) {
	up, srv := net.Pipe()
	go func() {
		defer srv.Close()
		io.WriteString(srv, rfbVersion)
		io.ReadFull(srv, make([]byte, 12))
		srv.Write([]byte{1, secNone})
	}()
	var ae *AuthError
	if err := vncAuth(up, "x"); !errors.As(err, &ae) {
		t.Errorf("err %v", err)
	}
}

func TestServeNoneOldClient(t *testing.T) {
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serveNone(a) }()
	r := bufio.NewReader(b)
	io.ReadFull(r, make([]byte, 12))
	io.WriteString(b, "RFB 003.003\n")
	// The server says why and gives up.
	n, _ := r.ReadByte()
	if n != 0 {
		t.Errorf("types count %d", n)
	}
	if reason := readReason(r); !strings.Contains(reason, "3.8") {
		t.Errorf("reason %q", reason)
	}
	if err := <-done; err == nil {
		t.Error("old client accepted")
	}
}

// inspectJSON is `docker container inspect` of a running container with
// settings hash settings, home /home/old and the given bind mounts.
func inspectJSON(id, settings string, mounts ...string) string {
	var ms []string
	for _, m := range mounts {
		ms = append(ms, `{"Type":"bind","Source":"`+m+`","Destination":"`+m+`","RW":true}`)
	}
	ms = append(ms, `{"Type":"volume","Source":"/var/lib/docker/volumes/x","Destination":"/data"}`,
		`{"Type":"bind","Source":"/elsewhere","Destination":"/moved"}`)
	return `[{"Id":"` + id + `","State":{"Status":"running","Running":true},` +
		`"Config":{"Env":["PATH=/usr/bin","HOME=/home/old"],"Labels":{"` + LabelSettings + `":"` + settings + `"}},` +
		`"Mounts":[` + strings.Join(ms, ",") + `]}]`
}

func TestParseInspect(t *testing.T) {
	st, err := parseInspect([]byte(inspectJSON("abc", "h1", "/work", "/home/old")))
	if err != nil {
		t.Fatal(err)
	}
	if !st.Exists || st.ID != "abc" || !st.Running || st.Status != "running" || st.Settings != "h1" || st.Home != "/home/old" || !slices.Equal(st.Mounts, []string{"/work", "/home/old"}) {
		t.Errorf("%+v", st)
	}
	if _, err := parseInspect([]byte("[]")); err == nil {
		t.Error("no container parsed")
	}
	// The session works with the container's home and mounts, home first.
	a := testSpec().actual(st)
	if a.Home != "/home/old" || !slices.Equal(a.Mounts, []string{"/home/old", "/work"}) || a.Name != testSpec().Name {
		t.Errorf("actual %+v", a)
	}
}

// scriptedDocker is a fake docker CLI that logs its arguments to the
// returned file and answers inspect with inspect, `stat` with size and
// `helper status` with status.
func scriptedDocker(t *testing.T, inspect, size, status string) (*client, string) {
	t.Helper()
	dir := t.TempDir()
	log, in := filepath.Join(dir, "log"), filepath.Join(dir, "inspect")
	if err := os.WriteFile(in, []byte(inspect), 0o600); err != nil {
		t.Fatal(err)
	}
	return fakeDocker(t, `echo "$*" >> '`+log+`'
case "$1" in
container) cat '`+in+`' ;;
cp) cat > /dev/null ;;
exec)
	case "$*" in
	*" stat "*) echo '`+size+`' ;;
	*"helper status"*) echo '`+status+`' ;;
	esac ;;
esac
`), log
}

// A container with other settings that is in use is reused with its own
// home and mounts, not the configured ones.
func TestEnsureContainerReusesActualMounts(t *testing.T) {
	s := testSpec()
	c, _ := scriptedDocker(t, inspectJSON("abc", "other", "/home/old", "/old-work"), "4", `{"displays":1}`)
	var warn bytes.Buffer
	used, created, err := ensureContainer(context.Background(), c, s, &warn)
	if err != nil || created {
		t.Fatalf("created %v err %v", created, err)
	}
	if used.ID != "abc" || used.Home != "/home/old" || !slices.Equal(used.Mounts, []string{"/home/old", "/old-work"}) {
		t.Errorf("used %+v", used)
	}
	if !strings.Contains(warn.String(), "other settings") {
		t.Errorf("warning %q", warn.String())
	}

	// With the same settings, s is used as it is.
	c, _ = scriptedDocker(t, inspectJSON("abc", s.settingsHash(), "/home/old"), "4", `{"displays":0}`)
	used, _, err = ensureContainer(context.Background(), c, s, io.Discard)
	if err != nil || used.ID != "abc" || used.Home != s.Home || !slices.Equal(used.Mounts, s.Mounts) {
		t.Errorf("same settings: %+v %v", used, err)
	}
}

func TestReplaced(t *testing.T) {
	used := testSpec()
	used.ID = "abc"
	ctx := context.Background()
	c, _ := scriptedDocker(t, inspectJSON("abc", "h"), "", "")
	if replaced(ctx, c, used) {
		t.Error("the same container counts as replaced")
	}
	c, _ = scriptedDocker(t, inspectJSON("def", "h"), "", "")
	if !replaced(ctx, c, used) {
		t.Error("another container with the name doesn't count as replaced")
	}
	gone := fakeDocker(t, "echo 'Error: No such container: agent-display-1000' >&2; exit 1")
	if !replaced(ctx, gone, used) {
		t.Error("a removed container doesn't count as replaced")
	}
}

// A helper that is missing or shorter than it should be (an interrupted
// docker cp) is copied again; one of the full size is left.
func TestCopyHelper(t *testing.T) {
	s := testSpec()
	for _, tc := range []struct {
		size string
		copy bool
	}{{"4", false}, {"2", true}, {"", true}} {
		c, log := scriptedDocker(t, "", tc.size, "")
		if err := copyHelper(context.Background(), c, s); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(log)
		if copied := strings.Contains(string(b), "cp - "+s.Name+":/opt/agent-display"); copied != tc.copy {
			t.Errorf("size %q: copied %v, log:\n%s", tc.size, copied, b)
		}
	}
}
