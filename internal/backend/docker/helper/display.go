package helper

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/backend/x11"
	"github.com/richard-cutler/agent-display/internal/paths"
)

// configTimeout bounds the wait for the DisplayConfig line.
const configTimeout = 30 * time.Second

// maxLine bounds one request line.
const maxLine = 1 << 20

// runGrace is how long the display's commands get between SIGTERM and
// SIGKILL at stop.
const runGrace = 5 * time.Second

// display is `helper display`: see the package comment. It exits 0 after
// a stop (a stop request or stdin closing), ExitDied when the desktop
// died, ExitClosing when the container is stopping, 1 on other errors.
func (h *cmd) display(args []string) error {
	if len(args) != 0 {
		return exitCode(2, errors.New("display takes no arguments; it reads its configuration from stdin"))
	}
	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go readLines(h.stdin, lines, readErr)
	var cfg DisplayConfig
	select {
	case l, ok := <-lines:
		if !ok {
			return errors.New("no configuration on stdin")
		}
		if err := json.Unmarshal(l, &cfg); err != nil {
			return fmt.Errorf("the configuration: %w", err)
		}
	case <-time.After(configTimeout):
		return errors.New("no configuration on stdin")
	}
	if err := cfg.check(); err != nil {
		return err
	}
	live, err := inContainer.register(cfg.Key)
	if errors.Is(err, errClosing) {
		return exitCode(ExitClosing, err)
	}
	if err != nil {
		return err
	}
	dir := DisplayDir(cfg.Key)
	s := &supervisor{cmd: h, cfg: cfg, dir: dir, out: json.NewEncoder(h.stdout)}
	s.log = slog.New(slog.NewTextHandler(h.stderr, nil))
	defer func() {
		os.RemoveAll(dir)
		live.Unlock()
	}()

	// The start ends early when stdin closes: the session is gone.
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	stdinGone := make(chan struct{})
	go func() {
		<-readErr
		close(stdinGone)
		cancel()
	}()
	if err := s.start(ctx); err != nil {
		s.stop()
		if errors.Is(err, backend.ErrDisplayDied) {
			return exitCode(ExitDied, err)
		}
		return err
	}
	s.send(Message{Event: EventReady, Ready: s.ready})

	reqs := make(chan Request)
	go func() {
		for l := range lines {
			var r Request
			if err := json.Unmarshal(l, &r); err != nil {
				s.log.Warn("bad request", "err", err)
				continue
			}
			reqs <- r
		}
	}()
	for {
		select {
		case <-stdinGone:
			s.stop()
			return nil
		case <-s.disp.Done():
			err := s.disp.Err()
			s.stop()
			msg := "the desktop ended"
			if err != nil {
				msg = err.Error()
			}
			s.send(Message{Event: EventDied, Error: msg})
			if errors.Is(err, backend.ErrDisplayDied) {
				return exitCode(ExitDied, nil)
			}
			return exitCode(1, nil)
		case r := <-reqs:
			if r.Op == OpStop {
				s.stop()
				s.send(Message{ID: r.ID})
				return nil
			}
			go s.handle(ctx, r)
		}
	}
}

// readLines sends each line of r, then closes lines and sends why r
// ended.
func readLines(r io.Reader, lines chan<- []byte, done chan<- error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		lines <- slices.Clone(sc.Bytes())
	}
	close(lines)
	err := sc.Err()
	if err == nil {
		err = io.EOF
	}
	done <- err
}

func (c DisplayConfig) check() error {
	switch {
	case !ValidKey(c.Key):
		return fmt.Errorf("bad display key %q", c.Key)
	case c.Width < 1 || c.Height < 1 || c.Width > 8192 || c.Height > 8192:
		return fmt.Errorf("bad size %dx%d", c.Width, c.Height)
	case len(c.Password) == 0 || len(c.Password) > MaxPassword:
		return errors.New("the VNC password must be 1 to 8 bytes")
	case c.VNCPortBase < 1 || c.CDPPortBase < 1:
		return errors.New("bad port bases")
	case c.Profile != "" && !filepath.IsAbs(c.Profile):
		return fmt.Errorf("browser profile %q is not absolute", c.Profile)
	}
	return nil
}

// supervisor is a running `helper display`.
type supervisor struct {
	cmd *cmd
	cfg DisplayConfig
	dir string
	log *slog.Logger

	outMu sync.Mutex
	out   *json.Encoder

	disp  backend.Display
	ready *Ready

	browser browserState

	stopOnce sync.Once
}

func (s *supervisor) send(m Message) {
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if err := s.out.Encode(m); err != nil {
		s.log.Warn("writing to the session", "err", err)
	}
}

// start writes the password file, the shims and the opener settings,
// then starts the desktop with the X11 backend in TCP mode.
func (s *supervisor) start(ctx context.Context) error {
	for _, d := range []string{runsDir, shimsDir} {
		if err := os.Mkdir(filepath.Join(s.dir, d), 0o700); err != nil {
			return err
		}
	}
	pw, err := ObfuscatePassword(s.cfg.Password)
	if err != nil {
		return err
	}
	pwFile := filepath.Join(s.dir, passwordFile)
	if err := paths.WriteFileAtomic(pwFile, pw, 0o600); err != nil {
		return err
	}
	if err := writeShims(s.cfg.Key); err != nil {
		return fmt.Errorf("writing the URL opener shims: %w", err)
	}
	busy := map[int]bool{}
	for _, n := range s.cfg.Busy {
		busy[n] = true
	}
	tcp := x11.TCP{
		PortBase:     s.cfg.VNCPortBase,
		PasswordFile: pwFile,
		Skip: func(n int) bool {
			return busy[n] || !PortFree(s.cfg.VNCPortBase+n) || !PortFree(s.cfg.CDPPortBase+n)
		},
	}
	b := x11.NewTCP(tcp)
	env := s.cfg.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	disp, err := b.Start(ctx, backend.StartOptions{
		Name: s.cfg.Name, Dir: s.dir, Width: s.cfg.Width, Height: s.cfg.Height,
		DisplayBase: s.cfg.DisplayBase, AllocLock: AllocLock, Bus: s.cfg.Bus,
		Shims: ShimDir(s.cfg.Key), Env: env, Log: s.cmd.stderr,
	})
	if err != nil {
		return err
	}
	s.disp = disp
	info := disp.Info()
	r := &Ready{Display: info.Display, Number: info.Number, VNCPort: tcp.Port(info.Number),
		CDPPort: s.cfg.CDPPortBase + info.Number, Bus: info.Bus}
	if c, ok := disp.(interface{ Cookie() []byte }); ok {
		r.Cookie = hex.EncodeToString(c.Cookie())
	}
	s.ready = r
	return writeOpenSettings(s.cfg.Key, openSettings{Display: info.Display, Profile: s.cfg.Profile})
}

// stop ends the browser, the commands and the desktop, once.
func (s *supervisor) stop() {
	s.stopOnce.Do(func() {
		s.browser.stop()
		if ValidKey(s.cfg.Key) {
			endRuns(s.cfg.Key, runGrace)
		}
		if s.disp != nil {
			s.disp.Stop(context.Background())
		}
	})
}

// handle answers one request.
func (s *supervisor) handle(ctx context.Context, r Request) {
	reply := Message{ID: r.ID}
	switch r.Op {
	case OpSize:
		w, h, err := s.disp.Size(ctx)
		if err != nil {
			reply.Error = err.Error()
		}
		reply.Width, reply.Height = w, h
	case OpBrowser:
		if r.Browser == nil {
			reply.Error = "no browser options"
			break
		}
		ep, err := s.browser.start(ctx, s, *r.Browser)
		if err != nil {
			reply.Error = err.Error()
		}
		reply.Browser = ep
	case OpBrowserStop:
		s.browser.stop()
	default:
		reply.Error = "unknown op " + strconv.Quote(r.Op)
	}
	s.send(reply)
}

// PortFree reports whether nothing listens on 127.0.0.1:port, by binding
// it.
func PortFree(port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	l.Close()
	return true
}
