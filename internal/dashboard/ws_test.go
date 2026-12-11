package dashboard

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/richard-cutler/agent-display/internal/proto"
	"github.com/richard-cutler/agent-display/internal/rfb/rfbtest"
)

func waitViewers(t *testing.T, fs *fakeSession, want int) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case n := <-fs.viewers:
			if n == want {
				return
			}
		case <-timeout:
			t.Fatalf("session never told %d viewers", want)
		}
	}
}

func TestWSFramesAndViewers(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	fs.vnc.SetColour(1, 2, 3)
	d := e.start()
	fs.register()
	waitViewers(t, fs, 0)

	c, res, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Subprotocol() != proto.WSSubprotocol {
		t.Errorf("subprotocol %q", c.Subprotocol())
	}
	if res.Header.Get("Content-Security-Policy") == "" {
		t.Error("upgrade response without CSP")
	}
	rc := newRFBClient(t, c)
	if rc.w != 64 || rc.h != 48 {
		t.Errorf("size %dx%d", rc.w, rc.h)
	}
	px := rc.frame()
	if px[0] != 3 || px[1] != 2 || px[2] != 1 {
		t.Errorf("pixel % x", px[:4])
	}
	waitViewers(t, fs, 1)
	if s := sessionsOf(t, d)["demo"]; s.Viewers != 1 {
		t.Errorf("api viewers %d", s.Viewers)
	}

	// A second, view-only stream counts too.
	c2, _, err := dialWS(t, d, "demo", "?view_only=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	newRFBClient(t, c2).frame()
	waitViewers(t, fs, 2)

	c.Close(websocket.StatusNormalClosure, "")
	waitViewers(t, fs, 1)
	c2.Close(websocket.StatusNormalClosure, "")
	waitViewers(t, fs, 0)
	eventually(t, 5*time.Second, "api viewers 0", func() bool { return sessionsOf(t, d)["demo"].Viewers == 0 })
}

func TestWSViewOnlyDropsInput(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	c, _, err := dialWS(t, d, "demo", "?view_only=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, c)
	for i := range 20 {
		rc.click(i, i)
		rc.key(0x61)
	}
	// Clipboard and resize are input too.
	rc.write([]byte{rfbtest.MsgClientCutText, 0, 0, 0, 0, 0, 0, 2, 'h', 'i'})
	resize := []byte{rfbtest.MsgSetDesktopSize, 0, 0, 100, 0, 100, 1, 0}
	rc.write(append(resize, make([]byte, 16)...))
	rc.frame() // everything before it has been through the bridge
	for _, typ := range []byte{rfbtest.MsgPointerEvent, rfbtest.MsgKeyEvent, rfbtest.MsgClientCutText, rfbtest.MsgSetDesktopSize} {
		if n := fs.vnc.Count(typ); n != 0 {
			t.Errorf("view-only stream passed %d messages of type %d", n, typ)
		}
	}
	select {
	case <-fs.inputs:
		t.Error("view-only input reported to the session")
	case <-time.After(300 * time.Millisecond):
	}
	if sessionsOf(t, d)["demo"].HumanActive {
		t.Error("view-only input made the human active")
	}
}

// Interactive input reaches the desktop, marks the human active, and is
// reported to the session at most once a second, ending with the time
// of the last input.
func TestWSInputRate(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	// sends gets each input message as the dashboard sends it: the input
	// time it carries and the send time, so the spacing is measured
	// where the limit applies, not after the session's reader.
	sends := make(chan [2]time.Time, 100)
	d := e.start(func(o *Options) {
		o.inputSent = func(at, sent time.Time) { sends <- [2]time.Time{at, sent} }
	})
	fs.register()
	sse := openSSE(t, d)
	sse.next(t)
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, c)
	// The click starts the person's control; the hovers after it count.
	rc.click(5, 5)
	began := time.Now()
	var last time.Time
	for time.Since(began) < 2500*time.Millisecond {
		// Taken before the send: the dashboard stamps the input as
		// it reads it, which can be before this goroutine resumes.
		last = time.Now()
		rc.pointer(5, 5)
		time.Sleep(20 * time.Millisecond)
	}
	rc.frame()
	if n := fs.vnc.Count(rfbtest.MsgPointerEvent); n < 50 {
		t.Errorf("only %d pointer events reached the desktop", n)
	}
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return s.HumanActive })

	// The held-back input is flushed: the last message carries a time
	// no earlier than the last pointer event.
	var got [][2]time.Time
	timeout := time.After(10 * time.Second)
	for len(got) == 0 || got[len(got)-1][0].Before(last) {
		select {
		case m := <-sends:
			got = append(got, m)
		case <-timeout:
			t.Fatalf("no input message for the last input at %v; sent %v", last, got)
		}
	}
	// Nothing more is sent once the latest time is out.
	select {
	case m := <-sends:
		t.Errorf("input message %v after the last input was reported", m)
	case <-time.After(proto.InputInterval + 200*time.Millisecond):
	}
	if len(got) < 2 {
		t.Fatalf("%d input messages for 2.5 s of input", len(got))
	}
	for i := 1; i < len(got); i++ {
		if gap := got[i][1].Sub(got[i-1][1]); gap < proto.InputInterval {
			t.Errorf("input messages %d and %d sent %v apart", i-1, i, gap)
		}
	}
	// Every message reaches the session, in order.
	for i, m := range got {
		select {
		case in := <-fs.inputs:
			if !in[0].Equal(m[0]) {
				t.Errorf("message %d: session got %v, dashboard sent %v", i, in[0], m[0])
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("message %d did not reach the session", i)
		}
	}
	// human_idle is 1 s in these tests.
	sse.nextSession(t, "demo", func(s proto.APISession) bool { return !s.HumanActive })
}

func TestWSCloseCodes(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()

	t.Run("not found", func(t *testing.T) {
		for _, name := range []string{"nope", "BAD", "a/b", ""} {
			c, _, err := dialWS(t, d, name, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if code := closeCode(t, c); code != statusSessionNotFound {
				t.Errorf("%q: %v", name, code)
			}
		}
	})

	t.Run("refused before upgrade", func(t *testing.T) {
		for _, origin := range []string{"", "http://evil.example", "null"} {
			hdr := http.Header{}
			if origin != "" {
				hdr.Set("Origin", origin)
			} else {
				hdr["Origin"] = nil
			}
			_, res, err := dialWS(t, d, "demo", "", &websocket.DialOptions{HTTPHeader: hdr})
			if err == nil || res == nil || res.StatusCode != 403 {
				t.Errorf("origin %q: %v %v", origin, err, res)
			}
		}
		res, b := do(t, "GET", d.url(proto.PathWS+"demo"), "", withHost("evil.example"), withOrigin("http://evil.example"),
			func(r *http.Request) {
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Upgrade", "websocket")
				r.Header.Set("Sec-WebSocket-Version", "13")
				r.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
			})
		if res.StatusCode != 403 || !strings.Contains(string(b), "host") {
			t.Errorf("bad host: %d %s", res.StatusCode, b)
		}
	})

	t.Run("protocol error", func(t *testing.T) {
		c, _, err := dialWS(t, d, "demo", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		rc := newRFBClient(t, c)
		rc.write([]byte{99})
		if code := closeCode(t, c); code != statusProtocolError {
			t.Errorf("code %v", code)
		}
	})

	t.Run("text message", func(t *testing.T) {
		c, _, err := dialWS(t, d, "demo", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Write(context.Background(), websocket.MessageText, []byte("hi")); err != nil {
			t.Fatal(err)
		}
		if code := closeCode(t, c); code != websocket.StatusUnsupportedData {
			t.Errorf("code %v", code)
		}
	})

	t.Run("too big", func(t *testing.T) {
		// Valid RFB all the way (pointer events, dropped on a view-only
		// stream), so only the size is wrong.
		c, _, err := dialWS(t, d, "demo", "?view_only=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		newRFBClient(t, c)
		msg := bytes.Repeat([]byte{rfbtest.MsgPointerEvent, 0, 0, 1, 0, 1}, proto.WSMaxMessage/6+1)
		_ = c.Write(context.Background(), websocket.MessageBinary, msg)
		if code := closeCode(t, c); code != websocket.StatusMessageTooBig {
			t.Errorf("code %v", code)
		}
	})

	t.Run("desktop lost", func(t *testing.T) {
		other := e.newSession("other")
		other.register()
		c, _, err := dialWS(t, d, "other", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		newRFBClient(t, c).frame()
		other.vnc.Close()
		if code := closeCode(t, c); code != websocket.StatusInternalError {
			t.Errorf("code %v", code)
		}
	})

	t.Run("session stopped", func(t *testing.T) {
		c, _, err := dialWS(t, d, "demo", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		newRFBClient(t, c).frame()
		fs.reg.Stopping()
		if code := closeCode(t, c); code != statusSessionStopped {
			t.Errorf("code %v", code)
		}
		// A stopping session takes no new streams.
		c, _, err = dialWS(t, d, "demo", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if code := closeCode(t, c); code != statusSessionStopped {
			t.Errorf("new stream on a stopping session: %v", code)
		}
	})
}

func TestWSClosedOnSessionEnd(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	newRFBClient(t, c).frame()
	fs.end()
	if code := closeCode(t, c); code != statusSessionStopped {
		t.Errorf("code %v", code)
	}
}

func TestWSClosedOnShutdown(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	newRFBClient(t, c).frame()
	d.cancel()
	if code := closeCode(t, c); code != websocket.StatusGoingAway {
		t.Errorf("code %v", code)
	}
}

func TestWSPing(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	var pings atomic.Int32
	c, _, err := dialWS(t, d, "demo", "", &websocket.DialOptions{
		OnPingReceived: func(context.Context, []byte) bool { pings.Add(1); return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	go func() {
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	}()
	// wsPingInterval is 200 ms in these tests.
	eventually(t, 5*time.Second, "3 pings", func() bool { return pings.Load() >= 3 })
	waitViewers(t, fs, 1)
}

// Grid tiles (tile=1) are always view only and don't count as viewers.
func TestWSTileNotCounted(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	waitViewers(t, fs, 0)

	tile, _, err := dialWS(t, d, "demo", "?tile=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := newRFBClient(t, tile)
	rc.frame()
	// Input on a tile stream is dropped like on any view-only stream.
	rc.click(5, 5)
	viewer, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	newRFBClient(t, viewer).frame()
	waitViewers(t, fs, 1)
	if s := sessionsOf(t, d)["demo"]; s.Viewers != 1 || s.HumanActive {
		t.Errorf("with a tile and a viewer: %+v", s)
	}
	viewer.Close(websocket.StatusNormalClosure, "")
	waitViewers(t, fs, 0)
	tile.Close(websocket.StatusNormalClosure, "")
	time.Sleep(100 * time.Millisecond)
	if s := sessionsOf(t, d)["demo"]; s.Viewers != 0 {
		t.Errorf("after both closed: %d viewers", s.Viewers)
	}
}

// Tiles can't take the streams a viewer needs.
func TestTileStreamsLeaveRoom(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	var tiles []*websocket.Conn
	for i := range maxTileStreams {
		c, _, err := dialWS(t, d, "demo", "?tile=1", nil)
		if err != nil {
			t.Fatalf("tile %d: %v", i, err)
		}
		// The desktop's first bytes: the stream is counted by then.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err = c.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("tile %d: %v", i, err)
		}
		tiles = append(tiles, c)
	}
	c, _, err := dialWS(t, d, "demo", "?tile=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(t, c); code != statusTooManyStreams {
		t.Errorf("tile past the share: %v", code)
	}
	c, rc := viewer(t, d, "demo", "")
	rc.frame()
	c.CloseNow()
	for _, c := range tiles {
		c.CloseNow()
	}
}

// A stream that ends while a ping waits for its pong, or while a write to
// the browser is blocked, still gets its close code. The viewer here
// stops reading, so a ping (every 200 ms in these tests) is always in
// flight and the desktop's clipboard data piles up in the socket when
// the session stops or the dashboard shuts down.
func TestWSCloseFrameWhileBusy(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(fs *fakeSession, d *dash)
		want websocket.StatusCode
	}{
		{"session stopped", func(fs *fakeSession, d *dash) { fs.reg.Stopping() }, statusSessionStopped},
		{"shutdown", func(fs *fakeSession, d *dash) { d.cancel() }, websocket.StatusGoingAway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, flood := range []bool{false, true} {
				e := newEnv(t)
				fs := e.newSession("demo")
				d := e.start()
				fs.register()
				c, _, err := dialWS(t, d, "demo", "", nil)
				if err != nil {
					t.Fatal(err)
				}
				newRFBClient(t, c).frame()
				if flood {
					// About 8 MiB the viewer doesn't read, so the
					// dashboard's write blocks. The fake desktop's
					// writes block too: send from a goroutine that ends
					// with the connection.
					text := strings.Repeat("x", 512<<10)
					go func() {
						for range 16 {
							fs.vnc.SendCutText(text)
						}
					}()
				}
				time.Sleep(3 * wsPingInterval)
				tc.end(fs, d)
				time.Sleep(100 * time.Millisecond)
				if code := closeCode(t, c); code != tc.want {
					t.Errorf("flood %v: code %v, want %v", flood, code, tc.want)
				}
			}
		})
	}
}

// Past maxStreams a viewer is upgraded and closed with 4004.
func TestWSTooManyStreams(t *testing.T) {
	e := newEnv(t)
	fs := e.newSession("demo")
	d := e.start()
	fs.register()
	for i := range maxStreams {
		c, _, err := dialWS(t, d, "demo", "?view_only=1", nil)
		if err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err = c.Read(ctx)
		cancel()
		if err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
	}
	c, _, err := dialWS(t, d, "demo", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if code := closeCode(t, c); code != statusTooManyStreams {
		t.Errorf("past the bound: %v", code)
	}
}
