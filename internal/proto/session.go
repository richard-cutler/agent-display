package proto

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"
)

// SessionSchema is SessionInfo.Schema for this version of the format.
const SessionSchema = 1

// MaxSessionJSON bounds session.json; readers refuse larger files.
const MaxSessionJSON = 64 << 10

// Session states (SessionInfo.State).
const (
	// StateStarting: session.json written, ready line not printed yet.
	StateStarting = "starting"
	// StateReady: the desktop is up and the ready line was printed.
	StateReady = "ready"
	// StateStopping: shutdown has begun.
	StateStopping = "stopping"
)

// BackendX11 is SessionInfo.Backend for the native X11 backend.
const BackendX11 = "x11"

// BackendDocker is SessionInfo.Backend for the Docker backend, whose X
// servers run in a shared container.
const BackendDocker = "docker"

// Identity names one process for its whole life: a pid plus its start
// time, so a reused pid never matches. On Linux Start is field 22 of
// /proc/<pid>/stat, in clock ticks since boot; on macOS it is the
// process start time from sysctl kern.proc, in microseconds since the
// Unix epoch.
type Identity struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
}

// Owner is the process a session belongs to.
type Owner struct {
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
	// Exe is the owner's executable, the target of /proc/<pid>/exe, or
	// argv[0] when that link can't be read.
	Exe string `json:"exe"`
	// Cmdline is the owner's argv at the time the session started.
	Cmdline []string `json:"cmdline,omitempty"`
}

// ID returns the owner's identity.
func (o Owner) ID() Identity { return Identity{PID: o.PID, Start: o.Start} }

// CoOwner is an agent sharing a session through `agent-display attach`:
// the nearest ancestor of an attach process that is neither a command
// shell nor a wrapper, found with the rules the session uses for its
// owner.
type CoOwner struct {
	Owner
	// Attaches is how many attach processes from this agent are running.
	// Each keeps the session up; the agent counts once for the lookup.
	Attaches int `json:"attaches"`
}

// SessionInfo is the content of sessions/<name>/session.json, written
// atomically (temp file and rename) by the session whenever a field
// changes. `list`, the process-tree lookup and the dashboard's startup
// scan read it. A session is live when its PID is running with start
// time Start.
type SessionInfo struct {
	Schema int    `json:"schema"`
	Name   string `json:"name"`
	// PID and Start identify the `agent-display session` process.
	PID   int    `json:"pid"`
	Start uint64 `json:"start"`
	Owner Owner  `json:"owner"`
	// OwnerExited is set once the owner has exited while attach
	// processes keep the session up.
	OwnerExited bool `json:"owner_exited,omitempty"`
	// CoOwners are the agents above the session's attach processes, one
	// entry per agent, in the order they first attached. The owner is
	// never one of them. The process-tree lookup matches them as it
	// matches Owner. Absent in files written before attach existed.
	CoOwners []CoOwner `json:"co_owners,omitempty"`
	// Cwd is the session process's working directory at start, absolute.
	Cwd string `json:"cwd"`
	// Backend is BackendX11 or BackendDocker; files written before the
	// Docker backend existed may say nothing, which means BackendX11.
	Backend string `json:"backend"`
	// Display is the X display name, ":<n>".
	Display string `json:"display"`
	// Width and Height are the desktop's current size. The session keeps
	// them current when a viewer resizes the desktop.
	Width  int    `json:"width"`
	Height int    `json:"height"`
	State  string `json:"state"`
	// Bus is true when the session runs a private D-Bus daemon at
	// paths.Bus(name).
	Bus       bool      `json:"bus"`
	StartedAt time.Time `json:"started_at"`
	// Version is the agent-display version of the session process.
	Version string `json:"version"`
	// BootID is /proc/sys/kernel/random/boot_id when the session
	// started, and PIDNS the target of /proc/self/ns/pid ("pid:[N]").
	// PID and Start mean nothing in another boot or pid namespace; see
	// Foreign. Empty in files written before they existed.
	BootID string `json:"boot_id,omitempty"`
	PIDNS  string `json:"pid_ns,omitempty"`
	// Docker says how to reach the desktop's container; set only for
	// Backend BackendDocker.
	Docker *DockerInfo `json:"docker,omitempty"`
	// Ask is the open ask, nil when there is none (see ask.go). While
	// it is set, input commands are refused as while a person is
	// active.
	Ask *Ask `json:"ask,omitempty"`
}

// DockerInfo is what the CLI needs to run a command on a Docker
// session's desktop with docker exec (package launch). Paths are inside
// the container.
type DockerInfo struct {
	// Container is the container's name.
	Container string `json:"container"`
	// User is "<uid>:<gid>", the user every command runs as.
	User string `json:"user"`
	// Helper is the agent-display binary inside the container that runs
	// commands in process groups the display tracks.
	Helper string `json:"helper"`
	// Key names the display to the helper; it changes with every session.
	Key string `json:"key"`
	// XAuthority, Bus and Shims are the display's cookie file, its
	// private D-Bus socket ("" without one) and its URL opener shims.
	XAuthority string `json:"xauthority"`
	Bus        string `json:"bus,omitempty"`
	Shims      string `json:"shims,omitempty"`
	// Path is the container's PATH, under the shims.
	Path string `json:"path"`
	// Mounts are the host directories mounted at the same path; a
	// command's working directory must be inside one.
	Mounts []string `json:"mounts"`
	// VNCPort is the desktop's RFB port on 127.0.0.1 (VncAuth), and
	// CDPPort the port reserved for the managed browser's CDP proxy.
	VNCPort int `json:"vnc_port"`
	CDPPort int `json:"cdp_port"`
}

// EnvPacked names the variables, EnvPacked0, EnvPacked1 and so on, that
// carry the variables of a command on a Docker desktop that docker's
// --env-file can't (package launch): their NUL-separated NAME=VALUE
// entries, base64-encoded and split. `helper run` sets those variables
// and removes these.
const EnvPacked = "AGENT_DISPLAY_PACKED_ENV_"

// ID returns the session process's identity.
func (s SessionInfo) ID() Identity { return Identity{PID: s.PID, Start: s.Start} }

// Size formats the desktop size as WxH.
func (s SessionInfo) Size() string { return strconv.Itoa(s.Width) + "x" + strconv.Itoa(s.Height) }

// ParseSessionInfo decodes session.json. Unknown fields are allowed, so a
// newer session's file still reads.
func ParseSessionInfo(b []byte) (SessionInfo, error) {
	var s SessionInfo
	if err := json.Unmarshal(b, &s); err != nil {
		return SessionInfo{}, fmt.Errorf("session.json: %w", err)
	}
	if !ValidName(s.Name) || s.PID <= 0 {
		return SessionInfo{}, fmt.Errorf("session.json: bad name %q or pid %d", s.Name, s.PID)
	}
	return s, nil
}

// MaxStoredArgv bounds the bytes of an argv the session stores in
// session.json (the owner's command line) or reports for a run, so that
// session.json stays far below MaxSessionJSON whatever the command line.
const MaxStoredArgv = 4 << 10

// TruncatedMark ends the last element of an argv CapArgv shortened.
const TruncatedMark = "...[truncated]"

// CapArgv returns argv if its elements total at most max bytes, else a
// copy cut to about max bytes: whole elements first, then part of the
// element that crosses the limit (on a UTF-8 boundary) ending in
// TruncatedMark. Elements after it are dropped.
func CapArgv(argv []string, max int) []string {
	total := 0
	for _, a := range argv {
		total += len(a)
	}
	if total <= max {
		return argv
	}
	var out []string
	left := max
	for _, a := range argv {
		if len(a) <= left {
			out = append(out, a)
			left -= len(a)
			continue
		}
		cut := left
		for cut > 0 && !utf8.RuneStart(a[cut]) {
			cut--
		}
		out = append(out, a[:cut]+TruncatedMark)
		break
	}
	return out
}

// MaxRuns is how many runs a session remembers and reports (the newest).
const MaxRuns = 50

// RunInfo is one program started through `run`, foreground or detached.
type RunInfo struct {
	// ID counts from 1 per session. It is not the n of the log file
	// (paths.RunLog); Log names that file.
	ID       int      `json:"id"`
	Argv     []string `json:"argv"`
	Cwd      string   `json:"cwd,omitempty"`
	PID      int      `json:"pid"`
	Detached bool     `json:"detached"`
	// Log is the detached program's log file; empty for foreground runs.
	Log       string    `json:"log,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// EndedAt is nil while the program runs.
	EndedAt *time.Time `json:"ended_at,omitempty"`
	// ExitCode is set for a detached program that exited normally.
	// Foreground programs are not the session's children, so their exit
	// status is unknown and ExitCode stays nil.
	ExitCode *int `json:"exit_code,omitempty"`
	// Signal is the signal name ("SIGTERM") for a detached program killed
	// by a signal.
	Signal string `json:"signal,omitempty"`
}

// Ready is the ready line `session` prints once to stdout. With --json
// it is printed as this object on one line.
type Ready struct {
	Name    string `json:"name"`
	Display string `json:"display"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	// DashboardURL is the viewer deep link, empty when the dashboard is
	// unavailable.
	DashboardURL string `json:"dashboard_url"`
	// DashboardError says why the dashboard is unavailable.
	DashboardError string `json:"dashboard_error,omitempty"`
	PID            int    `json:"pid"`
}

// Line formats the plain ready line, without a newline:
//
//	agent-display: session "demo" ready on :101 (1600x900); dashboard http://127.0.0.1:7390/#/s/demo
//	agent-display: session "demo" ready on :101 (1600x900); dashboard unavailable (<reason>)
func (r Ready) Line() string {
	s := fmt.Sprintf("agent-display: session %q ready on %s (%dx%d); dashboard ", r.Name, r.Display, r.Width, r.Height)
	if r.DashboardURL == "" {
		reason := r.DashboardError
		if reason == "" {
			reason = "unknown error"
		}
		return s + "unavailable (" + reason + ")"
	}
	return s + r.DashboardURL
}

// JSON formats the --json ready line, without a newline.
func (r Ready) JSON() string {
	b, _ := json.Marshal(r)
	return string(b)
}

// DashboardBase returns the dashboard's base URL for a listen address:
// "http://<host>:<port>/". A wildcard host (empty, 0.0.0.0, ::) becomes
// 127.0.0.1, since the URL is for a browser on this machine.
func DashboardBase(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return "", err
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/", nil
}

// DashboardURL returns the deep link for a session's viewer, or for the
// grid when name is "". The route is in the fragment (#/s/<name>); a
// token, when given, is added to the fragment as a query (#/s/<name>?token=T,
// or #/?token=T for the grid), so it never reaches a server log. The
// frontend exchanges it for a cookie and removes it from the address bar
// (web/src/api.ts, parseHash).
func DashboardURL(listen, name, token string) (string, error) {
	base, err := DashboardBase(listen)
	if err != nil {
		return "", err
	}
	route := "#/"
	if name != "" {
		route = "#/s/" + name
	}
	if token != "" {
		route += "?token=" + url.QueryEscape(token)
	}
	return base + route, nil
}
