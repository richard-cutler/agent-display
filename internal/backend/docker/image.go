package docker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/richard-cutler/agent-display/docker/desktop"
)

// ImageRepo is the desktop image's repository; the tag is the first 12
// hex digits of the Dockerfile's SHA-256, so a changed Dockerfile builds
// a new image and an unchanged one is never rebuilt.
const ImageRepo = "agent-display-desktop"

// imageSource is the Dockerfile the desktop image is built from.
type imageSource struct {
	Dockerfile []byte
	// Origin says where it came from, for messages.
	Origin string
}

// defaultImageSource is the Dockerfile built into the binary
// (docker/desktop/Dockerfile).
func defaultImageSource() imageSource {
	return imageSource{Dockerfile: desktop.Dockerfile, Origin: "the built-in Dockerfile"}
}

// Hash is the first 12 hex digits of the Dockerfile's SHA-256.
func (s imageSource) Hash() string {
	sum := sha256.Sum256(s.Dockerfile)
	return hex.EncodeToString(sum[:6])
}

// Tag is the image's name.
func (s imageSource) Tag() string { return ImageRepo + ":" + s.Hash() }

// LabelImageVersion is the label in the Dockerfile (a LABEL line) that
// says which of agent-display's needs the image meets. MinImageVersion
// is the lowest version this binary accepts.
//
// The helper is copied into the container at every start, so it always
// matches the binary; what can fall behind is the image's software: the
// programs the helper runs (Xtigervnc, openbox, dbus-daemon, xdotool,
// xclip, Chromium) and the directories it expects. Raise
// MinImageVersion together with the official Dockerfile's label when
// the helper starts needing something an older image lacks. The label
// lives in the Dockerfile, not on the build command line, so a
// rebuild of a user's file that lacks the change doesn't pass.
const (
	LabelImageVersion = LabelApp + ".image-version"
	MinImageVersion   = 1
)

// ensureImage builds the image from src unless it exists, then checks
// its version label. The build's output goes to log line by line.
func ensureImage(ctx context.Context, c *client, src imageSource, log io.Writer) error {
	tag := src.Tag()
	_, found, err := inspectImage(ctx, c, tag)
	if err != nil {
		return err
	}
	if !found {
		fmt.Fprintf(log, "agent-display: building the desktop image %s from %s; the first build can take ten minutes or more\n", tag, src.Origin)
		if err := buildImage(ctx, c, src, false, log, "docker build: "); err != nil {
			return err
		}
	}
	_, err = imageVersion(ctx, c, src)
	return err
}

// buildImage runs docker build of src with its output to out, each line
// prefixed with prefix.
func buildImage(ctx context.Context, c *client, src imageSource, noCache bool, out io.Writer, prefix string) error {
	tag := src.Tag()
	args := []string{"build", "--progress=plain", "--tag", tag, "--label", LabelApp + ".dockerfile=" + src.Hash()}
	if noCache {
		args = append(args, "--no-cache", "--pull")
	}
	cmd := c.command(ctx, append(args, "-")...)
	cmd.Stdin = bytes.NewReader(src.Dockerfile)
	tail := &tailWriter{}
	w := io.MultiWriter(&prefixWriter{w: out, prefix: prefix}, tail)
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("building the desktop image %s from %s failed (%v); the end of its output: %s", tag, src.Origin, err, tail.String())
	}
	return nil
}

// inspectImage returns the version label of the image tag, and whether
// the image exists.
func inspectImage(ctx context.Context, c *client, tag string) (version string, found bool, err error) {
	out, err := c.run(ctx, nil, "image", "inspect", "--format", "{{index .Config.Labels \""+LabelImageVersion+"\"}}", tag)
	if err != nil {
		var ce *cliError
		if errors.As(err, &ce) && strings.Contains(strings.ToLower(ce.stderr), "no such") {
			return "", false, nil
		}
		return "", false, err
	}
	v := strings.TrimSpace(string(out))
	if v == "<no value>" {
		v = ""
	}
	return v, true, nil
}

// imageVersion reads src's built image's version label and refuses an
// image older than MinImageVersion.
func imageVersion(ctx context.Context, c *client, src imageSource) (string, error) {
	v, found, err := inspectImage(ctx, c, src.Tag())
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("the desktop image %s is missing after its build", src.Tag())
	}
	return v, checkVersion(src, v)
}

// checkVersion returns an *UnusableError for an image whose version
// label v is missing or below MinImageVersion.
func checkVersion(src imageSource, v string) error {
	n, err := strconv.Atoi(v)
	if err == nil && n >= MinImageVersion {
		return nil
	}
	have := "has no " + LabelImageVersion + " label"
	if v != "" {
		have = "has " + LabelImageVersion + "=" + v
	}
	return &UnusableError{
		Reason: fmt.Sprintf("the desktop image %s (built from %s) %s, and this agent-display needs version %d or later", src.Tag(), src.Origin, have, MinImageVersion),
		Fix:    "run `agent-display image diff` to see what the official Dockerfile changed, merge that into your Dockerfile or run `agent-display image reset`, then `agent-display image build`",
	}
}

// prefixWriter writes each complete line to w with prefix.
type prefixWriter struct {
	w      io.Writer
	prefix string
	buf    []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(p.buf[:i]), "\r")
		p.buf = p.buf[i+1:]
		if strings.TrimSpace(line) != "" {
			io.WriteString(p.w, p.prefix+line+"\n")
		}
	}
	if len(p.buf) > 64<<10 {
		io.WriteString(p.w, p.prefix+string(p.buf)+"\n")
		p.buf = p.buf[:0]
	}
	return len(b), nil
}

// tailWriter keeps the last 5 lines written.
type tailWriter struct{ lines []string }

func (t *tailWriter) Write(b []byte) (int, error) {
	for l := range strings.SplitSeq(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			t.lines = append(t.lines, l)
		}
	}
	if len(t.lines) > 5 {
		t.lines = t.lines[len(t.lines)-5:]
	}
	return len(b), nil
}

func (t *tailWriter) String() string { return strings.Join(t.lines, " | ") }
