package cdp

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/testutil"
)

// Call works over TCP and over the Unix socket, returns the result of
// its own command and an error reply as an error.
func TestCall(t *testing.T) {
	f := newFixture(t, Options{})
	sock := filepath.Join(testutil.ShortTempDir(t), "cdp.sock")
	l, err := ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	go f.p.Serve(l)
	tcp := NewInfo(f.p.Token(), mustTCP(t, f.addr), "")
	unix := Info{Token: f.p.Token(), Socket: sock}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for name, info := range map[string]Info{"tcp": tcp, "unix": unix} {
		res, err := Call(ctx, info, "Target.getTargets", nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var v struct {
			TargetInfos []struct {
				TargetID string `json:"targetId"`
			} `json:"targetInfos"`
		}
		if err := json.Unmarshal(res, &v); err != nil || len(v.TargetInfos) != 1 || v.TargetInfos[0].TargetID != "T1" {
			t.Errorf("%s: %s %v", name, res, err)
		}
		if _, err := Call(ctx, info, "Target.attachToTarget", map[string]any{"targetId": "nope"}); err == nil {
			t.Errorf("%s: an error reply was not an error", name)
		}
	}
	bad := tcp
	bad.Token = strings.Repeat("0", 32)
	bad.URL = strings.Replace(tcp.URL, tcp.Token, bad.Token, 1)
	if _, err := Call(ctx, bad, "Target.getTargets", nil); err == nil {
		t.Error("a wrong token was accepted")
	}
	if _, err := Call(ctx, Info{Token: tcp.Token}, "Target.getTargets", nil); err == nil {
		t.Error("an endpoint without socket or URL was accepted")
	}
}

func mustTCP(t *testing.T, addr string) net.Addr {
	t.Helper()
	a, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestCheckFlags(t *testing.T) {
	if err := CheckFlags([]string{"--incognito", "-headless=new"}); err != nil {
		t.Error(err)
	}
	for _, bad := range [][]string{{"--remote-debugging-port=9222"}, {"--ok", "-User-Data-Dir=/x"}, {"https://example.org"}} {
		if err := CheckFlags(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
