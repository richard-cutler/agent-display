package rfb

import (
	"bytes"
	"encoding/binary"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func refusal(reason string) []byte {
	b := []byte(rfb33)
	b = binary.BigEndian.AppendUint32(b, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(len(reason)))
	return append(b, reason...)
}

func TestRefusal33(t *testing.T) {
	err := refusal33(bytes.NewReader(refusal("Too many security failures")[12:]))
	if err == nil || !strings.Contains(err.Error(), "Too many security failures") {
		t.Errorf("refusal: %v", err)
	}
	err = refusal33(bytes.NewReader([]byte{0, 0, 0, 1}))
	if err == nil || !strings.Contains(err.Error(), "only RFB 3.3") {
		t.Errorf("3.3 server: %v", err)
	}
}

// A shot from a server that refuses with RFB 3.3 reports the reason.
func TestGrabReportsRefusal(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "vnc.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		c.Write(refusal("Too many security failures"))
		time.Sleep(100 * time.Millisecond)
		c.Close()
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_, err = grab(c, time.Now().Add(5*time.Second), limitsFor(100, 100), 0)
	if err == nil || !strings.Contains(err.Error(), "refused the connection: Too many security failures") {
		t.Errorf("grab: %v", err)
	}
}
