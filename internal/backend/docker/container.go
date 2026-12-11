package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helperbin"
)

// ContainerPath is PATH inside the container.
const ContainerPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// Labels on the container. LabelSettings is the hash of everything
// createArgs puts in the container besides the helper, so a container
// made with other settings (another image, other mounts) is recreated
// once no session uses it.
const (
	LabelApp      = "io.github.richard-cutler.agent-display"
	LabelImage    = LabelApp + ".image"
	LabelSettings = LabelApp + ".settings"
	LabelHelper   = LabelApp + ".helper"
)

// ContainerName is the container of user uid: one per user per Docker
// daemon.
func ContainerName(uid int) string { return "agent-display-" + strconv.Itoa(uid) }

// spec is the container to run.
type spec struct {
	Name  string
	Image string
	// User is "uid:gid"; Home the user's home directory, mounted at the
	// same path and the container's HOME.
	User string
	Home string
	// Mounts are the directories mounted at the same path, Home first.
	Mounts []string
	Grace  time.Duration
	// TZ is this machine's time zone (hostTZ), the container's default
	// for every program; "" leaves UTC.
	TZ string
	// Helper is the helper binary to copy in; HelperPath its path inside.
	Helper     helperbin.Helper
	HelperPath string
	// UserName is the name the container's /etc/passwd gives User's uid
	// (addUser).
	UserName string
	// ID is the running container's ID, which ensureContainer sets.
	ID string
}

// settingsHash is the first 16 hex digits of the SHA-256 of the
// settings that need a new container when they change.
func (s spec) settingsHash() string {
	h := sha256.New()
	fmt.Fprintf(h, "v1\x00%s\x00%s\x00%s\x00%s\x00%s\x00", s.Name, s.Image, s.User, s.Home, s.Grace)
	for _, m := range s.Mounts {
		fmt.Fprintf(h, "%s\x00", m)
	}
	if s.TZ != "" {
		fmt.Fprintf(h, "tz\x00%s\x00", s.TZ)
	}
	if s.UserName != "" {
		fmt.Fprintf(h, "username\x00%s\x00", s.UserName)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// createArgs is the docker create command line.
//
// --rm removes the container when it stops; --init puts docker's init
// first, so orphans of the programs are reaped; --net=host puts every
// X server's VNC port and the browser's CDP port on this machine's
// loopback (on Docker Desktop and OrbStack, forwarded from their VM).
// --shm-size: Chromium and Xvnc need more than 64 MB of /dev/shm.
// seccomp=unconfined lets Chromium create the user namespaces of its
// sandbox, which docker's default profile refuses; the alternative,
// --no-sandbox, would give a compromised renderer the user's files.
// Everything runs as the host user (--user), so files in the mounts
// keep their owner.
func (s spec) createArgs() []string {
	args := []string{"create", "--rm", "--init", "--name", s.Name,
		"--net=host", "--shm-size=1g", "--security-opt", "seccomp=unconfined",
		"--user", s.User, "--workdir", "/", "--env", "HOME=" + s.Home,
		"--label", LabelApp + "=1",
		"--label", LabelImage + "=" + s.Image,
		"--label", LabelSettings + "=" + s.settingsHash(),
		"--label", LabelHelper + "=" + s.Helper.Hash,
	}
	if s.TZ != "" {
		args = append(args, "--env", "TZ="+s.TZ)
	}
	for _, m := range s.Mounts {
		args = append(args, "--mount", "type=bind,source="+m+",target="+m)
	}
	return append(args, s.Image, s.HelperPath, "helper", "container", "--grace", s.Grace.String())
}

// hostTZ is this machine's time zone as a tz database name: TZ when set
// (without a leading ':'), else the zone /etc/localtime links to. macOS
// leaves TZ unset and links /etc/localtime to
// /var/db/timezone/zoneinfo/<zone>; Linux to /usr/share/zoneinfo/<zone>.
// "" when neither says.
func hostTZ(getenv func(string) string, readlink func(string) (string, error)) string {
	if tz := strings.TrimPrefix(getenv("TZ"), ":"); tz != "" && !strings.HasPrefix(tz, "/") {
		return tz
	}
	l, err := readlink("/etc/localtime")
	if err != nil {
		return ""
	}
	_, zone, ok := strings.Cut(l, "zoneinfo/")
	if !ok || zone == "" || strings.Contains(zone, "..") {
		return ""
	}
	return zone
}

// addUser gives the user's uid and gid entries in the created (not yet
// started) container's /etc/passwd and /etc/group, with the home
// directory at Home. Without them dbus-daemon can't look up its own uid
// and drops every client, so the session's bus doesn't work, and whoami,
// ssh and git fail. The files are read from the image and written back
// with docker cp, root-owned and mode 0644 as before, so the user can't
// change them.
func addUser(ctx context.Context, c *client, s spec) error {
	uid, gid, ok := strings.Cut(s.User, ":")
	if !ok {
		return fmt.Errorf("bad container user %q", s.User)
	}
	files := map[string][]byte{}
	for _, name := range []string{"passwd", "group"} {
		out, err := c.run(ctx, nil, "cp", s.Name+":/etc/"+name, "-")
		if err != nil {
			return fmt.Errorf("reading the container's /etc/%s: %w", name, err)
		}
		b, err := fileFromTar(out)
		if err != nil {
			return fmt.Errorf("reading the container's /etc/%s: %w", name, err)
		}
		files[name] = b
	}
	passwd, group := withUser(files["passwd"], files["group"], s.UserName, uid, gid, s.Home)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range []struct {
		name string
		data []byte
	}{{"passwd", passwd}, {"group", group}} {
		tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)})
		tw.Write(f.data)
	}
	tw.Close()
	if _, err := c.run(ctx, &buf, "cp", "-", s.Name+":/etc"); err != nil {
		return fmt.Errorf("writing the container's /etc/passwd: %w", err)
	}
	return nil
}

// fileFromTar returns the first regular file of a tar stream.
func fileFromTar(b []byte) ([]byte, error) {
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 1<<20))
		}
	}
}

// withUser returns passwd and group with entries for uid and gid added
// where missing. The user is called name, or user<uid> when name is
// unusable or taken; the group gets the user's name too.
func withUser(passwd, group []byte, name, uid, gid, home string) ([]byte, []byte) {
	names := func(b []byte) (map[string]bool, map[string]bool) {
		byName, byID := map[string]bool{}, map[string]bool{}
		for line := range strings.SplitSeq(string(b), "\n") {
			f := strings.Split(line, ":")
			if len(f) >= 3 {
				byName[f[0]] = true
				byID[f[2]] = true
			}
		}
		return byName, byID
	}
	add := func(b []byte, line string) []byte {
		if len(b) > 0 && b[len(b)-1] != '\n' {
			b = append(b, '\n')
		}
		return append(b, line+"\n"...)
	}
	pNames, pIDs := names(passwd)
	gNames, gIDs := names(group)
	if !validUserName(name) || pNames[name] || gNames[name] {
		name = "user" + uid
	}
	if !pIDs[uid] {
		passwd = add(bytes.Clone(passwd), name+":x:"+uid+":"+gid+"::"+home+":/bin/bash")
	}
	if !gIDs[gid] {
		group = add(bytes.Clone(group), name+":x:"+gid+":")
	}
	return passwd, group
}

// validUserName reports whether s is a portable user name.
func validUserName(s string) bool {
	if s == "" || len(s) > 32 || s[0] == '-' {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// helperTar is a tar stream with the helper binary as BinaryName(hash),
// for `docker cp - CONTAINER:BinDir`.
func helperTar(h helperbin.Helper) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: helper.BinaryName(h.Hash), Mode: 0o755, Size: int64(len(h.Data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)})
	tw.Write(h.Data)
	tw.Close()
	return buf.Bytes()
}

// containerState is what inspect reports of the container.
type containerState struct {
	Exists   bool
	ID       string
	Running  bool
	Status   string
	Settings string
	// Home is the container's HOME; Mounts its bind mounts at the same
	// path as their source, in inspect's order.
	Home   string
	Mounts []string
}

func inspectContainer(ctx context.Context, c *client, name string) (containerState, error) {
	out, err := c.run(ctx, nil, "container", "inspect", name)
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && strings.Contains(strings.ToLower(ce.stderr), "no such") {
			return containerState{}, nil
		}
		return containerState{}, err
	}
	return parseInspect(out)
}

// parseInspect reads `docker container inspect NAME`.
func parseInspect(out []byte) (containerState, error) {
	var in []struct {
		ID    string `json:"Id"`
		State struct {
			Running bool
			Status  string
		}
		Config struct {
			Env    []string
			Labels map[string]string
		}
		Mounts []struct {
			Type, Source, Destination string
		}
	}
	if err := json.Unmarshal(out, &in); err != nil || len(in) != 1 {
		return containerState{}, fmt.Errorf("docker container inspect printed %q", out)
	}
	ci := in[0]
	st := containerState{Exists: true, ID: ci.ID, Running: ci.State.Running, Status: ci.State.Status, Settings: ci.Config.Labels[LabelSettings]}
	for _, e := range ci.Config.Env {
		if v, ok := strings.CutPrefix(e, "HOME="); ok {
			st.Home = v
		}
	}
	for _, m := range ci.Mounts {
		if m.Type == "bind" && m.Source == m.Destination {
			st.Mounts = append(st.Mounts, m.Destination)
		}
	}
	return st, nil
}

// actual is s with the home directory and mounts of the container st,
// which was created with other settings: the session works with the
// directories the container has, not those configured now.
func (s spec) actual(st containerState) spec {
	if st.Home != "" {
		s.Home = st.Home
	}
	mounts := []string{}
	if slices.Contains(st.Mounts, s.Home) {
		mounts = append(mounts, s.Home)
	}
	for _, m := range st.Mounts {
		if m != s.Home {
			mounts = append(mounts, m)
		}
	}
	s.Mounts = mounts
	return s
}

// helperStatus runs `helper status` in the running container.
func helperStatus(ctx context.Context, c *client, s spec) (helper.Status, error) {
	var st helper.Status
	out, err := c.run(ctx, nil, "exec", "-u", s.User, s.Name, s.HelperPath, "helper", "status")
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(out, &st)
}

// copyHelper puts s's helper into the container unless it is there with
// its full size: an interrupted docker cp leaves a short file under the
// final name, which is copied over. The name has the binary's hash, so
// a file of the right size is the right binary.
func copyHelper(ctx context.Context, c *client, s spec) error {
	out, err := c.run(ctx, nil, "exec", "-u", s.User, s.Name, "stat", "-c", "%s", s.HelperPath)
	if err == nil && strings.TrimSpace(string(out)) == strconv.Itoa(len(s.Helper.Data)) {
		return nil
	}
	if _, err := c.run(ctx, bytes.NewReader(helperTar(s.Helper)), "cp", "-", s.Name+":"+path.Dir(s.HelperPath)); err != nil {
		return fmt.Errorf("copying the helper into the container: %w", err)
	}
	return nil
}

// waitGone waits up to limit for the container to disappear.
func waitGone(ctx context.Context, c *client, name string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		st, err := inspectContainer(ctx, c, name)
		if err != nil {
			return err
		}
		if !st.Exists {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the container %s did not go away within %v", name, limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// removeContainer removes the container, running or not, and waits for
// it to be gone.
func removeContainer(ctx context.Context, c *client, name string) error {
	if _, err := c.run(ctx, nil, "rm", "-f", name); err != nil {
		var ce *cliError
		if !errors.As(err, &ce) || !strings.Contains(strings.ToLower(ce.stderr), "no such") {
			return err
		}
	}
	return waitGone(ctx, c, name, 30*time.Second)
}

// ensureContainer makes sure the container runs with s's helper in it:
// it reuses a running container with the same settings, recreates one
// with other settings that no session uses (and warns and reuses one
// that sessions use), waits out one that is stopping, and creates one
// when there is none. It returns the spec the session works with: s, or
// for a reused container with other settings, s with that container's
// home directory and mounts (spec.actual); either with ID set. created
// says whether it made a new container.
func ensureContainer(ctx context.Context, c *client, s spec, warn io.Writer) (spec, bool, error) {
	for range 4 {
		st, err := inspectContainer(ctx, c, s.Name)
		if err != nil {
			return s, false, err
		}
		switch {
		case st.Exists && st.Running:
			if err := copyHelper(ctx, c, s); err != nil {
				return s, false, err
			}
			hs, err := helperStatus(ctx, c, s)
			if err != nil {
				return s, false, fmt.Errorf("asking the container's helper: %w", err)
			}
			if hs.Closing {
				// It stops by itself in a moment (--rm removes it).
				if err := waitGone(ctx, c, s.Name, 30*time.Second); err != nil {
					return s, false, err
				}
				continue
			}
			used := s
			used.ID = st.ID
			if st.Settings == s.settingsHash() {
				return used, false, nil
			}
			if hs.Displays > 0 {
				fmt.Fprintf(warn, "agent-display: the container %s was started with other settings (another image or other mounts) and is in use (desktops: %d); using it as it is until they end\n", s.Name, hs.Displays)
				return used.actual(st), false, nil
			}
			if err := removeContainer(ctx, c, s.Name); err != nil {
				return s, false, err
			}
		case st.Exists:
			if err := removeContainer(ctx, c, s.Name); err != nil {
				return s, false, err
			}
		default:
			out, err := c.run(ctx, nil, s.createArgs()...)
			if err != nil {
				return s, false, fmt.Errorf("creating the container: %w", err)
			}
			used := s
			used.ID = strings.TrimSpace(string(out))
			if err := copyHelper(ctx, c, s); err != nil {
				removeContainer(context.Background(), c, s.Name)
				return s, false, err
			}
			if err := addUser(ctx, c, s); err != nil {
				removeContainer(context.Background(), c, s.Name)
				return s, false, err
			}
			if _, err := c.run(ctx, nil, "start", s.Name); err != nil {
				removeContainer(context.Background(), c, s.Name)
				return s, false, fmt.Errorf("starting the container: %w", err)
			}
			return used, true, nil
		}
	}
	return s, false, fmt.Errorf("the container %s kept changing while it was being set up", s.Name)
}

// replaced reports whether the container used was removed or stopped,
// or another one took its name, since ensureContainer returned it. A
// session that starts with other settings removes a container without
// displays under docker.lock, and a session that ensured it before
// registers its display only later, outside the lock; Start then starts
// over, as for a container that is stopping.
func replaced(ctx context.Context, c *client, used spec) bool {
	st, err := inspectContainer(ctx, c, used.Name)
	return err == nil && (!st.Exists || !st.Running || st.ID != used.ID)
}
