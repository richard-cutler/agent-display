package ctl

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/richard-cutler/agent-display/internal/proto"
)

// Windows lists top-level windows with `wmctrl -lpGx`, falling back to
// _NET_CLIENT_LIST with xprop and xdotool when wmctrl fails, and marks
// the one `xdotool getactivewindow` names as focused. Titles and classes
// are raw.
//
// Three corrections to what wmctrl prints:
//
//   - wmctrl prints one line per window with the title last, and a title
//     can hold a newline, so a program could add a line that reads as
//     another window. The ids parsed must equal _NET_CLIENT_LIST (xprop
//     -root) in order; when they don't, the fallback reads each window's
//     properties separately.
//   - wmctrl -G (and xdotool getwindowgeometry) add the window's offset
//     inside its frame to its absolute position a second time, so x and y
//     come out too large by the frame's left and top border. X and Y are
//     taken from `xwininfo -id`, "Absolute upper-left", instead: the
//     position of the window's content on the screen.
//   - wmctrl prints WM_CLASS as one space-separated field although it can
//     hold spaces, so the class is read with xprop and the title found
//     after it (withClass).
//
// Ids are normalised to wmctrl's form, "0x" and 8 or more lowercase hex
// digits, on both paths.
func Windows(ctx context.Context, t Target) ([]proto.Window, error) {
	if err := checkTarget(t); err != nil {
		return nil, err
	}
	var ws []proto.Window
	var lines []wmLine
	out, err := run(ctx, t, nil, "wmctrl", "-lpGx")
	if err == nil {
		lines = parseWmctrlLines(string(out))
		ws = make([]proto.Window, len(lines))
		for i, l := range lines {
			ws[i] = l.w
		}
		list, lerr := clientList(ctx, t)
		if lerr != nil || !sameIDs(ws, list) {
			err = fmt.Errorf("wmctrl output does not match _NET_CLIENT_LIST")
		}
	}
	if err != nil {
		if ws, err = windowsByProps(ctx, t); err != nil {
			return nil, err
		}
	} else {
		for i := range ws {
			if c, err := run(ctx, t, nil, "xprop", "-id", ws[i].ID, "-notype", "WM_CLASS"); err == nil {
				ws[i] = withClass(lines[i], parseWMClass(string(c)))
			}
			if badTitle(ws[i].Title) {
				if title, ok := windowTitle(ctx, t, ws[i].ID); ok {
					ws[i].Title = title
				}
			}
			if info, err := run(ctx, t, nil, "xwininfo", "-id", ws[i].ID); err == nil {
				if x, y, _, _, ok := parseWininfo(string(info)); ok {
					ws[i].X, ws[i].Y = x, y
				}
			}
		}
	}
	if act, err := run(ctx, t, nil, "xdotool", "getactivewindow"); err == nil {
		if id, err := strconv.ParseUint(strings.TrimSpace(string(act)), 10, 64); err == nil {
			for i := range ws {
				if v, ok := parseHexID(ws[i].ID); ok && v == id {
					ws[i].Focused = true
				}
			}
		}
	}
	return ws, nil
}

// parseHexID reads a "0x<hex>" window id.
func parseHexID(id string) (uint64, bool) {
	h, ok := strings.CutPrefix(id, "0x")
	if !ok || h == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(h, 16, 64)
	return v, err == nil
}

// normID writes a window id as wmctrl does: 0x%08x.
func normID(v uint64) string { return fmt.Sprintf("0x%08x", v) }

func sameIDs(ws []proto.Window, list []string) bool {
	ids := make([]string, len(ws))
	for i, w := range ws {
		ids[i] = w.ID
	}
	return slices.Equal(ids, list)
}

// parseWmctrl reads `wmctrl -lpGx`: id, desktop, pid, x, y, width,
// height, class, host, then the title. Lines that don't start with a hex
// id and eight more fields are skipped. The class is taken as one field
// here; withClass corrects a class that holds spaces.
func parseWmctrl(out string) []proto.Window {
	lines := parseWmctrlLines(out)
	ws := make([]proto.Window, len(lines))
	for i, l := range lines {
		ws[i] = l.w
	}
	return ws
}

// wmLine is one parsed wmctrl line and its text after the height field:
// class, host and title.
type wmLine struct {
	w    proto.Window
	rest string
}

func parseWmctrlLines(out string) []wmLine {
	ls := []wmLine{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 9 {
			continue
		}
		v, ok := parseHexID(f[0])
		if !ok {
			continue
		}
		w := proto.Window{ID: normID(v), Class: f[7]}
		w.PID, _ = strconv.Atoi(f[2])
		w.X, _ = strconv.Atoi(f[3])
		w.Y, _ = strconv.Atoi(f[4])
		w.Width, _ = strconv.Atoi(f[5])
		w.Height, _ = strconv.Atoi(f[6])
		if len(f) > 9 {
			w.Title = titleAfter(line, f[:9])
		}
		ls = append(ls, wmLine{w: w, rest: textAfter(line, f[:7])})
	}
	return ls
}

// withClass returns l's window with class, the window's WM_CLASS as
// parseWMClass reads it, and the title re-read from l.rest past that
// class and the host field. WM_CLASS can hold spaces (Chrome run with
// --user-data-dir=DIR names its instance "google-chrome (DIR)"), which
// splitting the line on spaces gets wrong. When rest doesn't start with
// class, the window is returned as parsed.
func withClass(l wmLine, class string) proto.Window {
	w := l.w
	rest, ok := strings.CutPrefix(strings.TrimLeft(l.rest, " \t"), class)
	if class == "" || !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
		return w
	}
	w.Class = class
	host := strings.Fields(rest)
	if len(host) == 0 {
		w.Title = ""
		return w
	}
	w.Title = titleAfter(rest, host[:1])
	return w
}

// textAfter returns the rest of line after the given leading fields,
// untrimmed.
func textAfter(line string, fields []string) string {
	rest := line
	for _, f := range fields {
		i := strings.Index(rest, f)
		if i < 0 {
			return ""
		}
		rest = rest[i+len(f):]
	}
	return rest
}

// titleAfter returns the rest of line after the given leading fields.
func titleAfter(line string, fields []string) string {
	rest := line
	for _, f := range fields {
		i := strings.Index(rest, f)
		if i < 0 {
			return ""
		}
		rest = rest[i+len(f):]
	}
	return strings.TrimSpace(rest)
}

// clientList returns the root window's _NET_CLIENT_LIST, ids normalised.
func clientList(ctx context.Context, t Target) ([]string, error) {
	out, err := run(ctx, t, nil, "xprop", "-root", "-notype", "_NET_CLIENT_LIST")
	if err != nil {
		return nil, err
	}
	return parseClientList(string(out)), nil
}

// windowsByProps lists windows from the root window's _NET_CLIENT_LIST
// with xprop, xwininfo and xdotool. Windows uses it when wmctrl fails:
// wmctrl 1.07 crashes on some windows that lack WM_CLASS,
// WM_CLIENT_MACHINE and _NET_WM_PID (xev's, for one).
func windowsByProps(ctx context.Context, t Target) ([]proto.Window, error) {
	ids, err := clientList(ctx, t)
	if err != nil {
		return nil, err
	}
	ws := []proto.Window{}
	for _, id := range ids {
		w := proto.Window{ID: id, Class: "N/A"}
		info, err := run(ctx, t, nil, "xwininfo", "-id", id)
		if err != nil {
			// Gone since the list was read.
			continue
		}
		var ok bool
		if w.X, w.Y, w.Width, w.Height, ok = parseWininfo(string(info)); !ok {
			continue
		}
		if title, ok := windowTitle(ctx, t, id); ok {
			w.Title = title
		} else if n, err := run(ctx, t, nil, "xdotool", "getwindowname", id); err == nil {
			w.Title = strings.TrimSuffix(string(n), "\n")
		}
		if p, err := run(ctx, t, nil, "xdotool", "getwindowpid", id); err == nil {
			w.PID, _ = strconv.Atoi(strings.TrimSpace(string(p)))
		}
		if c, err := run(ctx, t, nil, "xprop", "-id", id, "-notype", "WM_CLASS"); err == nil {
			if cl := parseWMClass(string(c)); cl != "" {
				w.Class = cl
			}
		}
		ws = append(ws, w)
	}
	return ws, nil
}

// wmctrlNoTitle is what wmctrl prints for a title it can't convert: a
// WM_NAME in COMPOUND_TEXT, or in STRING with non-ASCII characters, when
// the window has no _NET_WM_NAME (xterm -T "עברית" sets only that).
const wmctrlNoTitle = "N/A"

// badTitle reports whether wmctrl failed to convert a title: its "N/A",
// or bytes that aren't UTF-8 or hold the escapes of COMPOUND_TEXT.
func badTitle(s string) bool {
	return s == wmctrlNoTitle || !utf8.ValidString(s) || strings.ContainsRune(s, 0x1b)
}

// windowTitle reads a window's title with xprop, which converts
// COMPOUND_TEXT and Latin-1 to the tools' UTF-8 locale: _NET_WM_NAME if
// set, else WM_NAME. ok is false when the window has neither.
func windowTitle(ctx context.Context, t Target, id string) (string, bool) {
	out, err := run(ctx, t, nil, "xprop", "-id", id, "-notype", "_NET_WM_NAME", "WM_NAME")
	if err != nil {
		return "", false
	}
	return parseXpropTitle(string(out))
}

// parseXpropTitle reads `xprop -notype _NET_WM_NAME WM_NAME`. Each
// property is one line, `NAME = "text"`, and the text runs to the last
// quote of the line. xprop escapes the two differently:
//
//   - _NET_WM_NAME (UTF8_STRING) C-style: \\ \" \n \t, and other
//     control characters as \ooo octal (unescapeUTF8);
//   - WM_NAME (STRING or COMPOUND_TEXT, converted to the locale) only
//     control characters, as \ooo, and leaves quotes and backslashes as
//     they are (unescapeOctal).
//
// _NET_WM_NAME wins over WM_NAME.
func parseXpropTitle(out string) (string, bool) {
	var name, net string
	var haveName, haveNet bool
	for line := range strings.SplitSeq(out, "\n") {
		for _, p := range []struct {
			prefix   string
			v        *string
			ok       *bool
			unescape func(string) string
		}{{"_NET_WM_NAME = \"", &net, &haveNet, unescapeUTF8}, {"WM_NAME = \"", &name, &haveName, unescapeOctal}} {
			rest, found := strings.CutPrefix(line, p.prefix)
			if !found {
				continue
			}
			if text, found := strings.CutSuffix(rest, "\""); found {
				*p.v, *p.ok = p.unescape(text), true
			}
		}
	}
	if haveNet {
		return net, true
	}
	return name, haveName
}

// unescapeOctal turns xprop's \ooo escapes back into bytes.
func unescapeOctal(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if n, ok := octalAt(s, i); ok {
			b.WriteByte(n)
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// unescapeUTF8 undoes xprop's escaping of a UTF8_STRING: \\, \", \n,
// \t and \ooo. A backslash before anything else is kept.
func unescapeUTF8(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if n, ok := octalAt(s, i); ok {
			b.WriteByte(n)
			i += 3
			continue
		}
		switch s[i+1] {
		case '\\', '"':
			b.WriteByte(s[i+1])
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		default:
			b.WriteByte(s[i])
			continue
		}
		i++
	}
	return b.String()
}

// octalAt reads a \ooo escape (at most \377) at s[i].
func octalAt(s string, i int) (byte, bool) {
	if s[i] == '\\' && i+3 < len(s) && s[i+1] <= '3' && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) {
		return (s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'), true
	}
	return 0, false
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// parseClientList reads `xprop -root -notype _NET_CLIENT_LIST`:
// "_NET_CLIENT_LIST: window id # 0x400001, 0x600001". Ids come back as
// 0x%08x.
func parseClientList(out string) []string {
	_, list, ok := strings.Cut(out, "#")
	if !ok {
		return []string{}
	}
	ids := []string{}
	for f := range strings.SplitSeq(list, ",") {
		if v, ok := parseHexID(strings.TrimSpace(f)); ok {
			ids = append(ids, normID(v))
		}
	}
	return ids
}

// parseWininfo reads the absolute position and the size from `xwininfo
// -id`. The first line holds the window's name, which a program sets, so
// the last occurrence of each field wins: the real ones follow the name.
func parseWininfo(out string) (x, y, w, h int, ok bool) {
	var seen [4]bool
	for line := range strings.SplitSeq(out, "\n") {
		k, v, found := strings.Cut(strings.TrimSpace(line), ":")
		if !found {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			continue
		}
		switch k {
		case "Absolute upper-left X":
			x, seen[0] = n, true
		case "Absolute upper-left Y":
			y, seen[1] = n, true
		case "Width":
			w, seen[2] = n, true
		case "Height":
			h, seen[3] = n, true
		}
	}
	return x, y, w, h, seen == [4]bool{true, true, true, true}
}

// parseWMClass reads `xprop -notype WM_CLASS` as wmctrl -x prints it:
// `WM_CLASS = "xmessage", "Xmessage"` gives "xmessage.Xmessage"; "" when
// the window has none.
func parseWMClass(out string) string {
	_, v, ok := strings.Cut(out, "=")
	if !ok {
		return ""
	}
	var parts []string
	for p := range strings.SplitSeq(strings.TrimSpace(v), ",") {
		if s, err := strconv.Unquote(strings.TrimSpace(p)); err == nil {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ".")
}
