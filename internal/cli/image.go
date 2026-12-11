package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/richard-cutler/agent-display/internal/backend/docker"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// cmdImage is `image path|diff|reset|build|status`: the Docker
// backend's desktop image and the Dockerfile in the config directory it
// is built from (docker.EnsureDockerfile).
func cmdImage(a *app, args []string) error {
	usage := "path | diff | reset [--yes] | build [--no-cache] | status [--json]"
	if len(args) == 0 {
		return usageErrorf("image: no subcommand (usage: agent-display image %s)", usage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Fprintln(a.stdout, "usage: agent-display image "+usage)
		fmt.Fprintln(a.stdout, imageHelp)
		return nil
	case "path":
		return imagePath(a, rest)
	case "diff":
		return imageDiff(a, rest)
	case "reset":
		return imageReset(a, rest)
	case "build":
		return imageBuild(a, rest)
	case "status":
		return imageStatus(a, rest)
	}
	return usageErrorf("image: unknown subcommand %q (usage: agent-display image %s)", sub, usage)
}

const imageHelp = `
The Docker backend builds its desktop image from the Dockerfile in the
config directory, created from the official one on first use and never
overwritten. Edit it to add packages; the next session (or image build)
builds the changed file.

  path    print the Dockerfile's path, creating it if missing
  diff    show how it differs from this binary's official Dockerfile
  reset   replace it with the official one, keeping Dockerfile.bak
  build   build the image now (--no-cache rebuilds every layer)
  status  the Dockerfile, its image tag, whether it is built, drift`

func imagePath(a *app, args []string) error {
	f := a.flags("image path", "")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	p, err := a.rawPaths()
	if err != nil {
		return err
	}
	d, err := docker.EnsureDockerfile(p)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.stdout, d.Path)
	return err
}

// imageDiff prints the unified diff from the user's Dockerfile to the
// official one. Like diff(1) it exits 1 when they differ.
func imageDiff(a *app, args []string) error {
	f := a.flags("image diff", "")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	p, err := a.rawPaths()
	if err != nil {
		return err
	}
	d, err := docker.ReadDockerfile(p)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(a.stderr, "agent-display: %s does not exist yet; the first Docker session creates it from the official Dockerfile\n", docker.DockerfilePath(p))
		return nil
	}
	if err != nil {
		return err
	}
	out := docker.DiffDockerfile(d)
	if out == "" {
		return nil
	}
	fmt.Fprint(a.stdout, out)
	return &proto.ExitError{Code: proto.ExitFailure}
}

func imageReset(a *app, args []string) error {
	f := a.flags("image reset", "[--yes]")
	var yes bool
	f.BoolVar(&yes, "yes", false, "replace the file without asking")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	p, err := a.rawPaths()
	if err != nil {
		return err
	}
	path := docker.DockerfilePath(p)
	if d, err := docker.ReadDockerfile(p); err == nil && docker.DiffDockerfile(d) == "" {
		fmt.Fprintf(a.stdout, "%s is already the official Dockerfile\n", path)
		_, err := docker.EnsureDockerfile(p)
		return err
	}
	if !yes {
		if !terminal(a.stdin) {
			return usageErrorf("image reset: stdin is not a terminal; pass --yes to replace %s", path)
		}
		fmt.Fprintf(a.stderr, "Replace %s with the official Dockerfile? The current file is kept as Dockerfile.bak. [y/N] ", path)
		line, _ := bufio.NewReader(a.stdin).ReadString('\n')
		if ans := strings.ToLower(strings.TrimSpace(line)); ans != "y" && ans != "yes" {
			return proto.Exitf(proto.ExitFailure, "image reset: not replaced")
		}
	}
	backup, err := docker.ResetDockerfile(p)
	if err != nil {
		return err
	}
	if backup != "" {
		fmt.Fprintf(a.stdout, "replaced %s with the official Dockerfile; the previous file is %s\n", path, backup)
	} else {
		fmt.Fprintf(a.stdout, "created %s from the official Dockerfile\n", path)
	}
	return nil
}

func imageBuild(a *app, args []string) error {
	f := a.flags("image build", "[--no-cache]")
	var noCache bool
	f.BoolVar(&noCache, "no-cache", false, "rebuild every layer and pull the base image again")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	p, err := a.rawPaths()
	if err != nil {
		return err
	}
	tag, err := docker.BuildImage(a.ctx, a.environ, p, noCache, a.stderr)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(a.stdout, tag)
	return err
}

// imageStatusJSON is `image status --json`.
type imageStatusJSON struct {
	Dockerfile string `json:"dockerfile"`
	// Exists is false until the first session or `image path` creates
	// the file; the hash and tag are then the official file's.
	Exists bool   `json:"exists"`
	Hash   string `json:"hash"`
	Tag    string `json:"tag"`
	// Built is null when Docker can't be asked (Error says why).
	Built   *bool  `json:"built"`
	Version string `json:"version,omitempty"`
	// Usable is false when the backend refuses the built image.
	Usable bool   `json:"usable"`
	Drift  bool   `json:"drift"`
	Error  string `json:"error,omitempty"`
}

func imageStatus(a *app, args []string) error {
	f := a.flags("image status", "[--json]")
	var asJSON bool
	f.BoolVar(&asJSON, "json", false, "print as JSON")
	pos, err := f.parse(args)
	if err != nil {
		return err
	}
	if err := f.nargs(pos, 0, 0); err != nil {
		return err
	}
	p, err := a.rawPaths()
	if err != nil {
		return err
	}
	st, err := docker.Status(a.ctx, a.environ, p)
	if err != nil {
		return err
	}
	d := st.Dockerfile
	j := imageStatusJSON{Dockerfile: d.Path, Exists: st.Exists, Hash: d.Hash(), Tag: st.Tag, Version: st.Version,
		Usable: st.Built && st.VersionErr == nil, Drift: st.Exists && d.Drift()}
	switch {
	case st.BuiltErr != nil:
		j.Error = st.BuiltErr.Error()
	case st.VersionErr != nil:
		j.Error = st.VersionErr.Error()
	}
	if st.BuiltErr == nil {
		j.Built = &st.Built
	}
	if asJSON {
		return json.NewEncoder(a.stdout).Encode(j)
	}
	w := a.stdout
	if st.Exists {
		fmt.Fprintf(w, "dockerfile  %s\n", d.Path)
	} else {
		fmt.Fprintf(w, "dockerfile  %s (not created yet; the first Docker session creates it from the official one)\n", d.Path)
	}
	fmt.Fprintf(w, "image       %s\n", st.Tag)
	switch {
	case st.BuiltErr != nil:
		fmt.Fprintf(w, "built       unknown: %v\n", st.BuiltErr)
	case !st.Built:
		fmt.Fprintln(w, "built       no; the first Docker session or `agent-display image build` builds it")
	case st.VersionErr != nil:
		fmt.Fprintf(w, "built       yes, but refused: %v\n", st.VersionErr)
	default:
		fmt.Fprintf(w, "built       yes (image version %s)\n", st.Version)
	}
	if j.Drift {
		fmt.Fprintln(w, "official    "+d.DriftWarning())
	} else {
		fmt.Fprintln(w, "official    no changes since the file was created or reset")
	}
	return nil
}
