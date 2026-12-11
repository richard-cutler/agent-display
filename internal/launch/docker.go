package launch

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// A command on a Docker session's desktop is
//
//	docker exec [-i] [-t] -u UID:GID -w CWD --env-file /dev/fd/3 CONTAINER \
//	    HELPER helper run --key KEY --run ID [--tty] -- ARGV...
//
// The helper (the Linux agent-display binary in the container) starts
// ARGV in a process group the display records and ends at teardown, and
// exits with its status. The command's environment reaches docker in an
// unlinked temporary file on descriptor 3 (Cmd.Files), so no process
// listing shows a value, and the docker client runs with the caller's
// environment exactly as it is. Variables an env file can't carry go
// packed in proto.EnvPacked variables, which `helper run` unpacks.

// DockerProgram is the docker CLI's name, looked up in the caller's PATH.
const DockerProgram = "docker"

// envFile is where docker reads the environment: Cmd.Files[0].
const envFile = "/dev/fd/3"

// maxEnvLine is the longest line docker's env file reader takes (a
// bufio.Scanner's 64 KiB token), with room to spare.
const maxEnvLine = 60 << 10

// envFileData is env as docker's --env-file reads it: one NAME=VALUE per
// line, the value taken literally; the last of several same names wins.
// A variable a line can't carry goes packed in proto.EnvPacked chunks:
// a value with a newline or ending in a carriage return (the reader
// drops it), a name docker trims or takes for a comment, bytes that
// aren't UTF-8, and lines over maxEnvLine. nil when env is empty.
func envFileData(env []string) []byte {
	vals := map[string]string{}
	var order []string
	for _, e := range env {
		name, value, ok := strings.Cut(e, "=")
		if !ok || name == "" {
			continue
		}
		if _, dup := vals[name]; !dup {
			order = append(order, name)
		}
		vals[name] = value
	}
	var b bytes.Buffer
	var packed []string
	for _, name := range order {
		line := name + "=" + vals[name]
		if lineSafe(name, vals[name]) {
			b.WriteString(line + "\n")
		} else {
			packed = append(packed, line)
		}
	}
	if len(packed) > 0 {
		enc := base64.StdEncoding.EncodeToString([]byte(strings.Join(packed, "\x00")))
		for i := 0; len(enc) > 0; i++ {
			n := min(len(enc), maxEnvLine-64)
			fmt.Fprintf(&b, "%s%d=%s\n", proto.EnvPacked, i, enc[:n])
			enc = enc[n:]
		}
	}
	if b.Len() == 0 {
		return nil
	}
	return b.Bytes()
}

// lineSafe reports whether docker's env file reader gives back NAME and
// value as they are from a line NAME=value.
func lineSafe(name, value string) bool {
	return len(name)+len(value) < maxEnvLine &&
		utf8.ValidString(name) && utf8.ValidString(value) &&
		!strings.ContainsFunc(name, unicode.IsSpace) && !strings.HasPrefix(name, "#") && !strings.HasPrefix(name, "\uFEFF") &&
		!strings.Contains(value, "\n") && !strings.HasSuffix(value, "\r") &&
		!strings.HasPrefix(name, proto.EnvPacked)
}

// envFileOf returns an unlinked temporary file holding data, at offset
// 0. Opening /dev/fd/3 reopens it on Linux and duplicates it on macOS,
// so docker reads it from the start either way.
func envFileOf(data []byte) (*os.File, error) {
	f, err := os.CreateTemp("", "agent-display-env-")
	if err != nil {
		return nil, fmt.Errorf("the command's environment: %w", err)
	}
	os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return nil, fmt.Errorf("the command's environment: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, fmt.Errorf("the command's environment: %w", err)
	}
	return f, nil
}

// lookDocker finds docker in host's PATH.
func lookDocker(host []string) (string, error) {
	path := ""
	for _, e := range host {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path = v
		}
	}
	for _, d := range filepath.SplitList(path) {
		if !filepath.IsAbs(d) {
			continue
		}
		p := filepath.Join(d, DockerProgram)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", errors.New("docker is not installed (no docker in PATH), and the session's desktop runs in a Docker container")
}

// newRunID returns a random run id for the helper.
func newRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// insideMounts reports whether dir is one of mounts or below one. "/"
// always is: it names the container's own root, where the X tools run.
func insideMounts(dir string, mounts []string) bool {
	if dir == "/" {
		return true
	}
	for _, m := range mounts {
		if rel, err := filepath.Rel(m, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}

// execArgs is the docker exec argv up to and including the container;
// withEnv adds --env-file envFile.
func execArgs(docker string, k *proto.DockerInfo, cwd string, withEnv bool, o Options) []string {
	args := []string{docker, "exec"}
	if o.Stdin {
		args = append(args, "-i")
	}
	if o.TTY {
		args = append(args, "-t")
	}
	args = append(args, "-u", k.User, "-w", cwd)
	if withEnv {
		args = append(args, "--env-file", envFile)
	}
	return append(args, k.Container)
}

// dockerCommand wraps argv in docker exec for the session's container.
func dockerCommand(s proto.SessionInfo, argv, env []string, cwd string, host []string, o Options) (Cmd, error) {
	k := s.Docker
	if k == nil {
		return Cmd{}, fmt.Errorf("session %s has no container in its session.json", s.Name)
	}
	if !filepath.IsAbs(cwd) {
		return Cmd{}, fmt.Errorf("working directory %q is not absolute", cwd)
	}
	cwd = filepath.Clean(cwd)
	if !insideMounts(cwd, k.Mounts) {
		return Cmd{}, fmt.Errorf("working directory %s is not in a directory the container mounts (%s); run from inside one, or add its directory to docker.mounts in the config", cwd, strings.Join(k.Mounts, ", "))
	}
	docker, err := lookDocker(host)
	if err != nil {
		return Cmd{}, err
	}
	id := newRunID()
	var files []*os.File
	if data := envFileData(env); data != nil {
		f, err := envFileOf(data)
		if err != nil {
			return Cmd{}, err
		}
		files = []*os.File{f}
	}
	args := execArgs(docker, k, cwd, files != nil, o)
	args[0] = DockerProgram
	args = append(args, k.Helper, "helper", "run", "--key", k.Key, "--run", id)
	if o.TTY {
		args = append(args, "--tty")
	}
	args = append(args, "--")
	args = append(args, argv...)
	sig := func(sig syscall.Signal) error {
		c, err := helperCmd(docker, k, []string{"signal", "--key", k.Key, "--run", id, strconv.Itoa(int(sig))}, host, Options{})
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		x := exec.CommandContext(ctx, c.Path, c.Args[1:]...)
		x.Env = c.Env
		if out, err := x.CombinedOutput(); err != nil {
			return fmt.Errorf("signalling the command in the container: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	return Cmd{Path: docker, Args: args, Env: slices.Clone(host), Files: files, Signal: sig}, nil
}

// helperCmd is docker exec of `HELPER helper ARGS` in k's container.
func helperCmd(docker string, k *proto.DockerInfo, args, host []string, o Options) (Cmd, error) {
	a := execArgs(docker, k, "/", false, o)
	a[0] = DockerProgram
	a = append(a, k.Helper, "helper")
	a = append(a, args...)
	return Cmd{Path: docker, Args: a, Env: slices.Clone(host)}, nil
}

// Helper returns the docker exec of `agent-display helper ARGS` in a
// Docker session's container, for the operations that aren't a command
// on the desktop (setting the clipboard, the X connection of `type`).
func Helper(s proto.SessionInfo, args, host []string, o Options) (Cmd, error) {
	if s.Docker == nil {
		return Cmd{}, fmt.Errorf("session %s has no container in its session.json", s.Name)
	}
	docker, err := lookDocker(host)
	if err != nil {
		return Cmd{}, err
	}
	return helperCmd(docker, s.Docker, args, host, o)
}

// DialX connects to the X server of a Docker session's desktop through
// `helper connect` and returns the connection. Deadlines work: the
// connection is a pair of pipes to the docker exec process. Closing it
// ends that process.
func DialX(ctx context.Context, s proto.SessionInfo, host []string) (net.Conn, error) {
	if s.Docker == nil {
		return nil, fmt.Errorf("session %s has no container in its session.json", s.Name)
	}
	c, err := Helper(s, []string{"connect", "--key", s.Docker.Key}, host, Options{Stdin: true})
	if err != nil {
		return nil, err
	}
	return dialCmd(ctx, c)
}

// dialCmd starts c with its stdin and stdout on pipes and returns them
// as a connection.
func dialCmd(ctx context.Context, c Cmd) (net.Conn, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	x := c.Exec()
	x.Stdin, x.Stdout = inR, outW
	var errb limitedBuffer
	x.Stderr = &errb
	if err := x.Start(); err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	inR.Close()
	outW.Close()
	pc := &pipeConn{r: outR, w: inW, cmd: x, stderr: &errb}
	if err := ctx.Err(); err != nil {
		pc.Close()
		return nil, err
	}
	return pc, nil
}

// pipeConn is a net.Conn over a child's stdout (r) and stdin (w).
type pipeConn struct {
	r, w   *os.File
	cmd    *exec.Cmd
	stderr *limitedBuffer
	once   sync.Once
}

func (p *pipeConn) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if errors.Is(err, io.EOF) && n == 0 {
		if msg := strings.TrimSpace(p.stderr.String()); msg != "" {
			return 0, fmt.Errorf("%w (%s)", io.EOF, msg)
		}
	}
	return n, err
}

func (p *pipeConn) Write(b []byte) (int, error) { return p.w.Write(b) }

func (p *pipeConn) Close() error {
	p.once.Do(func() {
		p.w.Close()
		p.r.Close()
		done := make(chan struct{})
		go func() {
			p.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			p.cmd.Process.Kill()
			<-done
		}
	})
	return nil
}

func (p *pipeConn) LocalAddr() net.Addr  { return pipeAddr{} }
func (p *pipeConn) RemoteAddr() net.Addr { return pipeAddr{} }
func (p *pipeConn) SetDeadline(t time.Time) error {
	p.r.SetDeadline(t)
	return p.w.SetDeadline(t)
}
func (p *pipeConn) SetReadDeadline(t time.Time) error  { return p.r.SetDeadline(t) }
func (p *pipeConn) SetWriteDeadline(t time.Time) error { return p.w.SetDeadline(t) }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "docker exec" }

// limitedBuffer keeps the first 4 KiB written to it.
type limitedBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := 4096 - len(l.buf); room > 0 {
		l.buf = append(l.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.buf)
}
