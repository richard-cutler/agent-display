package ctl

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/richard-cutler/agent-display/internal/fence"
	"github.com/richard-cutler/agent-display/internal/proto"
)

// Output formats of the reading commands. Program-written text is
// fenced with package fence unless raw is set (--raw, for scripts).

// FormatShot is the plain `shot` line: "PATH WxH scale=S", S printed
// with up to 4 decimals and trailing zeros removed ("scale=1",
// "scale=1.25").
func FormatShot(r ShotResult) string {
	return fmt.Sprintf("%s %dx%d scale=%s", r.Path, r.Width, r.Height, formatScale(r.Scale))
}

func formatScale(s float64) string {
	v := strconv.FormatFloat(s, 'f', 4, 64)
	v = strings.TrimRight(v, "0")
	return strings.TrimSuffix(v, ".")
}

// windowsHeader names the columns of FormatWindows.
const windowsHeader = "ID PID GEOMETRY FOCUS CLASS TITLE"

// FormatWindows is the plain `windows` output: one line per window with
// id, pid, geometry, focus mark and class, then the titles, with every
// title and class inside one fence (label "window titles and classes")
// unless raw.
//
// The output is a header line written by agent-display, then the
// window lines, each "ID PID WxH+X+Y FOCUS CLASS TITLE" with FOCUS "*"
// for the focused window and "-" otherwise. The window lines sit inside
// the fence, since class and title are program text; titles and classes
// are put on one line (fence.OneLine) so each window stays one line,
// raw or not; raw keeps bidi formatting characters, which the fenced form
// drops. No windows prints "(no windows)" in place of the lines.
func FormatWindows(ws []proto.Window, raw bool) string {
	if len(ws) == 0 {
		return windowsHeader + "\n(no windows)"
	}
	oneLine := fence.OneLine
	if raw {
		oneLine = rawOneLine
	}
	var b strings.Builder
	for i, w := range ws {
		if i > 0 {
			b.WriteByte('\n')
		}
		focus := "-"
		if w.Focused {
			focus = "*"
		}
		class := oneLine(w.Class)
		if class == "" {
			class = "N/A"
		}
		line := fmt.Sprintf("%s %d %dx%d+%d+%d %s %s %s", w.ID, w.PID, w.Width, w.Height, w.X, w.Y, focus, class, oneLine(w.Title))
		b.WriteString(strings.TrimRight(line, " "))
	}
	lines := b.String()
	if raw {
		return windowsHeader + "\n" + lines
	}
	return windowsHeader + "\n" + fence.Wrap("window titles and classes", lines)
}

// WindowsJSON is the `windows --json` value: the windows with Title and
// Class replaced by fence strings (fence.Wrap with labels "window title"
// and "window class") unless raw.
//
// One nonce serves the whole list. Empty titles and classes stay "".
func WindowsJSON(ws []proto.Window, raw bool) []proto.Window {
	out := make([]proto.Window, len(ws))
	copy(out, ws)
	if raw {
		return out
	}
	nonce := fence.Nonce()
	for i := range out {
		if out[i].Title != "" {
			out[i].Title = fence.WrapNonce(nonce, "window title", out[i].Title)
		}
		if out[i].Class != "" {
			out[i].Class = fence.WrapNonce(nonce, "window class", out[i].Class)
		}
	}
	return out
}

// ClipboardEmpty is what `clip` prints for an empty clipboard unless raw.
const ClipboardEmpty = "(the clipboard is empty)"

// FormatClipboard is `clip` output: the text inside a fence labelled
// "clipboard", or the text itself when raw. An empty clipboard is
// ClipboardEmpty (or "" when raw), so it can't be mistaken for a
// clipboard holding one empty line.
func FormatClipboard(text string, raw bool) string {
	if raw {
		return text
	}
	if text == "" {
		return ClipboardEmpty
	}
	return fence.Wrap("clipboard", text)
}

// rawOneLine is fence.OneLine without dropping bidi characters: control
// characters and line breaks become spaces.
func rawOneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if fence.HasControl(string(r)) {
			return ' '
		}
		return r
	}, s)
}
