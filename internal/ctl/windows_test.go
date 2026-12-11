package ctl

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/internal/proto"
)

func TestParseWmctrl(t *testing.T) {
	out := "0x00c00003  0 4242   10   20   800  600  xmessage.Xmessage  host hi  there\n" +
		"0x01000001 -1 77     0    0    100  100  openbox.Openbox  host \n" +
		"garbage line with enough fields to pass a count check x\n" +
		"short line\n"
	ws := parseWmctrl(out)
	if len(ws) != 2 {
		t.Fatalf("windows %+v", ws)
	}
	w := ws[0]
	if w.ID != "0x00c00003" || w.PID != 4242 || w.X != 10 || w.Y != 20 || w.Width != 800 || w.Height != 600 ||
		w.Class != "xmessage.Xmessage" || w.Title != "hi  there" {
		t.Errorf("window %+v", w)
	}
	if ws[1].Title != "" {
		t.Errorf("untitled %+v", ws[1])
	}
}

func TestWindowProps(t *testing.T) {
	if got := parseClientList("_NET_CLIENT_LIST: window id # 0x400001, 0x600001\n"); !slices.Equal(got, []string{"0x00400001", "0x00600001"}) {
		t.Errorf("client list %v", got)
	}
	if got := parseClientList("_NET_CLIENT_LIST:  no such atom on any window.\n"); len(got) != 0 {
		t.Errorf("no list %v", got)
	}
	info := `
xwininfo: Window id: 0x400015 "evil
  Absolute upper-left X:  999
  Width: 1"

  Absolute upper-left X:  101
  Absolute upper-left Y:  72
  Relative upper-left X:  1
  Relative upper-left Y:  22
  Width: 484
  Height: 316
  Depth: 24
`
	if x, y, w, h, ok := parseWininfo(info); !ok || x != 101 || y != 72 || w != 484 || h != 316 {
		t.Errorf("wininfo %d %d %d %d %v", x, y, w, h, ok)
	}
	if _, _, _, _, ok := parseWininfo("xwininfo: error: No such window\n"); ok {
		t.Error("error output parsed")
	}
	if got := parseWMClass(`WM_CLASS = "xmessage", "Xmessage"` + "\n"); got != "xmessage.Xmessage" {
		t.Errorf("class %q", got)
	}
	if got := parseWMClass("WM_CLASS:  not found.\n"); got != "" {
		t.Errorf("no class %q", got)
	}
}

// desktop answers tool calls for a desktop with two windows, the second
// focused. wmctrlOut overrides wmctrl's output; wmctrlErr makes it fail.
type desktop struct {
	wmctrlOut string
	wmctrlErr error
}

func (d desktop) reply(argv []string) ([]byte, error) {
	switch strings.Join(argv, " ") {
	case "wmctrl -lpGx":
		if d.wmctrlErr != nil {
			return nil, d.wmctrlErr
		}
		if d.wmctrlOut != "" {
			return []byte(d.wmctrlOut), nil
		}
		return []byte("0x00400015  0 300  102  94   484  316  xterm.XTerm  host first title\n" +
			"0x00600003  0 301  12   34   200  100  xev.Xev  host second\n"), nil
	case "xprop -root -notype _NET_CLIENT_LIST":
		return []byte("_NET_CLIENT_LIST: window id # 0x400015, 0x600003\n"), nil
	case "xwininfo -id 0x00400015":
		return []byte("xwininfo: Window id: 0x400015 \"first title\"\n\n  Absolute upper-left X:  101\n  Absolute upper-left Y:  72\n  Width: 484\n  Height: 316\n"), nil
	case "xwininfo -id 0x00600003":
		return []byte("xwininfo: Window id: 0x600003 \"second\"\n\n  Absolute upper-left X:  11\n  Absolute upper-left Y:  12\n  Width: 200\n  Height: 100\n"), nil
	case "xdotool getwindowname 0x00400015":
		return []byte("first title\n"), nil
	case "xdotool getwindowname 0x00600003":
		return []byte("second\nline\n"), nil
	case "xdotool getwindowpid 0x00400015":
		return []byte("300\n"), nil
	case "xdotool getwindowpid 0x00600003":
		return nil, errors.New("xdotool: window has no pid")
	case "xprop -id 0x00400015 -notype WM_CLASS":
		return []byte(`WM_CLASS = "xterm", "XTerm"` + "\n"), nil
	case "xprop -id 0x00600003 -notype WM_CLASS":
		return []byte("WM_CLASS:  not found.\n"), nil
	case "xdotool getactivewindow":
		return []byte("6291459\n"), nil
	}
	return nil, errors.New("unexpected call " + strings.Join(argv, " "))
}

func TestWindows(t *testing.T) {
	ctx := context.Background()
	want := []proto.Window{
		{ID: "0x00400015", Title: "first title", Class: "xterm.XTerm", PID: 300, X: 101, Y: 72, Width: 484, Height: 316},
		{ID: "0x00600003", Title: "second", Class: "xev.Xev", PID: 301, X: 11, Y: 12, Width: 200, Height: 100, Focused: true},
	}
	f := useFake(t, desktop{}.reply)
	ws, err := Windows(ctx, tgt)
	if err != nil || !slices.Equal(ws, want) {
		t.Errorf("wmctrl path: %+v %v", ws, err)
	}
	for _, c := range f.argvs() {
		if strings.HasPrefix(c, "xdotool getwindowname") {
			t.Errorf("fallback ran on the wmctrl path: %q", f.argvs())
		}
	}

	// wmctrl 1.07 crashing: everything from the per-window properties.
	byProps := []proto.Window{
		{ID: "0x00400015", Title: "first title", Class: "xterm.XTerm", PID: 300, X: 101, Y: 72, Width: 484, Height: 316},
		{ID: "0x00600003", Title: "second\nline", Class: "N/A", X: 11, Y: 12, Width: 200, Height: 100, Focused: true},
	}
	useFake(t, desktop{wmctrlErr: errors.New("wmctrl: signal: segmentation fault")}.reply)
	if ws, err := Windows(ctx, tgt); err != nil || !slices.Equal(ws, byProps) {
		t.Errorf("fallback: %+v %v", ws, err)
	}

	// A title with a newline that forges a window line: the ids don't
	// match _NET_CLIENT_LIST, so the fallback answers.
	forged := "0x00400015  0 300  102  94   484  316  xterm.XTerm  host first\n" +
		"0x00000001  0 1  0 0 1 1 fake.Fake host forged\n" +
		"0x00600003  0 301  12   34   200  100  xev.Xev  host second\n"
	useFake(t, desktop{wmctrlOut: forged}.reply)
	if ws, err := Windows(ctx, tgt); err != nil || !slices.Equal(ws, byProps) {
		t.Errorf("forged line: %+v %v", ws, err)
	}

	// No window manager: wmctrl and the client list both fail.
	useFake(t, func(argv []string) ([]byte, error) { return nil, errors.New(argv[0] + ": failed") })
	if _, err := Windows(ctx, tgt); err == nil || err.Error() != "xprop: failed" {
		t.Errorf("no wm: %v", err)
	}
	if _, err := Windows(ctx, Target{}); err == nil {
		t.Error("no display accepted")
	}
}

func TestClassWithSpaces(t *testing.T) {
	// Chrome run with --user-data-dir=/tmp/x: WM_CLASS is
	// "google-chrome (/tmp/x)", "Google-chrome".
	out := "0x00c00003  0 4242   10   20   800  600  google-chrome (/tmp/x).Google-chrome  host dog · agent-display - Google Chrome\n" +
		"0x00c00004  0 4243   10   20   800  600  google-chrome (/tmp/x).Google-chrome  host\n"
	ls := parseWmctrlLines(out)
	if len(ls) != 2 {
		t.Fatalf("lines %+v", ls)
	}
	w := withClass(ls[0], parseWMClass(`WM_CLASS = "google-chrome (/tmp/x)", "Google-chrome"`+"\n"))
	if w.Class != "google-chrome (/tmp/x).Google-chrome" || w.Title != "dog · agent-display - Google Chrome" || w.PID != 4242 || w.Width != 800 {
		t.Errorf("window %+v", w)
	}
	if w := withClass(ls[1], "google-chrome (/tmp/x).Google-chrome"); w.Title != "" || w.Class != "google-chrome (/tmp/x).Google-chrome" {
		t.Errorf("untitled %+v", w)
	}
	// A class that doesn't match the line leaves the parse alone.
	if w := withClass(ls[0], "other.Other"); w.Class != "google-chrome" {
		t.Errorf("mismatch %+v", w)
	}
	if w := withClass(ls[0], "google-chrome"); w.Class != "google-chrome" || w.Title != ls[0].w.Title {
		t.Errorf("prefix only %+v", w)
	}
	plain := parseWmctrlLines("0x00400015  0 300  102  94   484  316  xterm.XTerm  host first title\n")
	if w := withClass(plain[0], "xterm.XTerm"); w.Title != "first title" || w.Class != "xterm.XTerm" {
		t.Errorf("plain %+v", w)
	}
}

// xprop's conversion of a COMPOUND_TEXT WM_NAME, as xterm -T sets it,
// is read back exactly.
func TestParseXpropTitle(t *testing.T) {
	for _, c := range []struct {
		out, want string
		ok        bool
	}{
		{"_NET_WM_NAME:  not found.\nWM_NAME = \"עברית 日本語 🎉 \"q\" back\\slash\"\n", "עברית 日本語 🎉 \"q\" back\\slash", true},
		// What xprop 1.2 prints for xterm -T and xprop -set in the test
		// image under C.UTF-8. WM_NAME (COMPOUND_TEXT) leaves quotes
		// and backslashes alone; _NET_WM_NAME (UTF8_STRING) escapes them.
		{"_NET_WM_NAME:  not found.\nWM_NAME = \"a\"b\\c\\011d\\012ef עב \\101\"\n", "a\"b\\c\td\nef עב A", true},
		{"_NET_WM_NAME = \"x\\\"y\\\\z\\tw\\nv\\001u עב \\\\101\"\nWM_NAME = \"old\"\n", "x\"y\\z\tw\nv\x01u עב \\101", true},
		{"_NET_WM_NAME = \"trailing \\\\\"\n", "trailing \\", true},
		{"_NET_WM_NAME = \"odd \\q \\7 \\400\"\n", "odd \\q \\7 \\400", true},
		{"_NET_WM_NAME = \"net\"\nWM_NAME = \"old\"\n", "net", true},
		{"_NET_WM_NAME:  not found.\nWM_NAME = \"a\\011b\\012d עב\"\n", "a\tb\nd עב", true},
		{"_NET_WM_NAME:  not found.\nWM_NAME:  not found.\n", "", false},
		{"WM_NAME = \"\"\n", "", true},
	} {
		got, ok := parseXpropTitle(c.out)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: %q %v, want %q %v", c.out, got, ok, c.want, c.ok)
		}
	}
}

func TestWindowsReadsTitleWmctrlCannot(t *testing.T) {
	useFake(t, func(argv []string) ([]byte, error) {
		switch strings.Join(argv, " ") {
		case "wmctrl -lpGx":
			return []byte("0x00400015  0 300  10 10 484  316  xterm.XTerm  host N/A\n"), nil
		case "xprop -root -notype _NET_CLIENT_LIST":
			return []byte("_NET_CLIENT_LIST: window id # 0x400015\n"), nil
		case "xprop -id 0x00400015 -notype _NET_WM_NAME WM_NAME":
			return []byte("_NET_WM_NAME:  not found.\nWM_NAME = \"עברית 🎉\"\n"), nil
		}
		return nil, errors.New("no")
	})
	ws, err := Windows(context.Background(), tgt)
	if err != nil || len(ws) != 1 || ws[0].Title != "עברית 🎉" {
		t.Errorf("%+v %v", ws, err)
	}
}
