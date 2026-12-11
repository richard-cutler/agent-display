package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/richard-cutler/agent-display/docker/desktop"
	"github.com/richard-cutler/agent-display/internal/paths"
)

// The desktop image is built from the user's own Dockerfile in the
// config directory, which agent-display seeds from the official one
// (docker/desktop/Dockerfile, embedded) and never overwrites. Next to
// it, Dockerfile.seed holds the SHA-256 of the official Dockerfile it
// was seeded from or last reset to, so that a newer binary with a
// changed official Dockerfile can say so (Drift). `image reset` keeps
// the replaced file as Dockerfile.bak.
const (
	dockerfileName = "Dockerfile"
	seedName       = "Dockerfile.seed"
	backupName     = "Dockerfile.bak"
	// maxDockerfile bounds the user's Dockerfile.
	maxDockerfile = 1 << 20
)

// DockerfilePath is the user's Dockerfile.
func DockerfilePath(p paths.Paths) string { return filepath.Join(p.Config, dockerfileName) }

func seedPath(p paths.Paths) string   { return filepath.Join(p.Config, seedName) }
func backupPath(p paths.Paths) string { return filepath.Join(p.Config, backupName) }

// fullHash is the hex SHA-256 of b.
func fullHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// OfficialHash is the hex SHA-256 of the official Dockerfile in this
// binary.
func OfficialHash() string { return fullHash(desktop.Dockerfile) }

// Dockerfile is the user's Dockerfile.
type Dockerfile struct {
	Path    string
	Content []byte
	// Seed is the SHA-256 of the official Dockerfile the file was seeded
	// from or last reset to; "" when Dockerfile.seed is missing.
	Seed string
	// Seeded is set when the call that returned it created the file.
	Seeded bool
}

func (d Dockerfile) source() imageSource {
	return imageSource{Dockerfile: d.Content, Origin: d.Path}
}

// Hash is the first 12 hex digits of the file's SHA-256.
func (d Dockerfile) Hash() string { return d.source().Hash() }

// Tag is the image the file builds.
func (d Dockerfile) Tag() string { return d.source().Tag() }

// Drift reports whether the official Dockerfile changed since the file
// was seeded from it. Without a seed record it compares the file with
// the official one.
func (d Dockerfile) Drift() bool {
	if d.Seed != "" {
		return d.Seed != OfficialHash()
	}
	return !bytes.Equal(d.Content, desktop.Dockerfile)
}

// DriftWarning is the one line printed at session start and by doctor
// when Drift is set.
func (d Dockerfile) DriftWarning() string {
	return fmt.Sprintf("the official desktop Dockerfile changed since %s was seeded from it; `agent-display image diff` shows the changes, `agent-display image reset` takes them (keeping a backup)", d.Path)
}

// ReadDockerfile reads the user's Dockerfile without creating it; a
// missing file is an error that wraps fs.ErrNotExist.
func ReadDockerfile(p paths.Paths) (Dockerfile, error) {
	path := DockerfilePath(p)
	b, err := paths.ReadConfigFile(path, maxDockerfile)
	if err != nil {
		return Dockerfile{}, err
	}
	d := Dockerfile{Path: path, Content: b}
	if s, err := paths.ReadConfigFile(seedPath(p), 4096); err == nil {
		d.Seed = strings.TrimSpace(string(s))
	}
	return d, nil
}

// EnsureDockerfile seeds the user's Dockerfile from the official one if
// it is missing, then reads it. A file that equals the official one gets
// its seed record brought up to date, so a user who copied the new
// official file in by hand isn't warned again.
func EnsureDockerfile(p paths.Paths) (Dockerfile, error) {
	if p.Config == "" {
		return Dockerfile{}, errors.New("no config directory")
	}
	seeded, err := seedDockerfile(p)
	if err != nil {
		return Dockerfile{}, fmt.Errorf("creating %s: %w", DockerfilePath(p), err)
	}
	d, err := ReadDockerfile(p)
	if err != nil {
		return Dockerfile{}, err
	}
	d.Seeded = seeded
	if bytes.Equal(d.Content, desktop.Dockerfile) && d.Seed != OfficialHash() {
		if err := writeSeed(p); err == nil {
			d.Seed = OfficialHash()
		}
	}
	return d, nil
}

// seedDockerfile writes the official Dockerfile to the user's path
// unless a file is there. The file appears whole or not at all: it is
// written to a temporary file and linked into place, which fails if
// another process created it first.
func seedDockerfile(p paths.Paths) (bool, error) {
	path := DockerfilePath(p)
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err := os.MkdirAll(p.Config, 0o700); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(p.Config, "."+dockerfileName+".tmp-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_, err = f.Write(desktop.Dockerfile)
	if err == nil {
		err = f.Chmod(0o644)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, writeSeed(p)
}

func writeSeed(p paths.Paths) error {
	return paths.WriteFileAtomic(seedPath(p), []byte(OfficialHash()+"\n"), 0o644)
}

// ResetDockerfile replaces the user's Dockerfile with the official one,
// first copying the current file to Dockerfile.bak. It returns the
// backup's path, "" when there was no file to keep.
func ResetDockerfile(p paths.Paths) (string, error) {
	if p.Config == "" {
		return "", errors.New("no config directory")
	}
	if err := os.MkdirAll(p.Config, 0o700); err != nil {
		return "", err
	}
	backup := ""
	old, err := paths.ReadConfigFile(DockerfilePath(p), maxDockerfile)
	switch {
	case err == nil:
		if err := paths.WriteFileAtomic(backupPath(p), old, 0o644); err != nil {
			return "", fmt.Errorf("keeping a backup: %w", err)
		}
		backup = backupPath(p)
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	if err := paths.WriteFileAtomic(DockerfilePath(p), desktop.Dockerfile, 0o644); err != nil {
		return backup, err
	}
	return backup, writeSeed(p)
}

// DiffDockerfile is a unified diff from the user's Dockerfile to the
// official one; "" when they are the same.
func DiffDockerfile(d Dockerfile) string {
	return unifiedDiff(d.Content, desktop.Dockerfile, d.Path, "official Dockerfile (agent-display "+officialLabel()+")", 3)
}

// officialLabel names the official Dockerfile by its hash.
func officialLabel() string { return "sha256 " + OfficialHash()[:12] }

// BuildImage builds the image from the user's Dockerfile (seeding it if
// missing) now, even if it exists, streaming docker's output to out. It
// returns the tag.
func BuildImage(ctx context.Context, env []string, p paths.Paths, noCache bool, out io.Writer) (string, error) {
	d, err := EnsureDockerfile(p)
	if err != nil {
		return "", err
	}
	path, err := findDocker(env)
	if err != nil {
		return "", err
	}
	c := &client{path: path, env: env}
	if _, err := (&Backend{}).preflight(ctx, c); err != nil {
		return "", err
	}
	src := d.source()
	if err := buildImage(ctx, c, src, noCache, out, ""); err != nil {
		return "", err
	}
	if _, err := imageVersion(ctx, c, src); err != nil {
		return src.Tag(), err
	}
	return src.Tag(), nil
}

// ImageState is what `image status` reports.
type ImageState struct {
	Dockerfile Dockerfile
	// Exists is false when the user's Dockerfile isn't there yet; the
	// rest then describes the official one, which the first session
	// seeds.
	Exists bool
	Tag    string
	// Built says whether the image exists; BuiltErr why that isn't known
	// (Docker not usable).
	Built    bool
	BuiltErr error
	// Version is the image's version label; VersionErr says why the
	// backend refuses the image.
	Version    string
	VersionErr error
}

// Status describes the user's Dockerfile and its image without
// creating or building anything.
func Status(ctx context.Context, env []string, p paths.Paths) (ImageState, error) {
	var st ImageState
	d, err := ReadDockerfile(p)
	switch {
	case err == nil:
		st.Exists = true
	case errors.Is(err, fs.ErrNotExist):
		d = Dockerfile{Path: DockerfilePath(p), Content: desktop.Dockerfile, Seed: OfficialHash()}
	default:
		return st, err
	}
	st.Dockerfile, st.Tag = d, d.Tag()
	path, err := findDocker(env)
	if err != nil {
		st.BuiltErr = err
		return st, nil
	}
	c := &client{path: path, env: env}
	if _, err := (&Backend{}).preflight(ctx, c); err != nil {
		st.BuiltErr = err
		return st, nil
	}
	v, found, err := inspectImage(ctx, c, st.Tag)
	if err != nil {
		st.BuiltErr = err
		return st, nil
	}
	st.Built, st.Version = found, v
	if found {
		st.VersionErr = checkVersion(d.source(), v)
	}
	return st, nil
}

// DoctorImage is the doctor line about the user's Dockerfile: the drift
// warning, or "" when there is nothing to say.
func DoctorImage(p paths.Paths) string {
	d, err := ReadDockerfile(p)
	if err != nil || !d.Drift() {
		return ""
	}
	return d.DriftWarning()
}
