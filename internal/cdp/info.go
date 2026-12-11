package cdp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// InfoFile is the conventional name of the file Info is written to.
const InfoFile = "cdp.json"

// maxInfoFile bounds reading an info file.
const maxInfoFile = 4096

// Info describes a proxy's endpoints for the programs that use it. It
// carries the token, so its file is 0600.
type Info struct {
	// Port is the loopback TCP port, or 0 without a TCP listener.
	Port int `json:"port,omitempty"`
	// Token is the path token.
	Token string `json:"token"`
	// URL is the browser WebSocket endpoint,
	// ws://127.0.0.1:<port>/<token>/devtools/browser. Playwright's
	// connectOverCDP and Puppeteer's browserWSEndpoint take it.
	URL string `json:"url,omitempty"`
	// HTTP is the base of the HTTP endpoints, http://127.0.0.1:<port>/<token>;
	// <HTTP>/json/version is a readiness probe.
	HTTP string `json:"http,omitempty"`
	// Socket is the Unix socket path, or "".
	Socket string `json:"socket,omitempty"`
}

// Info describes the proxy served on tcp (a TCP address, or nil) and on
// the Unix socket at socket (or "").
func (p *Proxy) Info(tcp net.Addr, socket string) Info {
	return NewInfo(p.token, tcp, socket)
}

// NewInfo is Proxy.Info for a token known to another process.
func NewInfo(token string, tcp net.Addr, socket string) Info {
	info := Info{Token: token, Socket: socket}
	if a, ok := tcp.(*net.TCPAddr); ok {
		ip := a.IP
		if ip == nil || ip.IsUnspecified() {
			ip = net.IPv4(127, 0, 0, 1)
		}
		hp := net.JoinHostPort(ip.String(), strconv.Itoa(a.Port))
		info.Port = a.Port
		info.URL = "ws://" + hp + "/" + token + "/devtools/browser"
		info.HTTP = "http://" + hp + "/" + token
	}
	return info
}

// WriteInfo writes info to path with mode 0600, refusing to follow a
// symlink there.
func WriteInfo(path string, info Info) error {
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	// An existing file keeps its mode through O_CREATE.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ReadInfo reads a file written by WriteInfo.
func ReadInfo(path string) (Info, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxInfoFile+1))
	if err != nil {
		return Info{}, err
	}
	if len(b) > maxInfoFile {
		return Info{}, fmt.Errorf("%s is over %d bytes", path, maxInfoFile)
	}
	var info Info
	if err := json.Unmarshal(b, &info); err != nil {
		return Info{}, fmt.Errorf("%s: %w", path, err)
	}
	if !validToken(info.Token) {
		return Info{}, errors.New(path + " has no valid token")
	}
	return info, nil
}
