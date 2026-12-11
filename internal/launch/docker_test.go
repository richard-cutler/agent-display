package launch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/proto"
)

func dockerSession() proto.SessionInfo {
	return proto.SessionInfo{
		Name:    "s",
		Backend: proto.BackendDocker,
		Docker: &proto.DockerInfo{
			Container: "agent-display-1000", User: "1000:1000",
			Helper: "/opt/agent-display/agent-display-abcd", Key: "0123456789abcdef",
			Mounts: []string{"/home/u"},
		},
	}
}

func TestExecArgs(t *testing.T) {
	k := dockerSession().Docker
	args := execArgs("/usr/bin/docker", k, "/home/u/src", true, Options{Stdin: true, TTY: true})
	want := []string{"/usr/bin/docker", "exec", "-i", "-t", "-u", "1000:1000", "-w", "/home/u/src",
		"--env-file", "/dev/fd/3", "agent-display-1000"}
	if !slices.Equal(args, want) {
		t.Errorf("args\n got %q\nwant %q", args, want)
	}
	args = execArgs("docker", k, "/", false, Options{})
	if slices.Contains(args, "-i") || slices.Contains(args, "-t") || slices.Contains(args, "--env-file") {
		t.Errorf("no stdin, tty or env: %q", args)
	}
}

// readEnvFile reads data as docker's --env-file reader does (one
// NAME=VALUE per line, leading space trimmed, # comments, lines split at
// \n with a trailing \r dropped) and unpacks the proto.EnvPacked chunks
// as `helper run` does.
func readEnvFile(t *testing.T, data []byte) map[string]string {
	t.Helper()
	got := map[string]string{}
	var packed strings.Builder
	chunks := 0
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		if !utf8.Valid(sc.Bytes()) {
			t.Fatalf("invalid UTF-8 line %q", sc.Bytes())
		}
		line := strings.TrimLeftFunc(sc.Text(), unicode.IsSpace)
		if line == "" || strings.HasPrefix(line, "#") {
			t.Fatalf("line docker skips: %q", line)
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.ContainsAny(name, " \t") {
			t.Fatalf("bad line %q", line)
		}
		if strings.HasPrefix(name, proto.EnvPacked) {
			if name != proto.EnvPacked+strconv.Itoa(chunks) {
				t.Fatalf("chunk %s, want number %d", name, chunks)
			}
			chunks++
			packed.WriteString(value)
			continue
		}
		got[name] = value
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("docker's reader fails: %v", err)
	}
	if packed.Len() > 0 {
		raw, err := base64.StdEncoding.DecodeString(packed.String())
		if err != nil {
			t.Fatal(err)
		}
		for e := range strings.SplitSeq(string(raw), "\x00") {
			name, value, _ := strings.Cut(e, "=")
			got[name] = value
		}
	}
	return got
}

func TestEnvFileData(t *testing.T) {
	long := strings.Repeat("v", 70<<10)
	env := []string{"FOO=1", "PATH=/inside/bin", "BAR=x=y", "FOO=2", "DOCKER_HOST=unix:///x", "broken", "=v",
		"SPACE= lead and trail ", "BASH_FUNC_f%%=() {  echo hi\n}", "CR=ends\r", "MID=a\rb",
		"BIN=\xff\xfe", "#HASH=1", "\uFEFFBOM=1", "LONG=" + long, "EMPTY="}
	data := envFileData(env)
	want := map[string]string{"FOO": "2", "PATH": "/inside/bin", "BAR": "x=y", "DOCKER_HOST": "unix:///x",
		"SPACE": " lead and trail ", "BASH_FUNC_f%%": "() {  echo hi\n}", "CR": "ends\r", "MID": "a\rb",
		"BIN": "\xff\xfe", "#HASH": "1", "\uFEFFBOM": "1", "LONG": long, "EMPTY": ""}
	got := readEnvFile(t, data)
	if len(got) != len(want) {
		t.Errorf("got %d variables, want %d", len(got), len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q: got %.40q, want %.40q", k, got[k], v)
		}
	}
	// Plain variables stay readable lines.
	if !strings.Contains(string(data), "\nBAR=x=y\n") || !strings.HasPrefix(string(data), "FOO=2\n") {
		t.Errorf("data %.200q", data)
	}
	if envFileData(nil) != nil || envFileData([]string{"broken"}) != nil {
		t.Error("data for no variables")
	}
}

func TestInsideMounts(t *testing.T) {
	m := []string{"/home/u", "/w"}
	for dir, want := range map[string]bool{"/": true, "/home/u": true, "/home/u/a": true, "/w/x": true, "/home": false, "/home/u2": false, "/tmp": false} {
		if got := insideMounts(dir, m); got != want {
			t.Errorf("%s: %v", dir, got)
		}
	}
}

// fakeDockerPATH puts a docker script in a new directory and returns a
// host environment whose PATH finds it.
func fakeDockerPATH(t *testing.T, script string) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "docker")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p, []string{"PATH=" + dir + ":/usr/bin:/bin"}
}

func TestDockerCommand(t *testing.T) {
	s := dockerSession()
	// The fake docker records its environment file and its own
	// environment's TOKEN.
	docker, host := fakeDockerPATH(t, `case "$*" in *--env-file*) cat /dev/fd/3 > "$0.env"; echo "token=$TOKEN" >> "$0.env" ;; esac
printf '%s\n' "$@" >> "$0.log"`)
	host = append(host, "TOKEN=host")
	c, err := dockerCommand(s, []string{"xterm", "-e", "a b"}, []string{"X=1", "TOKEN=secret"}, "/home/u/./src", host, Options{TTY: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.Path != docker || c.Dir != "" || c.Signal == nil || len(c.Files) != 1 {
		t.Errorf("cmd %+v", c)
	}
	// docker runs with the caller's environment exactly.
	if !slices.Equal(c.Env, host) {
		t.Errorf("env %q, want %q", c.Env, host)
	}
	got := strings.Join(c.Args, " ")
	if !strings.HasPrefix(got, "docker exec -t -u 1000:1000 -w /home/u/src --env-file /dev/fd/3 agent-display-1000 /opt/agent-display/agent-display-abcd helper run --key 0123456789abcdef --run ") ||
		!strings.HasSuffix(got, " --tty -- xterm -e a b") || strings.Contains(got, "secret") {
		t.Errorf("args %q", got)
	}
	runID := c.Args[slices.Index(c.Args, "--run")+1]
	x := c.Exec()
	if err := x.Run(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if b, _ := os.ReadFile(docker + ".env"); string(b) != "X=1\nTOKEN=secret\ntoken=host\n" {
		t.Errorf("docker read %q", b)
	}
	os.Remove(docker + ".log")

	if err := c.Signal(15); err != nil {
		t.Fatal(err)
	}
	log, _ := os.ReadFile(docker + ".log")
	if want := "exec\n-u\n1000:1000\n-w\n/\nagent-display-1000\n/opt/agent-display/agent-display-abcd\nhelper\nsignal\n--key\n0123456789abcdef\n--run\n" + runID + "\n15\n"; string(log) != want {
		t.Errorf("signal ran\n%s", log)
	}

	for name, tc := range map[string]struct {
		s   proto.SessionInfo
		cwd string
	}{
		"no docker info": {s: proto.SessionInfo{Name: "x"}, cwd: "/home/u"},
		"relative cwd":   {s: s, cwd: "src"},
		"outside mounts": {s: s, cwd: "/tmp"},
	} {
		if _, err := dockerCommand(tc.s, []string{"true"}, nil, tc.cwd, host, Options{}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := dockerCommand(s, []string{"true"}, nil, "/home/u", []string{"PATH=" + t.TempDir()}, Options{}); err == nil || !strings.Contains(err.Error(), "docker is not installed") {
		t.Errorf("no docker: %v", err)
	}
}

func TestDialCmd(t *testing.T) {
	// cat stands in for helper connect: what goes in comes back.
	c := Cmd{Path: "/bin/cat", Args: []string{"cat"}}
	conn, err := dialCmd(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("%q %v", buf, err)
	}
	conn.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, err := conn.Read(buf); err == nil {
		t.Error("read past the deadline")
	}
}
