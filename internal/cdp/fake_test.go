package cdp

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
)

// fakeEnv makes the test binary act as Chromium on fds 3 and 4.
const fakeEnv = "AGENT_DISPLAY_FAKE_BROWSER"

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) == "1" {
		fakeBrowser(os.NewFile(3, "cdp-in"), os.NewFile(4, "cdp-out"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeBrowser answers the commands the proxy and the tests send:
//
//   - Browser.getVersion, Target.attachToBrowserTarget, Target.getTargets
//     (one page, T1), Target.attachToTarget (T1 only, with a
//     Target.attachedToTarget event first) and Target.detachFromTarget
//     (with a Target.detachedFromTarget event first), as Chromium does;
//   - Test.echo replies with the session it came on and its params;
//   - Test.emit sends the event params.method on params.sessionId, on
//     the command's own session when that is "", or on none when
//     params.noSession is set;
//   - Test.detached lists the sessions detached so far;
//   - Test.garbage sends a frame that is not JSON before its reply;
//   - Test.closeTarget sends Target.detachedFromTarget for
//     params.sessionId on the browser connection, as when a tab closes;
//   - Test.exit exits.
func fakeBrowser(r io.Reader, w io.Writer) {
	pr := newPipeReader(r)
	pw := &pipeWriter{w: w}
	var mu sync.Mutex
	var detached []string
	n := 0
	send := func(v any) {
		_ = pw.send(marshal(v))
	}
	for {
		msg, err := pr.next()
		if err != nil {
			return
		}
		var m struct {
			ID        int64           `json:"id"`
			Method    string          `json:"method"`
			SessionID string          `json:"sessionId"`
			Params    json.RawMessage `json:"params"`
		}
		if json.Unmarshal(msg, &m) != nil {
			continue
		}
		var params struct {
			TargetID  string `json:"targetId"`
			SessionID string `json:"sessionId"`
			Method    string `json:"method"`
			NoSession bool   `json:"noSession"`
		}
		_ = json.Unmarshal(m.Params, &params)
		reply := func(result any) {
			out := map[string]any{"id": m.ID, "result": result}
			if m.SessionID != "" {
				out["sessionId"] = m.SessionID
			}
			send(out)
		}
		event := func(session, method string, params any) {
			out := map[string]any{"method": method, "params": params}
			if session != "" {
				out["sessionId"] = session
			}
			send(out)
		}
		n++
		switch m.Method {
		case "Browser.getVersion":
			reply(map[string]string{"product": "FakeChrome/1.0", "protocolVersion": "1.3"})
		case "Target.attachToBrowserTarget":
			reply(map[string]string{"sessionId": fmt.Sprintf("browser-%d", n)})
		case "Target.getTargets":
			reply(map[string]any{"targetInfos": []map[string]any{
				{"targetId": "T1", "type": "page", "title": "Fake page", "url": "about:blank", "attached": false}}})
		case "Target.attachToTarget":
			if params.TargetID != "T1" {
				send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32602, "message": "No target with given id found"}})
				continue
			}
			sid := fmt.Sprintf("page-%d", n)
			event(m.SessionID, "Target.attachedToTarget", map[string]any{"sessionId": sid,
				"targetInfo": map[string]string{"targetId": "T1", "type": "page"}, "waitingForDebugger": false})
			reply(map[string]string{"sessionId": sid})
		case "Target.detachFromTarget":
			mu.Lock()
			detached = append(detached, params.SessionID)
			mu.Unlock()
			event(m.SessionID, "Target.detachedFromTarget", map[string]string{"sessionId": params.SessionID})
			reply(map[string]any{})
		case "Test.echo":
			reply(map[string]any{"sessionId": m.SessionID, "params": m.Params})
		case "Test.emit":
			session := params.SessionID
			if session == "" {
				session = m.SessionID
			}
			if params.NoSession {
				session = ""
			}
			event(session, params.Method, map[string]int{"n": n})
			reply(map[string]any{})
		case "Test.detached":
			mu.Lock()
			reply(map[string]any{"sessions": append([]string{}, detached...)})
			mu.Unlock()
		case "Test.garbage":
			_ = pw.send([]byte("this is not JSON"))
			reply(map[string]any{})
		case "Test.closeTarget":
			event("", "Target.detachedFromTarget", map[string]string{"sessionId": params.SessionID})
			reply(map[string]any{})
		case "Test.exit":
			os.Exit(0)
		default:
			send(map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": fmt.Sprintf("'%s' wasn't found", m.Method)}})
		}
	}
}
