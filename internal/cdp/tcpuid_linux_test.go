package cdp

import (
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

func TestFindTCPUID(t *testing.T) {
	table := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:23FE 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 1 1 0000000000000000 100 0 0 10 0
   1: 0100007F:D431 0100007F:23FE 01 00000000:00000000 00:00000000 00000000  1001        0 2 1 0000000000000000 20 4 30 10 -1
`
	client := netip.MustParseAddrPort("127.0.0.1:54321")
	server := netip.MustParseAddrPort("127.0.0.1:9214")
	if uid, err := findTCPUID(strings.NewReader(table), client, server); err != nil || uid != 1001 {
		t.Errorf("tcp: %d %v", uid, err)
	}
	if _, err := findTCPUID(strings.NewReader(table), server, client); err == nil {
		t.Error("matched the reversed pair")
	}
	// tcp6 with a v4-mapped client.
	table6 := `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0000000000000000FFFF00000100007F:D431 0000000000000000FFFF00000100007F:23FE 01 00000000:00000000 00:00000000 00000000  1002        0 3 1 0000000000000000 20 4 30 10 -1
   1: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000  1003        0 4 1 0000000000000000 20 4 30 10 -1
`
	if uid, err := findTCPUID(strings.NewReader(table6), client, server); err != nil || uid != 1002 {
		t.Errorf("tcp6: %d %v", uid, err)
	}
	if a, err := parseProcAddr("00000000000000000000000001000000:1F90"); err != nil || a != netip.MustParseAddrPort("[::1]:8080") {
		t.Errorf("::1: %v %v", a, err)
	}
	for _, bad := range []string{"", "0100007F", "zz00007F:0050", "0100007F:zz", "01007F:0050"} {
		if _, err := parseProcAddr(bad); err == nil {
			t.Errorf("parsed %q", bad)
		}
	}
}

func TestUIDListener(t *testing.T) {
	for _, tc := range []struct {
		uid    int
		accept bool
	}{{os.Getuid(), true}, {os.Getuid() + 4242, false}} {
		inner, err := ListenLoopback(0)
		if err != nil {
			t.Fatal(err)
		}
		l, err := UIDListener(inner, tc.uid, nil)
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan net.Conn, 1)
		go func() {
			c, err := l.Accept()
			if err == nil {
				accepted <- c
			}
		}()
		c, err := net.Dial("tcp4", inner.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		select {
		case sc := <-accepted:
			if !tc.accept {
				t.Errorf("uid %d: accepted", tc.uid)
			}
			sc.Close()
		case <-time.After(500 * time.Millisecond):
			if tc.accept {
				t.Errorf("uid %d: not accepted", tc.uid)
			}
			// The refused connection was closed by the listener.
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Read(make([]byte, 1)); err == nil {
				t.Errorf("uid %d: refused connection still open", tc.uid)
			}
		}
		c.Close()
		l.Close()
	}
}
