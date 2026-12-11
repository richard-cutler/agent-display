// Package version reports the build: the release version, the commit it
// was built from and the noVNC version in the embedded frontend.
//
// The Makefile and the release workflow set all three with -ldflags
// "-X ...". A binary built without them, with plain `go install` or
// `go build`, takes Version and Commit from the build information the
// go command records in every binary. NoVNC stays "unknown" there,
// since only web/package.json knows it.
package version

import (
	"regexp"
	"runtime/debug"
)

// Defaults for Version, Commit and NoVNC when nothing sets them.
const (
	devVersion = "dev"
	unknown    = "unknown"
)

// Set at link time:
//
//	-X github.com/richard-cutler/agent-display/internal/version.Version=v1.0.0
//	-X github.com/richard-cutler/agent-display/internal/version.Commit=<git sha>
//	-X github.com/richard-cutler/agent-display/internal/version.NoVNC=<noVNC version from web/package.json>
var (
	Version = devVersion
	Commit  = unknown
	NoVNC   = unknown
)

func init() {
	if info, ok := debug.ReadBuildInfo(); ok {
		Version, Commit = fromBuildInfo(info, Version, Commit)
	}
}

// commitLen is how many characters of a revision Commit keeps, the
// length the go command uses in pseudo-versions.
const commitLen = 12

// pseudoVersion matches the end of a pseudo-version such as
// v0.0.0-20260102150405-0123456789ab, with or without a +dirty suffix,
// and captures the revision.
var pseudoVersion = regexp.MustCompile(`[-.]\d{14}-([0-9a-f]{12})(\+dirty)?$`)

// fromBuildInfo returns version and commit with each one that still has
// its default replaced by what info says, when it says anything.
//
// The version is the main module's: a tag for `go install
// module/cmd/agent-display@v0.1.0`, a pseudo-version for an untagged
// commit, and absent ("(devel)" or empty) for test binaries and builds
// outside version control. The commit is the vcs.revision setting of a
// build in a checkout, or else the revision at the end of a
// pseudo-version.
func fromBuildInfo(info *debug.BuildInfo, version, commit string) (string, string) {
	main := info.Main.Version
	if main == "(devel)" {
		main = ""
	}
	if version == devVersion && main != "" {
		version = main
	}
	if commit != unknown {
		return version, commit
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" && s.Value != "" {
			return version, s.Value[:min(len(s.Value), commitLen)]
		}
	}
	if m := pseudoVersion.FindStringSubmatch(main); m != nil {
		commit = m[1]
	}
	return version, commit
}
