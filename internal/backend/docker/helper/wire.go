// Package helper is the agent-display helper that runs inside the Docker
// backend's container: the hidden `agent-display helper` command of the
// Linux binary that the backend copies into the container.
//
// One container serves every Docker session of a user. Its first
// process (under docker's init) is `helper container`, which stops the
// container a grace period after the last display ended. Each session
// runs one `helper display` through a long-lived `docker exec -i`: it
// allocates a display number, starts Xvnc (VNC on 127.0.0.1:<port>
// with VncAuth), openbox and maybe a private bus with the native X11
// backend's code, answers requests from the session on its stdin and
// stdout (DisplayConfig, Request, Message), and ends everything when
// the session asks or its stdin closes, which is also what happens when
// the session process dies. Commands the session or the CLI run on the
// desktop go through `helper run`, which keeps them in process groups
// the display ends at stop, since killing a docker exec client doesn't
// reach the process it started.
//
// The subcommands:
//
//	container --grace D           the container's first process (reaper)
//	display                       one desktop; DisplayConfig on stdin
//	run --key K --run ID [--tty] [--timeout D] -- ARGV...
//	signal --key K --run ID SIGNAL
//	status                        the displays in use, as JSON (Status)
//	probe                         listen on a loopback port for the host networking check
//	connect --key K               bridge stdio to the display's X socket
//	clip-set --key K              set the clipboard to stdin
//	open --key K --as NAME -- ARGS...    the URL opener shims
package helper

import (
	"path/filepath"
	"regexp"
)

// Paths inside the container. Root and everything under it belong to
// the container's user, mode 0700; BinDir is root's, written by docker
// cp.
const (
	Root        = "/tmp/agent-display"
	DisplaysDir = Root + "/d"
	// LockFile is held while a display registers and while the reaper
	// decides to stop the container.
	LockFile = Root + "/lock"
	// ClosingFile exists once the reaper decided to stop the container;
	// a display that finds it refuses to start (ExitClosing).
	ClosingFile = Root + "/closing"
	// AllocLock is the display number lock (backend.StartOptions.AllocLock).
	AllocLock = Root + "/alloc.lock"
	// BinDir holds the helper binaries the backend copied in, named
	// BinaryName(hash).
	BinDir = "/opt/agent-display"
)

// BinaryName is the file name of the helper whose content hash is hash.
func BinaryName(hash string) string { return "agent-display-" + hash }

// Files in a display's directory.
const (
	// liveFile is flocked by the display process for its whole life.
	liveFile     = "live"
	runsDir      = "runs"
	shimsDir     = "shims"
	passwordFile = "vncpasswd"
	openFile     = "open.json"
)

// Exit statuses of `helper display` besides 0.
const (
	// ExitDied: the X server died (the session exits 5).
	ExitDied = 5
	// ExitClosing: the container is stopping; start a new one.
	ExitClosing = 75
)

// EnvRunKey marks every process started through `helper run` and its
// descendants with the display's key, so stop finds the ones that left
// their process group.
const EnvRunKey = "AGENT_DISPLAY_CONTAINER_DISPLAY"

var keyRE = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// ValidKey reports whether k is a display key: lowercase hex.
func ValidKey(k string) bool { return keyRE.MatchString(k) }

var runRE = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// ValidRunID reports whether id names a run: lowercase hex.
func ValidRunID(id string) bool { return runRE.MatchString(id) }

// DisplayDir is the directory of the display with key k.
func DisplayDir(k string) string { return filepath.Join(DisplaysDir, k) }

// ShimDir is the display's URL opener shim directory.
func ShimDir(k string) string { return filepath.Join(DisplayDir(k), shimsDir) }

// XAuthority is the display's cookie file.
func XAuthority(k string) string { return filepath.Join(DisplayDir(k), "Xauthority") }

// Bus is the display's private D-Bus socket.
func Bus(k string) string { return filepath.Join(DisplayDir(k), "bus") }

// DisplayConfig is the first line the session writes to `helper display`.
// The password and the environment travel here, not in the command line,
// so no process listing shows them.
type DisplayConfig struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// DisplayBase is the first display number tried.
	DisplayBase int `json:"display_base"`
	// VNCPortBase and CDPPortBase: display N serves VNC on
	// VNCPortBase+N and reserves CDPPortBase+N for the browser.
	VNCPortBase int `json:"vnc_port_base"`
	CDPPortBase int `json:"cdp_port_base"`
	// Busy are display numbers whose ports are taken on the host, which
	// the container may not see (Docker Desktop's VM).
	Busy []int `json:"busy,omitempty"`
	Bus  bool  `json:"bus"`
	// Password is the VNC password, at most 8 bytes.
	Password string `json:"password"`
	// Profile is the browser profile links open in while no managed
	// browser runs.
	Profile string `json:"profile"`
	// Env is the environment openbox and the bus start with.
	Env []string `json:"env"`
}

// Request is one line from the session after the DisplayConfig.
type Request struct {
	ID int    `json:"id"`
	Op string `json:"op"`
	// Browser is the browser op's options.
	Browser *BrowserRequest `json:"browser,omitempty"`
}

// Request ops.
const (
	OpSize        = "size"
	OpBrowser     = "browser"
	OpBrowserStop = "browser_stop"
	OpStop        = "stop"
)

// BrowserRequest starts the managed browser (backend.BrowserOptions).
type BrowserRequest struct {
	Profile string   `json:"profile"`
	Fresh   bool     `json:"fresh,omitempty"`
	URL     string   `json:"url,omitempty"`
	Flags   []string `json:"flags,omitempty"`
	Port    int      `json:"port"`
	Token   string   `json:"token"`
	Env     []string `json:"env"`
}

// Message is one line from `helper display`: a reply (ID set) or an
// event (Event set).
type Message struct {
	ID    int    `json:"id,omitempty"`
	Event string `json:"event,omitempty"`
	Error string `json:"error,omitempty"`

	Ready   *Ready    `json:"ready,omitempty"`
	Width   int       `json:"width,omitempty"`
	Height  int       `json:"height,omitempty"`
	Browser *Endpoint `json:"browser,omitempty"`
}

// Events.
const (
	// EventReady carries Ready once the desktop is up.
	EventReady = "ready"
	// EventDied says the desktop ended on its own; Error says why.
	EventDied = "died"
)

// Ready describes the running display.
type Ready struct {
	Display string `json:"display"`
	Number  int    `json:"number"`
	VNCPort int    `json:"vnc_port"`
	CDPPort int    `json:"cdp_port"`
	// Cookie is the X cookie in hex, for the host's copy of Xauthority.
	Cookie string `json:"cookie"`
	// Bus is the private bus socket, "" without one.
	Bus string `json:"bus,omitempty"`
}

// Endpoint is where the managed browser's CDP proxy answers.
type Endpoint struct {
	URL  string `json:"url"`
	HTTP string `json:"http"`
	Port int    `json:"port"`
}

// Status is `helper status`'s output.
type Status struct {
	// Displays counts the display processes alive.
	Displays int  `json:"displays"`
	Closing  bool `json:"closing"`
}
