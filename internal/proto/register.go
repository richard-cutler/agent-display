package proto

import "time"

// The registration connection: a session dials dashboard.sock, sends a
// "register" message and keeps the connection open for its whole life;
// the open connection is the registration. Both directions are JSON
// lines of RegMsg.
//
// Unlike the control socket, both ends ignore unknown fields and unknown
// message types, because a session and a dashboard spawned from a
// different binary version may meet.
//
// Session to dashboard:
//
//	register  Session (required), Runs     first message, once per connection
//	update    Session and/or Run           state or size changed; a run started or ended
//	stopping                               shutdown began; the session closes soon after
//	action    Action                       an entry was added to the session's action log
//	pong                                   answer to ping
//
// Dashboard to session:
//
//	input     At                           human input on an interactive viewer, at most once per InputInterval per session
//	viewers   Viewers                      viewer stream count changed (or right after register)
//	stop                                   the stop button; the session shuts down as on SIGTERM
//	ping                                   every PingInterval
//
// Liveness: the dashboard sends ping every PingInterval and drops a
// session that hasn't answered MissedPings of them. The session treats
// MissedPings*PingInterval without any message from the dashboard as a
// dead connection and reconnects (with spawning, as on a failed connect).
const (
	RegRegister = "register"
	RegUpdate   = "update"
	RegStopping = "stopping"
	RegAction   = "action"
	RegPong     = "pong"

	RegInput   = "input"
	RegViewers = "viewers"
	RegStop    = "stop"
	RegPing    = "ping"
)

// Registration timing and limits.
const (
	PingInterval  = 10 * time.Second
	MissedPings   = 3
	InputInterval = time.Second
	// MaxRegLine bounds one registration message.
	MaxRegLine = 1 << 20
	// ReconnectMin and ReconnectMax bound the session's reconnect backoff
	// (1 s doubling to 30 s).
	ReconnectMin = time.Second
	ReconnectMax = 30 * time.Second
	// SpawnWait is how long a session waits for a spawned dashboard's
	// socket, holding spawn.lock.
	SpawnWait = 5 * time.Second
)

// RegMsg is one registration message. Type says which fields are set.
type RegMsg struct {
	Type string `json:"type"`
	// Session is the full session.json content (register, update).
	Session *SessionInfo `json:"session,omitempty"`
	// Runs are the session's recent runs, oldest first, at most MaxRuns
	// (register), so a restarted dashboard has the history.
	Runs []RunInfo `json:"runs,omitempty"`
	// Run is one run that started or ended (update). The dashboard
	// replaces any earlier entry with the same ID.
	Run *RunInfo `json:"run,omitempty"`
	// At is when the human input happened (input).
	At *time.Time `json:"at,omitempty"`
	// Viewers is the current number of viewer streams, view-only ones
	// included (viewers).
	Viewers *int `json:"viewers,omitempty"`
	// Action is the new action log entry (action).
	Action *Action `json:"action,omitempty"`
}
