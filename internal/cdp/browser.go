package cdp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// BrowserOptions describe a Chromium to start with its CDP pipe.
type BrowserOptions struct {
	// Path is the Chromium executable.
	Path string
	// ProfileDir is passed as --user-data-dir. It is required: Chromium
	// 136 and later refuse remote debugging on the default profile, and
	// a separate directory keeps browsers from sharing a profile lock.
	ProfileDir string
	// Flags are extra Chromium switches, each starting with "-". Flags
	// that open a debugging port or change the pipe are refused.
	Flags []string
	// URL is the first page, or "". It must not start with "-".
	URL string
	// Env is the browser's environment; nil means this process's.
	Env []string
}

// refusedFlags are switches the caller may not pass. The port switches
// would put an unauthenticated endpoint next to the pipe;
// --remote-debugging-pipe=cbor would change the framing, and a second
// --user-data-dir would override ProfileDir.
var refusedFlags = []string{
	"remote-debugging-port",
	"remote-debugging-address",
	"remote-debugging-socket-name",
	"remote-allow-origins",
	"remote-debugging-pipe",
	"user-data-dir",
}

// checkFlag refuses an argument that isn't a switch, and a refused
// switch. Chromium reads both "-name" and "--name", and ignores the
// part after "=" when matching.
func checkFlag(f string) error {
	if !strings.HasPrefix(f, "-") {
		return fmt.Errorf("browser flag %q does not start with -", f)
	}
	name := strings.TrimPrefix(strings.TrimPrefix(f, "-"), "-")
	if name == "" {
		return fmt.Errorf("browser flag %q is not a switch", f)
	}
	name, _, _ = strings.Cut(name, "=")
	name = strings.ToLower(name)
	if slices.Contains(refusedFlags, name) {
		return fmt.Errorf("browser flag %q is not allowed: the browser's CDP endpoint is served with a token instead", f)
	}
	return nil
}

// CheckFlags refuses what NewBrowser refuses in flags, for callers that
// hand the flags to a browser started elsewhere.
func CheckFlags(flags []string) error {
	for _, f := range flags {
		if err := checkFlag(f); err != nil {
			return err
		}
	}
	return nil
}

// Browser is a Chromium command with its CDP pipe. Set Cmd's Stdout,
// Stderr, Dir or SysProcAttr as needed, then call Start and attach
// Pipe to a Proxy. Close it if it is never started.
type Browser struct {
	Cmd *exec.Cmd

	toBrowser   *os.File // our end of fd 3
	fromBrowser *os.File // our end of fd 4
	childEnds   []*os.File
}

// NewBrowser builds the command
//
//	<path> --remote-debugging-pipe --user-data-dir=<profile> --no-first-run
//	  --no-default-browser-check --password-store=basic [flags...] [url]
//
// with fd 3 and fd 4 wired to the pipe through Cmd.ExtraFiles.
func NewBrowser(o BrowserOptions) (*Browser, error) {
	if o.Path == "" {
		return nil, errors.New("no browser executable given")
	}
	if o.ProfileDir == "" {
		return nil, errors.New("no browser profile directory given")
	}
	if strings.HasPrefix(o.URL, "-") {
		return nil, errors.New("url must not start with -")
	}
	if err := CheckFlags(o.Flags); err != nil {
		return nil, err
	}
	args := []string{"--remote-debugging-pipe", "--user-data-dir=" + o.ProfileDir,
		"--no-first-run", "--no-default-browser-check", "--password-store=basic"}
	args = append(args, o.Flags...)
	if o.URL != "" {
		args = append(args, o.URL)
	}

	// fd 3: commands to the browser; fd 4: its replies and events.
	cmdR, cmdW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	respR, respW, err := os.Pipe()
	if err != nil {
		cmdR.Close()
		cmdW.Close()
		return nil, err
	}
	cmd := exec.Command(o.Path, args...)
	cmd.Env = o.Env
	cmd.ExtraFiles = []*os.File{cmdR, respW}
	return &Browser{Cmd: cmd, toBrowser: cmdW, fromBrowser: respR, childEnds: []*os.File{cmdR, respW}}, nil
}

// Start starts the browser and closes this process's copies of the
// child's pipe ends, so that the pipe ends when the browser exits. After
// a failed start the whole pipe is closed.
func (b *Browser) Start() error { return b.StartWith((*exec.Cmd).Start) }

// StartWith is Start with start in place of Cmd.Start, for a caller that
// forks its children in a particular way (from a locked thread, say).
func (b *Browser) StartWith(start func(*exec.Cmd) error) error {
	err := start(b.Cmd)
	b.closeChildEnds()
	if err != nil {
		b.Close()
	}
	return err
}

func (b *Browser) closeChildEnds() {
	for _, f := range b.childEnds {
		f.Close()
	}
	b.childEnds = nil
}

// Pipe returns this process's ends: read the browser's messages from r,
// write commands to w. Proxy.Attach takes both.
func (b *Browser) Pipe() (r io.ReadCloser, w io.WriteCloser) {
	return b.fromBrowser, b.toBrowser
}

// Close closes every pipe end this process holds. It does not stop the
// browser process.
func (b *Browser) Close() error {
	b.closeChildEnds()
	b.toBrowser.Close()
	b.fromBrowser.Close()
	return nil
}
