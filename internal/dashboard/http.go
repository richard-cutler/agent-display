// This file is the HTTP server: the Host, Origin and token checks, the
// JSON API under /api, and the embedded frontend.

package dashboard

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb"
	"github.com/richard-cutler/agent-display/internal/version"
)

// CSP is the Content-Security-Policy of every response: only the
// dashboard's own scripts, styles, images and connections, plus blob:
// images for screenshots. The bridge's encoding filter keeps noVNC off
// data: URLs, which is what lets img-src stay this strict.
// web/e2e/mock/server.ts keeps a copy, which TestCSPMatchesE2EMock
// compares with this one.
const CSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; " +
	"connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Timing that tests shorten.
var (
	// controlTimeout bounds a request to a session's control socket.
	controlTimeout = 5 * time.Second
	// shotSlotWait is how long a screenshot request waits for one of the
	// rfb.MaxConcurrentShots slots before answering 503.
	shotSlotWait = 10 * time.Second
)

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", CSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	// The Host check stops DNS rebinding. An absolute-form request
	// target carries its own host, and both must pass.
	if !s.hostAllowed(r.Host) || (r.URL.Host != "" && !s.hostAllowed(r.URL.Host)) {
		s.refused(r, "unknown host")
		apiError(w, http.StatusForbidden, "unknown host")
		return
	}
	p := r.URL.Path
	switch {
	case p == PathEventsWS:
		h.Set("Cache-Control", "no-store")
		s.serveEventsWS(w, r)
	case strings.HasPrefix(p, proto.PathWS):
		h.Set("Cache-Control", "no-store")
		s.serveWS(w, r)
	case p == "/api" || strings.HasPrefix(p, "/api/"):
		h.Set("Cache-Control", "no-store")
		s.serveAPI(w, r)
	default:
		s.serveStatic(w, r)
	}
}

// hostAllowed checks a Host header: 127.0.0.1, localhost or [::1] with
// the dashboard's port, or a name from dashboard.allowed_hosts with that
// port or without one (behind a reverse proxy).
func (s *server) hostAllowed(host string) bool {
	host = strings.ToLower(host)
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		// No port: only an allowed_hosts name, and not an IPv6 literal
		// that failed to split.
		if strings.ContainsAny(host, ":[]") || host == "" {
			return false
		}
		for _, a := range s.cfg.Dashboard.AllowedHosts {
			if strings.ToLower(a) == host {
				return true
			}
		}
		return false
	}
	if port != s.port || name == "" {
		return false
	}
	switch name {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	for _, a := range s.cfg.Dashboard.AllowedHosts {
		if strings.ToLower(strings.Trim(a, "[]")) == name {
			return true
		}
	}
	return false
}

// originAllowed requires exactly one Origin header naming the origin the
// request was sent to: http or https, the request's own (already
// checked) Host, no user info, path, query or fragment. A missing Origin
// is refused: every browser sends one on POST and WebSocket requests,
// and v1 has no other clients.
func (s *server) originAllowed(r *http.Request) bool {
	vals := r.Header.Values("Origin")
	if len(vals) != 1 || vals[0] == "" {
		return false
	}
	u, err := url.Parse(vals[0])
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) && s.hostAllowed(u.Host)
}

// tokenCookie is the name of the token cookie for this dashboard:
// proto.TokenCookie plus "_" and the HTTP port. Cookies are scoped by
// host but not by port, so a browser sends every localhost cookie to
// every localhost port. With the port in the name, dashboards on
// different ports keep separate cookies and never read each other's.
// Other servers on the host still receive the cookie.
func (s *server) tokenCookie() string { return proto.TokenCookie + "_" + s.port }

// tokenOK reports whether the request may use the API: always outside
// token mode, else when one of its token cookies (tokenCookie) holds the
// token or one of its session cookies (sessionCookie) a live browser
// session from /api/open. Every cookie of those names is checked, since
// another site on localhost can set one with the same name.
func (s *server) tokenOK(r *http.Request) bool {
	if s.token == "" {
		return true
	}
	for _, c := range r.CookiesNamed(s.tokenCookie()) {
		if subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1 {
			return true
		}
	}
	for _, c := range r.CookiesNamed(s.sessionCookie()) {
		if s.browsers.valid(c.Value) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"encoding the response failed"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func apiError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, proto.APIError{Error: msg})
}

func allowMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	apiError(w, http.StatusMethodNotAllowed, "method not allowed")
	return false
}

// readJSON decodes a POST body of at most proto.MaxAPIBody bytes with
// Content-Type application/json into v, refusing unknown fields. It
// writes the error response itself and returns false on failure.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		apiError(w, http.StatusBadRequest, "the body must be application/json")
		return false
	}
	b, ok := readBody(w, r)
	if !ok {
		return false
	}
	if err := proto.DecodeStrict(b, v); err != nil {
		apiError(w, http.StatusBadRequest, "bad request body: "+err.Error())
		return false
	}
	return true
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength > proto.MaxAPIBody {
		apiError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return nil, false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, proto.MaxAPIBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			apiError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			apiError(w, http.StatusBadRequest, "reading the request body failed")
		}
		return nil, false
	}
	return b, true
}

func (s *server) serveAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.originAllowed(r) {
		s.refused(r, "origin not allowed")
		apiError(w, http.StatusForbidden, "origin not allowed")
		return
	}
	p := r.URL.Path
	switch p {
	case proto.PathInfo:
		if allowMethod(w, r, http.MethodGet) {
			s.serveInfo(w)
		}
		return
	case proto.PathToken:
		if allowMethod(w, r, http.MethodPost) {
			s.serveToken(w, r)
		}
		return
	case PathOpen:
		if allowMethod(w, r, http.MethodGet) {
			s.serveOpen(w, r)
		}
		return
	}
	if !s.tokenOK(r) {
		s.refused(r, "token missing or wrong")
		apiError(w, http.StatusUnauthorized, "token missing or wrong; open the dashboard with `agent-display open`")
		return
	}
	switch {
	case p == proto.PathSessions:
		if allowMethod(w, r, http.MethodGet) {
			s.mu.Lock()
			l := s.list()
			s.mu.Unlock()
			writeJSON(w, http.StatusOK, l)
		}
		return
	case p == proto.PathEvents:
		s.serveEvents(w, r)
		return
	case strings.HasPrefix(p, proto.PathSessions+"/"):
		rest := strings.TrimPrefix(p, proto.PathSessions+"/")
		name, sub, _ := strings.Cut(rest, "/")
		s.serveSession(w, r, name, sub)
		return
	}
	apiError(w, http.StatusNotFound, "not found")
}

func (s *server) serveInfo(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, proto.APIInfo{
		Version:       version.Version,
		Commit:        version.Commit,
		NoVNC:         version.NoVNC,
		TokenRequired: s.token != "",
		MaxLiveTiles:  s.cfg.Dashboard.MaxLiveTiles,
		HumanIdleMS:   s.cfg.Session.HumanIdle.Milliseconds(),
	})
}

// serveToken exchanges the token from the page's URL fragment for the
// cookie.
func (s *server) serveToken(w http.ResponseWriter, r *http.Request) {
	if s.token == "" {
		apiError(w, http.StatusNotFound, "the dashboard runs without a token")
		return
	}
	var req proto.APITokenRequest
	if !readJSON(w, r, &req) {
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(s.token)) != 1 {
		apiError(w, http.StatusUnauthorized, "wrong token")
		return
	}
	s.setTokenCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

// setTokenCookie gives the browser the token cookie.
func (s *server) setTokenCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     s.tokenCookie(),
		Value:    s.token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
		MaxAge:   400 * 24 * 3600,
	})
}

// lookup returns a copy of what the API needs about a session.
func (s *server) lookup(name string) (proto.APISessionDetail, bool) {
	if !proto.ValidName(name) {
		return proto.APISessionDetail{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[name]
	if e == nil {
		return proto.APISessionDetail{}, false
	}
	return e.detail(), true
}

// HeaderRestore is set on GET /api/sessions/{name} while the dashboard
// will put the desktop back to a size once the viewers that resized it
// have closed: that size, as "1280x720". The viewer names it in its
// Resize desktop note and asks for it when leaving Resize desktop.
// web/src/api.ts has the same name.
const HeaderRestore = "X-Agent-Display-Restore-Size"

// pendingRestore is the size the named session's desktop goes back to,
// if a restore is pending.
func (s *server) pendingRestore(name string) (size, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[name]
	if e == nil {
		return size{}, false
	}
	return e.pendingRestore()
}

// sessionPIDs are the pids of the named session's process and of its
// programs still running, for insideSession.
func (s *server) sessionPIDs(name string) []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.sessions[name]
	if e == nil {
		return nil
	}
	pids := []int{e.info.PID}
	for _, r := range e.runs {
		if r.EndedAt == nil {
			pids = append(pids, r.PID)
		}
	}
	return pids
}

func (s *server) serveSession(w http.ResponseWriter, r *http.Request, name, sub string) {
	d, ok := s.lookup(name)
	if !ok {
		apiError(w, http.StatusNotFound, "no such session")
		return
	}
	// A starting session has no desktop yet (its display may still be
	// empty), so the calls that reach the desktop wait for ready.
	if d.State == proto.StateStarting && (sub == "windows" || sub == "focus" || sub == "screenshot") {
		w.Header().Set("Retry-After", "1")
		apiError(w, http.StatusServiceUnavailable, "the session is still starting")
		return
	}
	switch sub {
	case "":
		if allowMethod(w, r, http.MethodGet) {
			if insideSession(r, s.sessionPIDs(name)) {
				w.Header().Set(HeaderInside, "1")
			}
			if z, ok := s.pendingRestore(name); ok {
				w.Header().Set(HeaderRestore, sizeString(z))
			}
			writeJSON(w, http.StatusOK, d)
		}
	case "windows":
		if allowMethod(w, r, http.MethodGet) {
			s.serveWindows(w, r, name)
		}
	case "focus":
		if allowMethod(w, r, http.MethodPost) {
			s.serveFocus(w, r, name)
		}
	case "stop":
		if allowMethod(w, r, http.MethodPost) {
			s.serveStop(w, r, name)
		}
	case "answer":
		if allowMethod(w, r, http.MethodPost) {
			s.serveAnswer(w, r, name)
		}
	case "screenshot":
		if allowMethod(w, r, http.MethodGet) {
			s.serveScreenshot(w, r, name)
		}
	case "actions":
		if allowMethod(w, r, http.MethodGet) {
			s.serveActions(w, r, name, d.State == proto.StateStarting)
		}
	default:
		apiError(w, http.StatusNotFound, "not found")
	}
}

// controlError maps a control socket failure to a response: the
// session's own bad_request refusals are 400, everything else 502. Tool
// output in an error can run to several lines; only the first is kept.
func controlError(w http.ResponseWriter, op string, err error) {
	if re, ok := errors.AsType[*proto.RemoteError](err); ok {
		if re.Code == proto.CodeBadRequest {
			apiError(w, http.StatusBadRequest, firstLine(re.Message))
			return
		}
		apiError(w, http.StatusBadGateway, fmt.Sprintf("%s failed: %s", op, firstLine(re.Message)))
		return
	}
	apiError(w, http.StatusBadGateway, fmt.Sprintf("the session did not answer %s: %s", op, firstLine(err.Error())))
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(line)
}

func (s *server) serveWindows(w http.ResponseWriter, r *http.Request, name string) {
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	var rep proto.WindowsReply
	if err := proto.Call(ctx, s.p.ControlSock(name), proto.Request{Op: proto.OpWindows}, &rep); err != nil {
		controlError(w, proto.OpWindows, err)
		return
	}
	if rep.Windows == nil {
		rep.Windows = []proto.Window{}
	}
	writeJSON(w, http.StatusOK, proto.APIWindows{Windows: rep.Windows})
}

// serveActions answers the newest entries of the session's action log,
// at most ?limit=N (1 to proto.MaxActions, the default). A session that
// is still starting serves no control socket yet and has no entries.
func (s *server) serveActions(w http.ResponseWriter, r *http.Request, name string, starting bool) {
	limit := proto.MaxActions
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > proto.MaxActions {
			apiError(w, http.StatusBadRequest, fmt.Sprintf("limit must be 1 to %d", proto.MaxActions))
			return
		}
		limit = n
	}
	if starting {
		writeJSON(w, http.StatusOK, proto.APIActions{Actions: []proto.Action{}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	var rep proto.ActionsReply
	if err := proto.Call(ctx, s.p.ControlSock(name), proto.Request{Op: proto.OpActions, Limit: limit}, &rep); err != nil {
		controlError(w, proto.OpActions, err)
		return
	}
	if rep.Actions == nil {
		rep.Actions = []proto.Action{}
	}
	writeJSON(w, http.StatusOK, proto.APIActions{Actions: rep.Actions})
}

func (s *server) serveFocus(w http.ResponseWriter, r *http.Request, name string) {
	var req proto.APIFocusRequest
	if !readJSON(w, r, &req) {
		return
	}
	if !proto.ValidWindowID(req.ID) {
		apiError(w, http.StatusBadRequest, "bad window id")
		return
	}
	// A focus from the windows list is a person changing the desktop:
	// the session counts it as human input (before the focus lands, so
	// an agent's type in progress sees it), and so does the page.
	s.noteAction(name)
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	if err := proto.Call(ctx, s.p.ControlSock(name), proto.Request{Op: proto.OpFocus, ID: req.ID}, nil); err != nil {
		var re *proto.RemoteError
		if errors.As(err, &re) && re.Code == proto.CodeNoWindow {
			apiError(w, http.StatusNotFound, "no window with id "+req.ID)
			return
		}
		controlError(w, proto.OpFocus, err)
		return
	}
	writeJSON(w, http.StatusOK, proto.APIEmpty{})
}

// serveAnswer passes a person's answer to the session's answer op. It
// doesn't count as human input: the agent that asked goes on as soon as
// it has the answer, and its next input command must not be refused.
//
// The session logs an answer that comes through the dashboard as a
// person's, so a request from one of the session's own processes
// (insideSession: a program on the desktop, say the agent's browser) is
// refused with 403. Where insideSession can't tell (macOS), the check
// doesn't apply.
func (s *server) serveAnswer(w http.ResponseWriter, r *http.Request, name string) {
	if insideSession(r, s.sessionPIDs(name)) {
		apiError(w, http.StatusForbidden, "a program running in this session can't answer its ask through the dashboard; use agent-display answer, which is logged as the agent")
		return
	}
	var req proto.APIAnswerRequest
	if !readJSON(w, r, &req) {
		return
	}
	creq := proto.Request{Op: proto.OpAnswer, ID: req.ID, Choice: req.Choice, Text: req.Text, Decline: req.Decline}
	if err := creq.Validate(); err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
	defer cancel()
	if err := proto.Call(ctx, s.p.ControlSock(name), creq, nil); err != nil {
		if re, ok := errors.AsType[*proto.RemoteError](err); ok && re.Code == proto.CodeNoAsk {
			apiError(w, http.StatusConflict, "this question is no longer open; it was answered or withdrawn")
			return
		}
		controlError(w, proto.OpAnswer, err)
		return
	}
	s.log.Info("ask answered from the dashboard", "name", name, "declined", req.Decline)
	writeJSON(w, http.StatusOK, proto.APIEmpty{})
}

func (s *server) serveStop(w http.ResponseWriter, r *http.Request, name string) {
	if _, ok := readBody(w, r); !ok {
		return
	}
	found, viaReg := s.sendStop(name)
	if !found {
		apiError(w, http.StatusNotFound, "no such session")
		return
	}
	if !viaReg {
		ctx, cancel := context.WithTimeout(r.Context(), controlTimeout)
		defer cancel()
		if err := proto.Call(ctx, s.p.ControlSock(name), proto.Request{Op: proto.OpStop}, nil); err != nil {
			controlError(w, proto.OpStop, err)
			return
		}
	}
	s.log.Info("stop requested from the dashboard", "name", name)
	writeJSON(w, http.StatusAccepted, proto.APIEmpty{})
}

func (s *server) serveScreenshot(w http.ResponseWriter, r *http.Request, name string) {
	maxWidth := 0
	if q := r.URL.Query().Get("max_width"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n < 1 || n > rfb.MaxScreen {
			apiError(w, http.StatusBadRequest, fmt.Sprintf("max_width must be from 1 to %d", rfb.MaxScreen))
			return
		}
		maxWidth = n
	}
	wctx, cancel := context.WithTimeout(r.Context(), shotSlotWait)
	err := s.shots.Acquire(wctx)
	cancel()
	if err != nil {
		w.Header().Set("Retry-After", "1")
		apiError(w, http.StatusServiceUnavailable, "too many screenshots at once")
		return
	}
	defer s.shots.Release()
	ctx, cancel := context.WithTimeout(r.Context(), rfb.ShotTimeout)
	defer cancel()
	c, err := rfb.DialSocket(ctx, s.p.VNCSock(name))
	if err != nil {
		apiError(w, http.StatusBadGateway, "the desktop is not reachable")
		return
	}
	defer c.Close()
	shot, err := rfb.Shoot(ctx, c, rfb.ShotOptions{
		MaxWidth:        maxWidth,
		MaxScreenWidth:  s.cfg.Session.MaxSize.W,
		MaxScreenHeight: s.cfg.Session.MaxSize.H,
	})
	if err != nil {
		apiError(w, http.StatusBadGateway, "screenshot failed: "+err.Error())
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/png")
	h.Set(proto.ScreenshotHeaderWidth, strconv.Itoa(shot.ScreenWidth))
	h.Set(proto.ScreenshotHeaderHeight, strconv.Itoa(shot.ScreenHeight))
	h.Set("Content-Length", strconv.Itoa(len(shot.PNG)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(shot.PNG)
}

// serveStatic serves the embedded frontend: index.html at /, and any
// other file by its path. Vite names files under assets/ by content
// hash, so they are cached for good; everything else is revalidated.
func (s *server) serveStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		apiError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p := r.URL.Path
	name := strings.TrimPrefix(p, "/")
	if p == "/" {
		name = "index.html"
	}
	if name != path.Clean(name) || !fs.ValidPath(name) || name == "." {
		apiError(w, http.StatusNotFound, "not found")
		return
	}
	b, err := fs.ReadFile(s.assets, name)
	if err != nil {
		if p == "/" {
			apiError(w, http.StatusServiceUnavailable, "the frontend is not built")
			return
		}
		apiError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(b))
}
