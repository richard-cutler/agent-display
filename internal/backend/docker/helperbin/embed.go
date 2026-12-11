//go:build darwin && embedhelper

package helperbin

import _ "embed"

// The Linux binaries `make dist` builds and gzips here before it builds
// the darwin ones.
var (
	//go:embed agent-display-linux-amd64.gz
	amd64Binary []byte
	//go:embed agent-display-linux-arm64.gz
	arm64Binary []byte
)

func compressed(arch string) []byte {
	switch arch {
	case "amd64":
		return amd64Binary
	case "arm64":
		return arm64Binary
	}
	return nil
}
