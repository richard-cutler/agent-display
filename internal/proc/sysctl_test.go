package proc

import (
	"encoding/binary"
	"errors"
	"reflect"
	"testing"
)

// procargs2 builds a KERN_PROCARGS2 buffer the way the macOS kernel lays
// it out: argc, the executable path, NUL padding to a word boundary,
// the arguments, the environment, an empty string, then apple strings.
func procargs2(argc int, exe string, argv, env, apple []string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(int32(argc)))
	b = append(b, exe...)
	b = append(b, 0)
	for len(b)%8 != 0 {
		b = append(b, 0)
	}
	for _, s := range argv {
		b = append(append(b, s...), 0)
	}
	for _, s := range env {
		b = append(append(b, s...), 0)
	}
	b = append(b, 0)
	for _, s := range apple {
		b = append(append(b, s...), 0)
	}
	return b
}

func TestParseProcargs2(t *testing.T) {
	cases := []struct {
		name      string
		buf       []byte
		exe       string
		argv, env []string
	}{
		{
			name: "shell",
			buf:  procargs2(2, "/bin/zsh", []string{"-zsh", "-l"}, []string{"HOME=/Users/a", "AGENT_DISPLAY_RUN=12:34"}, []string{"executable_path=/bin/zsh", "ptr_munge="}),
			exe:  "/bin/zsh", argv: []string{"-zsh", "-l"}, env: []string{"HOME=/Users/a", "AGENT_DISPLAY_RUN=12:34"},
		},
		{
			name: "empty and spaced arguments",
			buf:  procargs2(4, "/usr/local/bin/node", []string{"node", "", "a b", ""}, []string{"X=1"}, nil),
			exe:  "/usr/local/bin/node", argv: []string{"node", "", "a b", ""}, env: []string{"X=1"},
		},
		{
			name: "no environment",
			buf:  procargs2(1, "./rel", []string{"rel"}, nil, []string{"executable_path=./rel"}),
			exe:  "./rel", argv: []string{"rel"},
		},
		{
			name: "argc larger than the strings",
			buf:  append(binary.LittleEndian.AppendUint32(nil, 3), "/x\x00"...),
			exe:  "/x",
		},
		{
			name: "truncated after the path",
			buf:  append(binary.LittleEndian.AppendUint32(nil, 2), "/bin/sh\x00\x00\x00sh\x00-c"...),
			exe:  "/bin/sh", argv: []string{"sh"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			exe, argv, env, err := parseProcargs2(c.buf)
			if err != nil {
				t.Fatal(err)
			}
			if exe != c.exe || !reflect.DeepEqual(argv, c.argv) || !reflect.DeepEqual(env, c.env) {
				t.Errorf("got %q %q %q, want %q %q %q", exe, argv, env, c.exe, c.argv, c.env)
			}
		})
	}
}

func TestParseProcargs2Malformed(t *testing.T) {
	for _, b := range [][]byte{
		nil,
		{1, 0},
		binary.LittleEndian.AppendUint32(nil, 1), // no path terminator
		append(binary.LittleEndian.AppendUint32(nil, 0xffffffff), 0, 0), // negative argc
	} {
		if _, _, _, err := parseProcargs2(b); err == nil {
			t.Errorf("parseProcargs2(%q) gave no error", b)
		}
	}
}

func TestStartFromTimeval(t *testing.T) {
	if got := startFromTimeval(1_700_000_000, 123_456); got != 1_700_000_000_123_456 {
		t.Errorf("startFromTimeval = %d", got)
	}
	// Two processes forked in the same second differ.
	if startFromTimeval(5, 1) == startFromTimeval(5, 2) {
		t.Error("microseconds are lost")
	}
	if startFromTimeval(-1, 0) != 0 || startFromTimeval(1, -1) != 0 {
		t.Error("negative times give a start")
	}
}

func TestDarwinState(t *testing.T) {
	want := map[int8]byte{1: 'I', 2: 'R', 3: 'S', 4: 'T', 5: 'Z', 0: 0, 9: 0}
	for st, w := range want {
		if got := darwinState(st); got != w {
			t.Errorf("darwinState(%d) = %q, want %q", st, got, w)
		}
	}
	if !(Process{State: darwinState(5)}).Dead() {
		t.Error("a zombie isn't Dead")
	}
}

func TestCString(t *testing.T) {
	if got := cString([]byte("zsh\x00\x00junk")); got != "zsh" {
		t.Errorf("cString = %q", got)
	}
	if got := cString([]byte("sixteen-bytes-ab")); got != "sixteen-bytes-ab" {
		t.Errorf("cString without NUL = %q", got)
	}
}

func TestChildTable(t *testing.T) {
	// 1 is launchd; 50 lists itself as its own parent; 70's parent isn't
	// in the table; 20 appears twice.
	tab := newChildTable(
		[]int{1, 20, 30, 31, 40, 50, 70, 20, 0},
		[]int{0, 1, 20, 20, 30, 50, 99, 1, 1},
	)
	kids, err := tab.children(20)
	if err != nil || !reflect.DeepEqual(kids, []int{30, 31}) {
		t.Errorf("children(20) = %v %v", kids, err)
	}
	if kids, _ := tab.children(1); !reflect.DeepEqual(kids, []int{20}) {
		t.Errorf("children(1) = %v", kids)
	}
	if kids, err := tab.children(50); err != nil || len(kids) != 0 {
		t.Errorf("children(50) = %v %v", kids, err)
	}
	if _, err := tab.children(99); !errors.Is(err, ErrGone) {
		t.Errorf("children of a pid not in the table: %v", err)
	}
	d, err := descendants(tab.children, 1)
	if err != nil || !reflect.DeepEqual(d, []int{20, 30, 31, 40}) {
		t.Errorf("descendants(1) = %v %v", d, err)
	}
	// The slice handed out is a copy.
	kids[0] = 0
	if again, _ := tab.children(20); again[0] != 30 {
		t.Error("children shares its slice with the table")
	}
}

func TestEnvLookup(t *testing.T) {
	env := []string{"AGENT_DISPLAY_RUN=1:1", "AGENT_DISPLAY_RUNX=2:2", "AGENT_DISPLAY_RUN=3:3"}
	values := map[string]bool{"3:3": true, "2:2": true}
	if v, ok := envLookup(env, "AGENT_DISPLAY_RUN=", values); !ok || v != "3:3" {
		t.Errorf("envLookup = %q %v", v, ok)
	}
	if _, ok := envLookup(env, "OTHER=", values); ok {
		t.Error("envLookup matched a missing key")
	}
}
