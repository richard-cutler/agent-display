package docker

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/richard-cutler/agent-display/docker/desktop"
	"github.com/richard-cutler/agent-display/internal/config"
	"github.com/richard-cutler/agent-display/internal/paths"
)

func configPaths(t *testing.T) paths.Paths {
	return paths.Paths{Config: filepath.Join(t.TempDir(), "cfg")}
}

// The first use seeds the official Dockerfile with a seed record; later
// uses never overwrite the user's file.
func TestEnsureDockerfile(t *testing.T) {
	p := configPaths(t)
	if _, err := ReadDockerfile(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDockerfile before seeding: %v", err)
	}
	d, err := EnsureDockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Seeded || d.Path != filepath.Join(p.Config, "Dockerfile") || string(d.Content) != string(desktop.Dockerfile) || d.Seed != OfficialHash() || d.Drift() {
		t.Fatalf("seeded %+v", d)
	}
	if fi, err := os.Stat(d.Path); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v %v", fi.Mode(), err)
	}
	if d.Tag() != defaultImageSource().Tag() {
		t.Errorf("tag %s, want the official one", d.Tag())
	}

	edited := append([]byte("# mine\n"), desktop.Dockerfile...)
	if err := os.WriteFile(d.Path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	d, err = EnsureDockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if d.Seeded || string(d.Content) != string(edited) || d.Drift() {
		t.Errorf("after an edit: seeded %v drift %v", d.Seeded, d.Drift())
	}
	if d.Tag() == defaultImageSource().Tag() {
		t.Error("an edited file has the official tag")
	}
	if DiffDockerfile(d) == "" {
		t.Error("no diff for an edited file")
	}
}

// Drift: the official Dockerfile changed since the seed.
func TestDockerfileDrift(t *testing.T) {
	p := configPaths(t)
	d, err := EnsureDockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seedPath(p), []byte(strings.Repeat("0", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(d.Path, []byte("FROM old\n"), 0o644)
	d, err = EnsureDockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Drift() {
		t.Fatal("no drift")
	}
	if w := d.DriftWarning(); !strings.Contains(w, "image diff") || !strings.Contains(w, "image reset") || strings.Contains(w, "\n") {
		t.Errorf("warning %q", w)
	}
	if DoctorImage(p) == "" {
		t.Error("doctor says nothing")
	}

	// Without a seed record, a file that differs from the official one
	// counts as drifted; one that equals it gets the record back.
	os.Remove(seedPath(p))
	if d, _ := ReadDockerfile(p); !d.Drift() {
		t.Error("no drift without a seed record")
	}
	os.WriteFile(d.Path, desktop.Dockerfile, 0o644)
	if d, _ := EnsureDockerfile(p); d.Drift() || d.Seed != OfficialHash() {
		t.Errorf("a copy of the official file: drift %v seed %q", d.Drift(), d.Seed)
	}
}

// reset keeps the old file as Dockerfile.bak and records the new seed.
func TestResetDockerfile(t *testing.T) {
	p := configPaths(t)
	backup, err := ResetDockerfile(p)
	if err != nil || backup != "" {
		t.Fatalf("reset with no file: %q %v", backup, err)
	}
	os.WriteFile(DockerfilePath(p), []byte("FROM mine\n"), 0o644)
	os.WriteFile(seedPath(p), []byte("old\n"), 0o644)
	backup, err = ResetDockerfile(p)
	if err != nil || backup != filepath.Join(p.Config, "Dockerfile.bak") {
		t.Fatalf("reset: %q %v", backup, err)
	}
	if b, _ := os.ReadFile(backup); string(b) != "FROM mine\n" {
		t.Errorf("backup %q", b)
	}
	d, err := ReadDockerfile(p)
	if err != nil || string(d.Content) != string(desktop.Dockerfile) || d.Drift() {
		t.Errorf("after reset: drift %v %v", d.Drift(), err)
	}
}

// The official Dockerfile carries the version label this binary needs.
func TestOfficialImageVersion(t *testing.T) {
	want := "LABEL " + LabelImageVersion + "=\""
	i := strings.Index(string(desktop.Dockerfile), want)
	if i < 0 {
		t.Fatalf("the official Dockerfile has no %s label", LabelImageVersion)
	}
	v, _, _ := strings.Cut(string(desktop.Dockerfile[i+len(want):]), "\"")
	if err := checkVersion(defaultImageSource(), v); err != nil {
		t.Errorf("the official Dockerfile's version %q: %v", v, err)
	}
	for _, bad := range []string{"", "0", "x"} {
		err := checkVersion(defaultImageSource(), bad)
		var ue *UnusableError
		if !errors.As(err, &ue) || !strings.Contains(ue.Fix, "agent-display image build") {
			t.Errorf("version %q: %v", bad, err)
		}
	}
}

func TestHostTZ(t *testing.T) {
	link := func(target string, err error) func(string) (string, error) {
		return func(string) (string, error) { return target, err }
	}
	env := func(tz string) func(string) string {
		return func(k string) string {
			if k == "TZ" {
				return tz
			}
			return ""
		}
	}
	for _, c := range []struct {
		tz, link string
		err      error
		want     string
	}{
		{"Europe/Berlin", "", nil, "Europe/Berlin"},
		{":America/New_York", "", nil, "America/New_York"},
		{"", "/var/db/timezone/zoneinfo/Asia/Tokyo", nil, "Asia/Tokyo"},
		{"", "/usr/share/zoneinfo/Etc/UTC", nil, "Etc/UTC"},
		{"/etc/localtime", "../usr/share/zoneinfo/Europe/Paris", nil, "Europe/Paris"},
		{"", "", fs.ErrNotExist, ""},
		{"", "/etc/foo", nil, ""},
		{"", "/usr/share/zoneinfo/../../etc/passwd", nil, ""},
	} {
		if got := hostTZ(env(c.tz), link(c.link, c.err)); got != c.want {
			t.Errorf("TZ %q link %q: %q, want %q", c.tz, c.link, got, c.want)
		}
	}
}

func TestUnifiedDiff(t *testing.T) {
	if unifiedDiff([]byte("a\n"), []byte("a\n"), "x", "y", 3) != "" {
		t.Error("diff of equal inputs")
	}
	var a, b strings.Builder
	for i := range 30 {
		line := string(rune('a'+i%26)) + strings.Repeat("x", i) + "\n"
		a.WriteString(line)
		switch i {
		case 2:
			b.WriteString("changed\n")
		case 20:
		default:
			b.WriteString(line)
		}
	}
	b.WriteString("added at end\n")
	got := unifiedDiff([]byte(a.String()), []byte(b.String()), "old", "new", 3)
	want := `--- old
+++ new
@@ -1,6 +1,6 @@
 a
 bx
-cxx
+changed
 dxxx
 exxxx
 fxxxxx
@@ -18,7 +18,6 @@
 rxxxxxxxxxxxxxxxxx
 sxxxxxxxxxxxxxxxxxx
 txxxxxxxxxxxxxxxxxxx
-uxxxxxxxxxxxxxxxxxxxx
 vxxxxxxxxxxxxxxxxxxxxx
 wxxxxxxxxxxxxxxxxxxxxxx
 xxxxxxxxxxxxxxxxxxxxxxxx
@@ -28,3 +27,4 @@
 bxxxxxxxxxxxxxxxxxxxxxxxxxxx
 cxxxxxxxxxxxxxxxxxxxxxxxxxxxx
 dxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
+added at end
`
	if got != want {
		t.Errorf("diff:\n%s\nwant:\n%s", got, want)
	}
	// GNU diff agrees, when it is installed.
	if _, err := exec.LookPath("diff"); err == nil {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "old"), []byte(a.String()), 0o644)
		os.WriteFile(filepath.Join(dir, "new"), []byte(b.String()), 0o644)
		cmd := exec.Command("diff", "-u", "old", "new")
		cmd.Dir = dir
		out, _ := cmd.Output()
		// Drop the timestamps from the --- and +++ lines.
		lines := strings.SplitAfter(string(out), "\n")
		for i := 0; i < 2 && i < len(lines); i++ {
			if f, _, ok := strings.Cut(lines[i], "\t"); ok {
				lines[i] = f + "\n"
			}
		}
		if g := strings.Join(lines, ""); g != want {
			t.Errorf("diff -u says:\n%s", g)
		}
	}
	// A missing final newline is marked.
	if d := unifiedDiff([]byte("a\nb"), []byte("a\nc"), "x", "y", 3); !strings.Contains(d, "-b\n\\ No newline at end of file\n+c\n\\ No newline at end of file\n") {
		t.Errorf("no-newline diff:\n%s", d)
	}
	// Into and out of an empty file.
	if d := unifiedDiff(nil, []byte("a\n"), "x", "y", 3); !strings.Contains(d, "@@ -0,0 +1 @@\n+a\n") {
		t.Errorf("from empty:\n%s", d)
	}
}

func TestWithUser(t *testing.T) {
	passwd := []byte("root:x:0:0:root:/root:/bin/bash\nnobody:x:65534:65534:nobody:/nonexistent:/usr/sbin/nologin\n")
	group := []byte("root:x:0:\ndialout:x:20:\nnogroup:x:65534:")
	p, g := withUser(passwd, group, "alice", "501", "20", "/Users/alice")
	if want := string(passwd) + "alice:x:501:20::/Users/alice:/bin/bash\n"; string(p) != want {
		t.Errorf("passwd:\n%s", p)
	}
	if string(g) != string(group) {
		t.Errorf("an existing gid got a group:\n%s", g)
	}
	p, g = withUser(passwd, group, "root", "1000", "1000", "/home/r")
	if !strings.HasSuffix(string(p), "\nuser1000:x:1000:1000::/home/r:/bin/bash\n") || !strings.HasSuffix(string(g), "nogroup:x:65534:\nuser1000:x:1000:\n") {
		t.Errorf("a taken name:\n%s\n%s", p, g)
	}
	if p, _ := withUser(passwd, group, "a:b", "0", "0", "/root"); string(p) != string(passwd) {
		t.Errorf("an existing uid got a line:\n%s", p)
	}
}

// A session start seeds the Dockerfile and says so, builds from the
// user's file, and prints the drift warning in one line.
func TestBackendImageSource(t *testing.T) {
	p := configPaths(t)
	b := New(config.Defaults(), p)
	var log strings.Builder
	src, err := b.imageSource(&log)
	if err != nil {
		t.Fatal(err)
	}
	if src.Origin != DockerfilePath(p) || !strings.Contains(log.String(), "created "+DockerfilePath(p)) || strings.Contains(log.String(), "image diff") {
		t.Errorf("first start: origin %q log %q", src.Origin, log.String())
	}
	os.WriteFile(DockerfilePath(p), []byte("FROM mine\n"), 0o644)
	os.WriteFile(seedPath(p), []byte("0000\n"), 0o644)
	log.Reset()
	if src, err = b.imageSource(&log); err != nil || string(src.Dockerfile) != "FROM mine\n" {
		t.Fatalf("source %q %v", src.Dockerfile, err)
	}
	if strings.Count(log.String(), "\n") != 1 || !strings.Contains(log.String(), "agent-display image diff") {
		t.Errorf("drift warning %q", log.String())
	}
}
