package helper

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// probeWait bounds how long probe waits for the host to connect.
const probeWait = 10 * time.Second

// probe is `helper probe`: it listens on a free loopback port, prints
// "<port> <token>", and writes the token to the first connection. The
// host connects to the port on its own loopback; reading the token back
// shows that the container's ports reach the host (host networking).
func (h *cmd) probe(args []string) error {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer l.Close()
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	token := hex.EncodeToString(b)
	fmt.Fprintf(h.stdout, "%d %s\n", l.Addr().(*net.TCPAddr).Port, token)
	if f, ok := h.stdout.(*os.File); ok {
		f.Sync()
	}
	l.(*net.TCPListener).SetDeadline(time.Now().Add(probeWait))
	c, err := l.Accept()
	if err != nil {
		return errors.New("the host did not connect")
	}
	defer c.Close()
	_, err = io.WriteString(c, token+"\n")
	return err
}

// connect is `helper connect --key K`: it bridges stdin and stdout to
// the display's X socket, so the host can talk X to it (the keymap code
// of `type`).
func (h *cmd) connect(args []string) error {
	fs := h.flags("connect")
	key := fs.String("key", "", "the display's key")
	if err := fs.Parse(args); err != nil {
		return exitCode(2, nil)
	}
	k, err := keyFlag(*key)
	if err != nil {
		return err
	}
	o, err := readOpenSettings(k)
	if err != nil {
		return err
	}
	n, ok := displayNumber(o.Display)
	if !ok {
		return fmt.Errorf("bad display %q", o.Display)
	}
	c, err := net.Dial("unix", "/tmp/.X11-unix/X"+strconv.Itoa(n))
	if err != nil {
		return err
	}
	defer c.Close()
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(c, h.stdin)
		c.(*net.UnixConn).CloseWrite()
		done <- struct{}{}
	}()
	go func() {
		io.Copy(h.stdout, c)
		done <- struct{}{}
	}()
	<-done
	return nil
}

func displayNumber(d string) (int, bool) {
	s, ok := strings.CutPrefix(d, ":")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0
}

// clipSet is `helper clip-set --key K`: it sets the display's clipboard
// to stdin with xclip, whose serving child stays behind in the container
// until another program takes the selection. The child's stdout and
// stderr are not docker exec's, so this returns as soon as xclip's
// parent exits.
func (h *cmd) clipSet(args []string) error {
	fs := h.flags("clip-set")
	key := fs.String("key", "", "the display's key")
	if err := fs.Parse(args); err != nil {
		return exitCode(2, nil)
	}
	k, err := keyFlag(*key)
	if err != nil {
		return err
	}
	o, err := readOpenSettings(k)
	if err != nil {
		return err
	}
	text, err := io.ReadAll(io.LimitReader(h.stdin, proto.MaxClipText+1))
	if err != nil {
		return err
	}
	if len(text) > proto.MaxClipText {
		return fmt.Errorf("clipboard text is over %d bytes", proto.MaxClipText)
	}
	dir := DisplayDir(k)
	in, err := os.CreateTemp(dir, "clip-*")
	if err != nil {
		return err
	}
	defer os.Remove(in.Name())
	_, werr := in.Write(text)
	if cerr := in.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	errf, err := os.CreateTemp(dir, "clip-err-*")
	if err != nil {
		return err
	}
	os.Remove(errf.Name())
	defer errf.Close()
	c := exec.Command("/usr/bin/xclip", "-selection", "clipboard", "-i", in.Name())
	c.Env = []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8", "LC_ALL=C.UTF-8", "DISPLAY=" + o.Display, "XAUTHORITY=" + filepath.Join(dir, "Xauthority")}
	c.Dir = "/"
	c.Stderr = errf
	if err := c.Run(); err != nil {
		b := make([]byte, 4096)
		n, _ := errf.ReadAt(b, 0)
		msg := strings.TrimSpace(fence.OneLine(string(b[:n])))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("xclip: %s", msg)
	}
	return nil
}
