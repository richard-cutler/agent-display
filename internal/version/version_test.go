package version

import (
	"runtime/debug"
	"testing"
)

func TestFromBuildInfo(t *testing.T) {
	vcs := []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"}, {Key: "vcs.modified", Value: "false"}}
	for _, c := range []struct {
		name            string
		main            string
		settings        []debug.BuildSetting
		version, commit string
		wantV, wantC    string
	}{
		{name: "go install of a tag", main: "v0.3.1", version: "dev", commit: "unknown", wantV: "v0.3.1", wantC: "unknown"},
		{name: "go install of an untagged commit", main: "v0.0.0-20260102150405-0123456789ab", version: "dev", commit: "unknown",
			wantV: "v0.0.0-20260102150405-0123456789ab", wantC: "0123456789ab"},
		{name: "pseudo-version after a tag", main: "v0.3.2-0.20260102150405-0123456789ab", version: "dev", commit: "unknown",
			wantV: "v0.3.2-0.20260102150405-0123456789ab", wantC: "0123456789ab"},
		{name: "go build in a checkout", main: "v0.3.1+dirty", settings: vcs, version: "dev", commit: "unknown",
			wantV: "v0.3.1+dirty", wantC: "0123456789ab"},
		{name: "go build in a modified, untagged checkout", main: "v0.0.0-20260102150405-fedcba987654+dirty", version: "dev", commit: "unknown",
			wantV: "v0.0.0-20260102150405-fedcba987654+dirty", wantC: "fedcba987654"},
		{name: "the revision setting wins over the pseudo-version", main: "v0.0.0-20260102150405-fedcba987654", settings: vcs, version: "dev", commit: "unknown",
			wantV: "v0.0.0-20260102150405-fedcba987654", wantC: "0123456789ab"},
		{name: "a short revision is kept whole", main: "", settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "abc123"}}, version: "dev", commit: "unknown",
			wantV: "dev", wantC: "abc123"},
		{name: "no version control", main: "(devel)", version: "dev", commit: "unknown", wantV: "dev", wantC: "unknown"},
		{name: "a test binary", main: "", version: "dev", commit: "unknown", wantV: "dev", wantC: "unknown"},
		{name: "ldflags set both", main: "v0.3.1", settings: vcs, version: "v9.9.9", commit: "abc1234", wantV: "v9.9.9", wantC: "abc1234"},
		{name: "ldflags set the version only", main: "v0.3.1", settings: vcs, version: "v9.9.9", commit: "unknown", wantV: "v9.9.9", wantC: "0123456789ab"},
		{name: "ldflags set the commit only", main: "v0.3.1", settings: vcs, version: "dev", commit: "abc1234", wantV: "v0.3.1", wantC: "abc1234"},
	} {
		t.Run(c.name, func(t *testing.T) {
			info := &debug.BuildInfo{Main: debug.Module{Path: "example.invalid/m", Version: c.main}, Settings: c.settings}
			v, commit := fromBuildInfo(info, c.version, c.commit)
			if v != c.wantV || commit != c.wantC {
				t.Errorf("fromBuildInfo = %q, %q, want %q, %q", v, commit, c.wantV, c.wantC)
			}
		})
	}
}

// Under `go test` nothing sets the variables and the test binary has no
// module version, so init leaves the defaults.
func TestDefaultsInTestBinary(t *testing.T) {
	if Version != "dev" || NoVNC != "unknown" {
		t.Errorf("Version %q, NoVNC %q", Version, NoVNC)
	}
}
