// Package docker is the Docker backend: the X servers of a user's
// sessions run in one container per user per Docker daemon, which the
// first session starts and which stops a grace period after the last
// session ends. The session process, the CLI and the dashboard stay on
// this machine.
//
// Start, in order: check the docker CLI and daemon (UnusableError says
// what is wrong and how to fix it), pick the helper binary for the
// daemon's architecture (package helperbin), read the user's Dockerfile
// (seeding it, and warning when the official one changed; see
// dockerfile.go), then under docker.lock in the runtime directory build
// the desktop image if missing and check its version label
// (ensureImage), create or reuse the container (ensureContainer) with
// the helper copied in, and on a new container check that its ports
// reach this machine (probeHostNetwork). Then it starts the session's
// `helper display` (package helper) with a long-lived docker exec, and
// returns once Xvnc's port answers VNC authentication from here.
//
// Starts that fail after the preflight back off like the dashboard's
// spawn: the failure is recorded in the runtime directory, and sessions
// starting within the backoff fail at once with the same error, unless
// the image or the settings changed.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/richard-cutler/agent-display/internal/backend"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helper"
	"github.com/richard-cutler/agent-display/internal/backend/docker/helperbin"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
)

// Backend is the Docker backend.
type Backend struct {
	cfg config.Config
	p   paths.Paths
	// image is the Dockerfile source; the zero value means the user's
	// Dockerfile (imageSource).
	image imageSource
	// env is the docker CLI's environment; nil means os.Environ().
	env []string
	// getenv reads helperbin.EnvBinary; nil means os.Getenv.
	getenv func(string) string
	// name is the container's name; "" means ContainerName. Tests use
	// their own container.
	name string
}

var (
	_ backend.Backend     = (*Backend)(nil)
	_ backend.Display     = (*display)(nil)
	_ backend.BrowserHost = (*display)(nil)
)

// EnvContainer, when set, names the container in place of
// ContainerName, so that integration tests of whole sessions use a
// container of their own.
const EnvContainer = "AGENT_DISPLAY_DOCKER_CONTAINER"

// New returns the Docker backend for a user's configuration and paths.
func New(cfg config.Config, p paths.Paths) *Backend {
	return &Backend{cfg: cfg, p: p, name: os.Getenv(EnvContainer)}
}

// Lock and failure record in the runtime directory.
func (b *Backend) lockPath() string   { return filepath.Join(b.p.Runtime, "docker.lock") }
func (b *Backend) failedPath() string { return filepath.Join(b.p.Runtime, "docker-start-failed") }

// Backoff after a failed container start or image build.
var (
	minBackoff = 30 * time.Second
	maxBackoff = 5 * time.Minute
)

// startFailure is the content of docker-start-failed.
type startFailure struct {
	At      time.Time     `json:"at"`
	Backoff time.Duration `json:"backoff"`
	// Key is the image tag and settings hash the start failed with.
	Key string `json:"key"`
	Err string `json:"err"`
}

// startRetries is how often Start starts over when the container
// stopped under it.
const startRetries = 3

// Start brings up a display in the container; see the package comment.
func (b *Backend) Start(ctx context.Context, o backend.StartOptions) (backend.Display, error) {
	if o.Width < 1 || o.Height < 1 || o.Width > 8192 || o.Height > 8192 {
		return nil, fmt.Errorf("bad desktop size %dx%d", o.Width, o.Height)
	}
	if !filepath.IsAbs(o.Dir) {
		return nil, fmt.Errorf("session directory %q is not absolute", o.Dir)
	}
	if o.DisplayBase < 1 {
		o.DisplayBase = 100
	}
	logw := o.Log
	if logw == nil {
		logw = io.Discard
	}
	env := b.env
	if env == nil {
		env = os.Environ()
	}
	getenv := b.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	path, err := findDocker(env)
	if err != nil {
		return nil, err
	}
	c := &client{path: path, env: env}
	srv, err := b.preflight(ctx, c)
	if err != nil {
		return nil, err
	}
	hb, err := helperbin.For(srv.Arch, getenv)
	if err != nil {
		return nil, err
	}
	img, err := b.imageSource(logw)
	if err != nil {
		return nil, err
	}
	s, err := b.spec(hb, img)
	if err != nil {
		return nil, err
	}
	for attempt := 0; ; attempt++ {
		used, err := b.ensure(ctx, c, srv, s, img, logw)
		if err != nil {
			return nil, err
		}
		d, err := b.startDisplay(ctx, c, srv, used, o)
		if err != nil && attempt < startRetries && ctx.Err() == nil &&
			(errors.Is(err, errClosing) || replaced(ctx, c, used)) {
			continue
		}
		return d, err
	}
}

// imageSource is the Dockerfile to build the image from: b.image when
// set (tests), else the user's Dockerfile in the config directory,
// seeded on first use. A drifted Dockerfile gets its one-line warning
// in log, which is the session log and the session command's stderr.
func (b *Backend) imageSource(log io.Writer) (imageSource, error) {
	if b.image.Dockerfile != nil {
		return b.image, nil
	}
	if b.p.Config == "" {
		return defaultImageSource(), nil
	}
	d, err := EnsureDockerfile(b.p)
	if err != nil {
		return imageSource{}, err
	}
	if d.Seeded {
		fmt.Fprintf(log, "agent-display: created %s from the official desktop Dockerfile; edit it to change the desktop image\n", d.Path)
	}
	if d.Drift() {
		fmt.Fprintln(log, "agent-display: "+d.DriftWarning())
	}
	return d.source(), nil
}

// spec is the container for this user and configuration.
func (b *Backend) spec(hb helperbin.Helper, img imageSource) (spec, error) {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) || filepath.Clean(home) == "/" {
		return spec{}, fmt.Errorf("the Docker backend mounts your home directory, and HOME (%q) is not usable", home)
	}
	home = filepath.Clean(home)
	mounts := []string{home}
	for _, m := range b.cfg.Docker.Mounts {
		m = filepath.Clean(m)
		if !slices.Contains(mounts, m) {
			mounts = append(mounts, m)
		}
	}
	name := b.name
	if name == "" {
		name = ContainerName(os.Getuid())
	}
	return spec{
		Name: name, Image: img.Tag(),
		User:   strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
		Home:   home,
		Mounts: mounts, Grace: b.cfg.Docker.Grace.Duration,
		TZ:       hostTZ(os.Getenv, os.Readlink),
		UserName: hostUserName(),
		Helper:   hb, HelperPath: filepath.Join(helper.BinDir, helper.BinaryName(hb.Hash)),
	}, nil
}

// hostUserName is this user's login name, for the container's
// /etc/passwd: from the user database, else $USER (a build without cgo
// on macOS can't read the directory service).
func hostUserName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return os.Getenv("USER")
}

// ensure makes the image and the container ready, under docker.lock and
// the backoff, and returns the spec of the container to use
// (ensureContainer).
func (b *Backend) ensure(ctx context.Context, c *client, srv server, s spec, img imageSource, logw io.Writer) (spec, error) {
	if err := b.p.EnsureRuntime(); err != nil {
		return s, err
	}
	key := s.Image + " " + s.settingsHash()
	if err := b.blocked(key, time.Now()); err != nil {
		return s, err
	}
	lock, err := lockCtx(ctx, b.lockPath())
	if err != nil {
		return s, err
	}
	defer lock.Unlock()
	// Another session may have failed while this one waited.
	if err := b.blocked(key, time.Now()); err != nil {
		return s, err
	}
	err = ensureImage(ctx, c, img, logw)
	used, created := s, false
	if err == nil {
		used, created, err = ensureContainer(ctx, c, s, logw)
	}
	if err == nil && created {
		if perr := b.probeHostNetwork(ctx, c, srv, s.Name, s.User, s.HelperPath); perr != nil {
			removeContainer(context.Background(), c, s.Name)
			return s, perr
		}
	}
	if err != nil {
		var ue *UnusableError
		if ctx.Err() == nil && !errors.As(err, &ue) {
			b.recordFailure(key, err, time.Now())
		}
		return s, err
	}
	os.Remove(b.failedPath())
	return used, nil
}

// blocked returns the recorded failure's error while its backoff runs
// for the same key.
func (b *Backend) blocked(key string, now time.Time) error {
	raw, err := paths.ReadFileNoFollow(b.failedPath(), 16<<10)
	if err != nil {
		return nil
	}
	var f startFailure
	if json.Unmarshal(raw, &f) != nil || f.Key != key {
		return nil
	}
	until := f.At.Add(f.Backoff)
	if now.Before(until) && !now.Before(f.At) {
		return fmt.Errorf("the Docker container failed to start at %s (%s); not trying again until %s", f.At.Format(time.TimeOnly), f.Err, until.Format(time.TimeOnly))
	}
	return nil
}

// recordFailure doubles the backoff for key.
func (b *Backend) recordFailure(key string, err error, now time.Time) {
	var f startFailure
	if raw, rerr := paths.ReadFileNoFollow(b.failedPath(), 16<<10); rerr == nil {
		json.Unmarshal(raw, &f)
	}
	if f.Key != key {
		f.Backoff = 0
	}
	nf := startFailure{At: now, Backoff: min(max(2*f.Backoff, minBackoff), maxBackoff), Key: key, Err: err.Error()}
	data, _ := json.Marshal(nf)
	paths.WriteFileAtomic(b.failedPath(), data, 0o600)
}

// lockCtx takes the flock at path, polling so that ctx can end the wait.
func lockCtx(ctx context.Context, path string) (*paths.Lock, error) {
	for {
		l, err := paths.TryLock(path)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, paths.ErrLocked) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// busyDisplays returns the display numbers from base on whose VNC or CDP
// port is taken on this machine, which a container in a VM can't see.
func busyDisplays(base, vncBase, cdpBase int) []int {
	var out []int
	for n := base; n < base+256; n++ {
		if !helper.PortFree(vncBase+n) || !helper.PortFree(cdpBase+n) {
			out = append(out, n)
		}
	}
	return out
}

// newLogger is the slog logger on w.
func newLogger(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }

// insideMounts reports whether dir is one of mounts or below one.
func insideMounts(dir string, mounts []string) bool {
	for _, m := range mounts {
		if rel, err := filepath.Rel(m, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			return true
		}
	}
	return false
}
