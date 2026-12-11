package cdp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// DefaultMaxClients is how many WebSocket clients share the pipe
	// when Options.MaxClients is 0.
	DefaultMaxClients = 8
	// clientQueue is how many messages wait for a slow client before it
	// is disconnected, so that it can't hold up the browser for others.
	clientQueue = 4096
	// versionTimeout bounds Browser.getVersion when attaching.
	versionTimeout = 30 * time.Second
	// writeTimeout bounds writing one message to a client.
	writeTimeout = 30 * time.Second
	// headerTimeout bounds reading a request's headers.
	headerTimeout = 10 * time.Second
	// protocolVersion is what /json/version reports, as Chromium does.
	protocolVersion = "1.3"
)

// attachTimeout bounds getting a client its session, and listing
// targets for /json/list. A variable for tests.
var attachTimeout = 10 * time.Second

// errSessionNotFound is Chromium's own error for an unknown session,
// which a client gets for a session it didn't attach.
const errSessionNotFound = `{"code":-32001,"message":"Session with given id not found."}`

// Options configure a Proxy.
type Options struct {
	// Token is the path prefix, 32 lowercase hex digits; "" makes a
	// random one.
	Token string
	// MaxClients limits concurrent WebSocket clients; 0 means
	// DefaultMaxClients.
	MaxClients int
	// Log gets warnings and debug messages; nil discards them.
	Log *slog.Logger
}

// Proxy serves one browser's CDP pipe to several WebSocket clients. A
// browser is attached with Attach; when it exits, its clients are
// closed and another browser can be attached. The zero value is not
// usable; call NewProxy.
type Proxy struct {
	token      string
	maxClients int
	log        *slog.Logger

	mu       sync.Mutex
	pipe     *Attachment // nil when no browser is attached
	clients  map[*client]struct{}
	calls    map[int64]*call    // proxy id to the call it stands for
	sessions map[string]*client // session id to the client that owns it
	nextID   int64
	servers  map[*http.Server]struct{}
	closed   bool
}

// call is a command in flight on the pipe.
type call struct {
	client *client         // nil for the proxy's own commands
	id     json.RawMessage // the client's id, restored on the reply
	method string
	reply  chan []byte // the proxy's own commands
}

// client is one WebSocket connection.
type client struct {
	root   string // the session its unscoped commands go on
	queue  chan []byte
	closed chan struct{}
	once   sync.Once
	code   websocket.StatusCode
	reason string
}

func newClient() *client {
	return &client{queue: make(chan []byte, clientQueue), closed: make(chan struct{})}
}

// close makes the client's writer close the WebSocket with code and
// reason. Only the first call counts.
func (c *client) close(code websocket.StatusCode, reason string) {
	c.once.Do(func() {
		c.code, c.reason = code, reason
		close(c.closed)
	})
}

// NewToken returns 16 random bytes in hex.
func NewToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails on Linux or darwin
	return hex.EncodeToString(b)
}

func validToken(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f') {
			return false
		}
	}
	return true
}

// NewProxy makes a proxy with no browser attached.
func NewProxy(o Options) (*Proxy, error) {
	token := o.Token
	if token == "" {
		token = NewToken()
	} else if !validToken(token) {
		return nil, errors.New("a CDP token must be 32 lowercase hex digits")
	}
	if o.MaxClients < 0 {
		return nil, errors.New("the CDP client limit must not be negative")
	}
	maxClients := o.MaxClients
	if maxClients == 0 {
		maxClients = DefaultMaxClients
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Proxy{
		token:      token,
		maxClients: maxClients,
		log:        log,
		clients:    make(map[*client]struct{}),
		calls:      make(map[int64]*call),
		sessions:   make(map[string]*client),
		servers:    make(map[*http.Server]struct{}),
	}, nil
}

// Token returns the proxy's path token. It is a secret: keep it out of
// terminals and logs.
func (p *Proxy) Token() string { return p.token }

// Attachment is a browser attached to a Proxy.
type Attachment struct {
	r       io.ReadCloser
	wc      io.WriteCloser
	w       *pipeWriter
	version string // set before ready
	ready   bool   // guarded by p.mu
	done    chan struct{}
	err     error
	once    sync.Once
}

// Done is closed when the browser's pipe ends, normally because the
// browser exited, or after Detach.
func (a *Attachment) Done() <-chan struct{} { return a.done }

// Err returns why the pipe ended once Done is closed: nil for a clean
// end, else the read error.
func (a *Attachment) Err() error {
	<-a.done
	return a.err
}

// Browser returns the product name from Browser.getVersion, such as
// "Chrome/131.0.6778.85".
func (a *Attachment) Browser() string { return a.version }

// Detach closes the pipe ends, which closes the clients and ends the
// attachment. It does not stop the browser process.
func (a *Attachment) Detach() {
	a.closeFiles()
}

func (a *Attachment) closeFiles() {
	a.once.Do(func() {
		a.wc.Close()
		a.r.Close()
	})
}

// Attach serves the browser whose messages are read from r and to whose
// commands are written to w: a Browser's Pipe. It asks the browser for
// its version first, and fails, closing r and w, if the browser doesn't
// answer within 30 seconds or ctx. Only one browser is attached at a
// time: while one is, Attach fails and leaves r and w open.
func (p *Proxy) Attach(ctx context.Context, r io.ReadCloser, w io.WriteCloser) (*Attachment, error) {
	a := &Attachment{r: r, wc: w, w: &pipeWriter{w: w}, done: make(chan struct{})}
	p.mu.Lock()
	switch {
	case p.closed:
		p.mu.Unlock()
		r.Close()
		w.Close()
		return nil, errors.New("the CDP proxy is closed")
	case p.pipe != nil:
		p.mu.Unlock()
		return nil, errors.New("a browser is already attached to this CDP endpoint; use its endpoint")
	}
	p.pipe = a
	p.mu.Unlock()
	go p.readPipe(a)

	vctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	res, err := p.call(vctx, a, "Browser.getVersion", nil)
	if err != nil {
		a.closeFiles()
		<-a.done
		return nil, fmt.Errorf("the browser did not answer Browser.getVersion: %w", err)
	}
	var v struct {
		Product string `json:"product"`
	}
	_ = json.Unmarshal(res, &v)
	a.version = v.Product
	p.mu.Lock()
	a.ready = p.pipe == a
	p.mu.Unlock()
	return a, nil
}

// readPipe routes the browser's messages until its pipe ends, then
// detaches it.
func (p *Proxy) readPipe(a *Attachment) {
	pr := newPipeReader(a.r)
	for {
		msg, err := pr.next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			} else if !errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) {
				p.log.Warn("reading the browser's CDP pipe", "err", err)
			}
			p.detach(a, err)
			return
		}
		p.route(a, msg)
	}
}

// detach forgets a browser whose pipe ended and closes its clients.
func (p *Proxy) detach(a *Attachment, err error) {
	p.mu.Lock()
	var clients []*client
	if p.pipe == a {
		p.pipe = nil
		for c := range p.clients {
			clients = append(clients, c)
		}
		clear(p.clients)
		clear(p.sessions)
		clear(p.calls)
	}
	p.mu.Unlock()
	for _, c := range clients {
		c.close(websocket.StatusGoingAway, "the browser exited")
	}
	a.err = err
	a.closeFiles()
	close(a.done)
}

// envelope is the part of a browser message the proxy routes by.
type envelope struct {
	ID        json.RawMessage `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
}

type sessionParam struct {
	SessionID string `json:"sessionId"`
}

// route delivers one message from the browser: a reply to whoever sent
// the command, an event to the owner of its session.
func (p *Proxy) route(a *Attachment, msg []byte) {
	var env envelope
	if err := json.Unmarshal(msg, &env); err != nil {
		p.log.Warn("the browser sent a CDP message that is not a JSON object", "err", err)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pipe != a {
		return
	}
	if env.ID != nil {
		p.routeReply(env, msg)
		return
	}
	switch env.Method {
	case "Target.attachedToTarget":
		// A session attached through one of a client's sessions is that
		// client's.
		var ps sessionParam
		_ = json.Unmarshal(env.Params, &ps)
		if owner := p.sessions[env.SessionID]; owner != nil && ps.SessionID != "" {
			p.sessions[ps.SessionID] = owner
		}
	case "Target.detachedFromTarget":
		var ps sessionParam
		_ = json.Unmarshal(env.Params, &ps)
		if owner := p.sessions[ps.SessionID]; owner != nil {
			if ps.SessionID == owner.root {
				// A page client's target closed.
				owner.close(websocket.StatusGoingAway, "the target was detached")
				p.removeLocked(owner)
			} else {
				delete(p.sessions, ps.SessionID)
			}
		}
	}
	if env.SessionID == "" {
		// Events on the pipe's own browser connection follow the proxy's
		// commands, not a client's.
		return
	}
	owner := p.sessions[env.SessionID]
	if owner == nil {
		return
	}
	out := msg
	if env.SessionID == owner.root {
		out = rewrite(msg, nil, true)
	}
	p.deliverLocked(owner, out)
}

func (p *Proxy) routeReply(env envelope, msg []byte) {
	id, err := strconv.ParseInt(string(env.ID), 10, 64)
	if err != nil {
		return
	}
	c, ok := p.calls[id]
	if !ok {
		return
	}
	delete(p.calls, id)
	if c.client == nil {
		if c.reply != nil {
			c.reply <- msg
		}
		return
	}
	owner := c.client
	if c.method == "Target.attachToTarget" || c.method == "Target.attachToBrowserTarget" {
		var r sessionParam
		_ = json.Unmarshal(env.Result, &r)
		if r.SessionID != "" && p.sessions[r.SessionID] == nil {
			p.sessions[r.SessionID] = owner
		}
	}
	p.deliverLocked(owner, rewrite(msg, c.id, env.SessionID != "" && env.SessionID == owner.root))
}

// rewrite returns msg with its id replaced by id, when id isn't nil,
// and without its sessionId when stripSession is true.
func rewrite(msg []byte, id json.RawMessage, stripSession bool) []byte {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(msg, &m); err != nil {
		return msg
	}
	if id != nil {
		m["id"] = id
	}
	if stripSession {
		delete(m, "sessionId")
	}
	return marshal(m)
}

// marshal encodes v without escaping <, > and &, so messages keep their
// bytes where the proxy doesn't change them.
func marshal(v any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(err) // only maps of raw messages and plain values are encoded
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// deliverLocked queues msg for c, or disconnects c if its queue is full.
func (p *Proxy) deliverLocked(c *client, msg []byte) {
	if _, ok := p.clients[c]; !ok {
		return
	}
	select {
	case c.queue <- msg:
	default:
		p.log.Warn("CDP client fell behind; disconnecting it")
		c.close(websocket.StatusPolicyViolation, "the client fell behind")
		p.removeLocked(c)
	}
}

// removeLocked forgets c, its pending calls and its sessions, and
// detaches its sessions in the browser, children first.
func (p *Proxy) removeLocked(c *client) {
	if _, ok := p.clients[c]; !ok {
		return
	}
	delete(p.clients, c)
	for id, cl := range p.calls {
		if cl.client == c {
			delete(p.calls, id)
		}
	}
	var msgs [][]byte
	detach := func(sid string) {
		p.nextID++
		msgs = append(msgs, marshal(map[string]any{"id": p.nextID, "method": "Target.detachFromTarget",
			"params": map[string]string{"sessionId": sid}}))
	}
	for sid, owner := range p.sessions {
		if owner == c {
			delete(p.sessions, sid)
			if sid != c.root {
				detach(sid)
			}
		}
	}
	if c.root != "" {
		detach(c.root)
	}
	if a := p.pipe; a != nil && len(msgs) > 0 {
		// Not under p.mu: a write to the pipe can wait on the browser.
		go func() {
			for _, m := range msgs {
				if a.w.send(m) != nil {
					return
				}
			}
		}()
	}
}

func (p *Proxy) dropClient(c *client) {
	p.mu.Lock()
	p.removeLocked(c)
	p.mu.Unlock()
}

// callError is an error reply from the browser.
type callError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *callError) Error() string { return e.Message }

// call sends one of the proxy's own commands on the pipe's browser
// connection and returns the reply's result.
func (p *Proxy) call(ctx context.Context, a *Attachment, method string, params any) (json.RawMessage, error) {
	ch := make(chan []byte, 1)
	p.mu.Lock()
	if p.pipe != a {
		p.mu.Unlock()
		return nil, errors.New("the browser exited")
	}
	p.nextID++
	id := p.nextID
	p.calls[id] = &call{method: method, reply: ch}
	p.mu.Unlock()
	forget := func() {
		p.mu.Lock()
		delete(p.calls, id)
		p.mu.Unlock()
	}
	m := map[string]any{"id": id, "method": method}
	if params != nil {
		m["params"] = params
	}
	if err := a.w.send(marshal(m)); err != nil {
		forget()
		return nil, err
	}
	select {
	case msg := <-ch:
		var r struct {
			Result json.RawMessage `json:"result"`
			Error  *callError      `json:"error"`
		}
		if err := json.Unmarshal(msg, &r); err != nil {
			return nil, err
		}
		if r.Error != nil {
			return nil, r.Error
		}
		return r.Result, nil
	case <-a.done:
		return nil, errors.New("the browser exited")
	case <-ctx.Done():
		forget()
		return nil, ctx.Err()
	}
}

// forward sends one client message to the browser. It returns a reason
// to close the client for a protocol violation, else "".
func (p *Proxy) forward(c *client, data []byte) string {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil || m == nil {
		return "a CDP message must be a JSON object"
	}
	rawID := m["id"]
	if _, err := strconv.ParseInt(string(rawID), 10, 64); err != nil {
		return "a CDP command needs an integer id"
	}
	var method string
	if json.Unmarshal(m["method"], &method) != nil || method == "" {
		return "a CDP command needs a method"
	}
	var sid string
	if raw, ok := m["sessionId"]; ok && json.Unmarshal(raw, &sid) != nil {
		return "sessionId must be a string"
	}
	var paramSID string
	if method == "Target.detachFromTarget" || method == "Target.sendMessageToTarget" {
		if raw, ok := m["params"]; ok {
			var ps sessionParam
			if json.Unmarshal(raw, &ps) != nil {
				return "params must be an object with a string sessionId"
			}
			paramSID = ps.SessionID
		}
	}

	p.mu.Lock()
	a := p.pipe
	if _, ok := p.clients[c]; !ok || a == nil {
		p.mu.Unlock()
		return ""
	}
	if sid == "" {
		sid = c.root
	}
	if p.sessions[sid] != c || paramSID != "" && p.sessions[paramSID] != c {
		p.deliverLocked(c, []byte(`{"id":`+string(rawID)+`,"error":`+errSessionNotFound+`}`))
		p.mu.Unlock()
		return ""
	}
	p.nextID++
	id := p.nextID
	p.calls[id] = &call{client: c, id: rawID, method: method}
	m["id"] = json.RawMessage(strconv.FormatInt(id, 10))
	m["sessionId"] = json.RawMessage(strconv.Quote(sid))
	out := marshal(m)
	p.mu.Unlock()
	if err := a.w.send(out); err != nil {
		p.log.Debug("writing to the browser's CDP pipe", "err", err)
	}
	return ""
}

// Status is a snapshot of the proxy.
type Status struct {
	// Attached is whether a browser is attached and answered.
	Attached bool
	// Browser is its product name, such as "Chrome/131.0.6778.85".
	Browser string
	// Clients is the number of connected WebSocket clients.
	Clients int
}

// Status reports whether a browser is attached and how many clients
// are connected.
func (p *Proxy) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.ready()
	if a == nil {
		return Status{}
	}
	return Status{Attached: true, Browser: a.version, Clients: len(p.clients)}
}

// ready returns the attached browser once it has answered, else nil.
// The caller holds p.mu.
func (p *Proxy) ready() *Attachment {
	if p.pipe == nil || !p.pipe.ready {
		return nil
	}
	return p.pipe
}

// Serve serves the proxy's endpoints on l until Close. It returns nil
// after Close.
func (p *Proxy) Serve(l net.Listener) error {
	srv := &http.Server{Handler: p, ReadHeaderTimeout: headerTimeout,
		ErrorLog: slog.NewLogLogger(p.log.Handler(), slog.LevelDebug)}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		l.Close()
		return errors.New("the CDP proxy is closed")
	}
	p.servers[srv] = struct{}{}
	p.mu.Unlock()
	err := srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Close stops serving, closes every client and detaches the browser.
// The browser process is not stopped.
func (p *Proxy) Close() error {
	p.mu.Lock()
	p.closed = true
	servers := p.servers
	p.servers = nil
	a := p.pipe
	var clients []*client
	for c := range p.clients {
		clients = append(clients, c)
	}
	p.mu.Unlock()
	for srv := range servers {
		srv.Close()
	}
	for _, c := range clients {
		c.close(websocket.StatusGoingAway, "the CDP endpoint is shutting down")
	}
	if a != nil {
		a.closeFiles()
		<-a.done
	}
	return nil
}

// ServeHTTP serves the endpoints listed in the package comment.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(r.Header.Values("Origin")) > 0 {
		http.Error(w, "requests with an Origin header are refused", http.StatusForbidden)
		return
	}
	rest, ok := p.stripToken(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch {
	case rest == "json/version" || rest == "json/version/":
		p.serveVersion(w, r)
	case rest == "json/list" || rest == "json/list/" || rest == "json" || rest == "json/":
		p.serveList(w, r)
	case rest == "devtools/browser":
		p.serveWS(w, r, "")
	case strings.HasPrefix(rest, "devtools/page/") && validTargetID(rest[len("devtools/page/"):]):
		p.serveWS(w, r, rest[len("devtools/page/"):])
	default:
		http.NotFound(w, r)
	}
}

// stripToken returns the path after "/<token>/".
func (p *Proxy) stripToken(path string) (string, bool) {
	tok, rest, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok || !strings.HasPrefix(path, "/") || subtle.ConstantTimeCompare([]byte(tok), []byte(p.token)) != 1 {
		return "", false
	}
	return rest, true
}

// validTargetID accepts Chromium's target ids (32 hex digits) and
// anything else made of letters, digits and dashes.
func validTargetID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !('0' <= r && r <= '9' || 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || r == '-') {
			return false
		}
	}
	return true
}

const noBrowser = "no browser is attached to this CDP endpoint"

// host is the address that URLs in replies point at: the listener's
// address for TCP, so the URL names the endpoint the client reached,
// else the request's Host (a Unix socket client chooses its own).
func host(r *http.Request) string {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && !a.IP.IsUnspecified() {
		return a.String()
	}
	h := r.Host
	if h == "" || strings.ContainsAny(h, "/\\ ") {
		return "localhost"
	}
	return h
}

func (p *Proxy) serveVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p.mu.Lock()
	a := p.ready()
	p.mu.Unlock()
	if a == nil {
		http.Error(w, noBrowser, http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]string{
		"Browser":              a.version,
		"Protocol-Version":     protocolVersion,
		"webSocketDebuggerUrl": "ws://" + host(r) + "/" + p.token + "/devtools/browser",
	})
}

func (p *Proxy) serveList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p.mu.Lock()
	a := p.ready()
	p.mu.Unlock()
	if a == nil {
		http.Error(w, noBrowser, http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), attachTimeout)
	defer cancel()
	res, err := p.call(ctx, a, "Target.getTargets", nil)
	if err != nil {
		http.Error(w, "the browser did not list its targets: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	var targets struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(res, &targets); err != nil {
		http.Error(w, "the browser's target list is malformed", http.StatusBadGateway)
		return
	}
	base := "ws://" + host(r) + "/" + p.token + "/devtools/page/"
	list := []map[string]string{}
	for _, t := range targets.TargetInfos {
		if !validTargetID(t.TargetID) {
			continue
		}
		list = append(list, map[string]string{"description": "", "id": t.TargetID, "title": t.Title,
			"type": t.Type, "url": t.URL, "webSocketDebuggerUrl": base + t.TargetID})
	}
	writeJSON(w, list)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(marshal(v))
}

// serveWS gives a client its session and relays its messages.
// targetID is "" for the browser endpoint.
func (p *Proxy) serveWS(w http.ResponseWriter, r *http.Request, targetID string) {
	// Checked before a session is opened for a request that can't use it.
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "this endpoint needs a WebSocket upgrade", http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	a := p.ready()
	switch {
	case a == nil:
		p.mu.Unlock()
		http.Error(w, noBrowser, http.StatusServiceUnavailable)
		return
	case len(p.clients) >= p.maxClients:
		p.mu.Unlock()
		http.Error(w, fmt.Sprintf("at most %d CDP clients at once", p.maxClients), http.StatusConflict)
		return
	}
	c := newClient()
	p.clients[c] = struct{}{}
	p.mu.Unlock()
	defer p.dropClient(c)

	ctx, cancel := context.WithTimeout(r.Context(), attachTimeout)
	var res json.RawMessage
	var err error
	if targetID == "" {
		res, err = p.call(ctx, a, "Target.attachToBrowserTarget", nil)
	} else {
		res, err = p.call(ctx, a, "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true})
	}
	cancel()
	var s sessionParam
	if err == nil {
		_ = json.Unmarshal(res, &s)
	}
	if _, isReply := errors.AsType[*callError](err); isReply && targetID != "" {
		http.Error(w, "no target "+targetID+": "+err.Error(), http.StatusNotFound)
		return
	}
	if err != nil || s.SessionID == "" {
		msg := "the browser did not give a session"
		if err != nil {
			msg += ": " + err.Error()
		}
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	p.mu.Lock()
	if _, ok := p.clients[c]; !ok || p.pipe != a {
		p.mu.Unlock()
		http.Error(w, "the browser exited", http.StatusServiceUnavailable)
		return
	}
	c.root = s.SessionID
	p.sessions[s.SessionID] = c
	p.mu.Unlock()

	// The Origin check is done in ServeHTTP: every Origin is refused.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	ws.SetReadLimit(int64(maxMessage))
	p.log.Debug("CDP client connected", "target", targetID)
	writerDone := make(chan struct{})
	go p.writeWS(ws, c, writerDone)
	for {
		_, data, err := ws.Read(context.Background())
		if err != nil {
			c.close(websocket.StatusNormalClosure, "")
			break
		}
		if reason := p.forward(c, data); reason != "" {
			c.close(websocket.StatusProtocolError, reason)
			break
		}
	}
	<-writerDone
	p.log.Debug("CDP client disconnected", "target", targetID, "reason", c.reason)
}

// writeWS sends c's queued messages until c is closed, then closes the
// WebSocket with c's code and reason.
func (p *Proxy) writeWS(ws *websocket.Conn, c *client, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case msg := <-c.queue:
			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			err := ws.Write(ctx, websocket.MessageText, msg)
			cancel()
			if err != nil {
				c.close(websocket.StatusGoingAway, "")
				ws.CloseNow()
				return
			}
		case <-c.closed:
			_ = ws.Close(c.code, c.reason)
			return
		}
	}
}
