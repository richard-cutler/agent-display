//go:build !(darwin && embedhelper)

package helperbin

// compressed has no embedded binaries: Linux builds use themselves, and a
// darwin build without the embedhelper tag is a development build.
func compressed(arch string) []byte { return nil }
