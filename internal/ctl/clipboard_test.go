package ctl

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestClipboardGet(t *testing.T) {
	ctx := context.Background()
	f := useFake(t, func(argv []string) ([]byte, error) { return []byte("copied\ntext"), nil })
	if s, err := ClipboardGet(ctx, tgt); err != nil || s != "copied\ntext" {
		t.Errorf("get: %q %v", s, err)
	}
	if got := f.argvs(); got[0] != "xclip -selection clipboard -o" {
		t.Errorf("argv %q", got)
	}
	useFake(t, func([]string) ([]byte, error) { return nil, errors.New("xclip: Error: target STRING not available") })
	if s, err := ClipboardGet(ctx, tgt); err != nil || s != "" {
		t.Errorf("empty: %q %v", s, err)
	}
	useFake(t, func([]string) ([]byte, error) { return nil, errors.New("xclip: Error: Can't open display: :101") })
	if _, err := ClipboardGet(ctx, tgt); err == nil || err.Error() != "xclip: Error: Can't open display: :101" {
		t.Errorf("failure: %v", err)
	}
	useFake(t, func([]string) ([]byte, error) { return make([]byte, MaxToolStdout), nil })
	if _, err := ClipboardGet(ctx, tgt); err == nil {
		t.Error("oversized clipboard accepted")
	}
}

func TestClipboardSetAsksTheSession(t *testing.T) {
	ctx := context.Background()
	got := make(chan proto.Request, 2)
	tg := fakeSession(t, func(ctx context.Context, req proto.Request) (any, error) {
		got <- req
		if req.Text == "fail" {
			return nil, errors.New("the clipboard did not take the text")
		}
		return proto.Empty{}, nil
	})
	text := "line one\nline \"two\" <<<x>>>"
	if err := ClipboardSet(ctx, tg, text); err != nil {
		t.Fatal(err)
	}
	if req := <-got; req.Op != proto.OpClipSet || req.Text != text {
		t.Errorf("request %+v", req)
	}
	if err := ClipboardSet(ctx, tg, "fail"); err == nil || err.Error() != "the clipboard did not take the text" {
		t.Errorf("error reply: %v", err)
	}
	<-got
	if err := ClipboardSet(ctx, tg, "\xff"); err == nil {
		t.Error("bad UTF-8 sent")
	}
	if err := ClipboardSet(ctx, tg, strings.Repeat("a", proto.MaxClipText+1)); err == nil {
		t.Error("oversized text sent")
	}
	if err := ClipboardSet(ctx, tg, strings.Repeat("\x01", proto.MaxClipText)); err != nil {
		t.Errorf("max text of control characters: %v", err)
	}
	if req := <-got; len(req.Text) != proto.MaxClipText {
		t.Errorf("max text: %d bytes", len(req.Text))
	}
}

// fakeXclip installs an xclip that keeps the "selection" in a file: -i
// FILE copies FILE there and leaves a child holding stdout and stderr,
// like the real one; -o prints it, or fails as xclip does when empty.
func fakeXclip(t *testing.T) string {
	state := filepath.Join(t.TempDir(), "selection")
	writeTool(t, "xclip", `state=`+state+`
case "$3" in
-o) [ -f "$state" ] || { echo "Error: target STRING not available" >&2; exit 1; }; cat "$state" ;;
-i) [ "$4" = bad ] && { echo "Error: Can't open display" >&2; exit 1; }
    cp "$4" "$state.tmp" && mv "$state.tmp" "$state"; sleep 1 & ;;
esac`)
	return state
}

func TestClipboardServe(t *testing.T) {
	ctx := context.Background()
	state := fakeXclip(t)
	tg := tgt
	tg.SessionDir = t.TempDir()
	text := "copied\ntext\n"
	start := time.Now()
	if err := ClipboardServe(ctx, tg, text); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Errorf("waited %v for the serving child", time.Since(start))
	}
	if b, _ := os.ReadFile(state); string(b) != text {
		t.Errorf("selection %q", b)
	}
	if ents, _ := os.ReadDir(tg.SessionDir); len(ents) != 0 {
		t.Errorf("left files: %v", ents)
	}
	if err := ClipboardServe(ctx, tg, ""); err != nil {
		t.Errorf("clear: %v", err)
	}
	if err := ClipboardServe(ctx, tg, "\xff"); err == nil {
		t.Error("bad UTF-8 accepted")
	}

	writeTool(t, "xclip", `echo "Error: Can't open display: :101" >&2; exit 1`)
	if err := ClipboardServe(ctx, tg, "x"); err == nil || err.Error() != "xclip: Error: Can't open display: :101" {
		t.Errorf("xclip failure: %v", err)
	}
	if ents, _ := os.ReadDir(tg.SessionDir); len(ents) != 0 {
		t.Errorf("left files after failure: %v", ents)
	}

	// The selection never takes the text: fail after ClipSetTimeout.
	writeTool(t, "xclip", `[ "$3" = -o ] && echo other; exit 0`)
	start = time.Now()
	err := ClipboardServe(ctx, tg, "x")
	if err == nil || !strings.Contains(err.Error(), "did not take") || time.Since(start) < proto.ClipSetTimeout {
		t.Errorf("no take: %v after %v", err, time.Since(start))
	}
}

// A clipboard read that times out says why.
func TestClipboardGetTimeout(t *testing.T) {
	var got time.Duration
	old := run
	t.Cleanup(func() { run = old })
	run = func(ctx context.Context, _ Target, _ io.Reader, name string, args ...string) ([]byte, error) {
		o, _ := ctx.Value(toolOptsKey{}).(toolOpts)
		got = o.timeout
		return nil, &TimeoutError{Tool: name, Timeout: o.timeout}
	}
	_, err := ClipboardGet(context.Background(), tgt)
	if got != ClipReadTimeout || err == nil || !strings.Contains(err.Error(), "can't be read while a viewer is connected") {
		t.Errorf("timeout %v: %v", got, err)
	}
}
