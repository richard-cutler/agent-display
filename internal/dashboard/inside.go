package dashboard

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/richard-cutler/agent-display/internal/proc"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// HeaderInside is set to "1" on GET /api/sessions/{name} when the
// request came from a process running inside that session, such as a
// browser started with `agent-display run` that shows its own desktop.
// The viewer then starts in View only: input from an interactive viewer
// counts as a person using the desktop, so the agent's own clicks,
// passing through the viewer, would lock it out. web/src/api.ts has the
// same name.
const HeaderInside = proto.HeaderInside

// maxInsideProcs bounds how many of a session's processes insideSession
// looks through.
const maxInsideProcs = 2000

const procRoot = "/proc"

// insideSession reports whether the TCP connection of r comes from one
// of roots or their descendants. roots are the session's process and
// its running programs: `run --detach` programs are the session's
// children, but a foreground `run` execs in the caller's own process
// tree and is known only by the pid it registered.
//
// It finds the client's socket in /proc/net/tcp{,6} by the connection's
// two addresses and looks for that socket among the open files of those
// processes. It answers false whenever it can't tell: a connection that
// isn't loopback, a process whose files it can't read, or more than
// maxInsideProcs processes. macOS has no /proc, so there it always
// answers false.
func insideSession(r *http.Request, roots []int) bool {
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	server, err := netip.ParseAddrPort(local.String())
	if err != nil {
		return false
	}
	client, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !client.Addr().IsLoopback() || !server.Addr().IsLoopback() {
		return false
	}
	inode := socketInode(client, server)
	if inode == "" {
		return false
	}
	want := "socket:[" + inode + "]"
	seen := map[int]bool{}
	n := 0
	for _, root := range roots {
		if root <= 1 || seen[root] {
			continue
		}
		kids, err := proc.Host.Descendants(root)
		if err != nil {
			continue
		}
		for _, pid := range append([]int{root}, kids...) {
			if seen[pid] {
				continue
			}
			seen[pid] = true
			if n++; n > maxInsideProcs {
				return false
			}
			if hasFile(pid, want) {
				return true
			}
		}
	}
	return false
}

// socketInode returns the inode of the TCP socket whose local end is
// client and remote end is server, or "".
func socketInode(client, server netip.AddrPort) string {
	try := func(file string, c, s string) string {
		f, err := os.Open(filepath.Join(procRoot, "net", file))
		if err != nil {
			return ""
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 4096), 1<<16)
		sc.Scan() // header
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 {
				continue
			}
			if fields[1] == c && fields[2] == s {
				return fields[9]
			}
		}
		return ""
	}
	if client.Addr().Is4() && server.Addr().Is4() {
		if in := try("tcp", procAddr4(client), procAddr4(server)); in != "" {
			return in
		}
	}
	return try("tcp6", procAddr6(client), procAddr6(server))
}

// procAddr4 formats an IPv4 address and port as /proc/net/tcp does: the
// address as a native-endian 32-bit number in hex, then the port.
func procAddr4(a netip.AddrPort) string {
	b := a.Addr().As4()
	return fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(b[:]), a.Port())
}

// procAddr6 formats an address (IPv4 as IPv4-mapped) as /proc/net/tcp6
// does: four native-endian 32-bit words in hex, then the port.
func procAddr6(a netip.AddrPort) string {
	b := a.Addr().As16()
	var sb strings.Builder
	for i := 0; i < 16; i += 4 {
		fmt.Fprintf(&sb, "%08X", binary.NativeEndian.Uint32(b[i:i+4]))
	}
	return sb.String() + ":" + fmt.Sprintf("%04X", a.Port())
}

// hasFile reports whether pid has an open file whose link reads target.
func hasFile(pid int, target string) bool {
	dir := filepath.Join(procRoot, strconv.Itoa(pid), "fd")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range ents {
		l, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err == nil && l == target {
			return true
		}
	}
	return false
}
