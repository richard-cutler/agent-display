// Package helperbin provides the Linux agent-display binary that the
// Docker backend copies into its container as the helper. On Linux it is
// the running binary itself. A darwin release build embeds the
// compressed linux-amd64 and linux-arm64 binaries, which `make dist`
// builds into this directory first and then embeds with the build tag
// embedhelper; a darwin build without them (a development build) can
// still use the backend with EnvBinary naming a Linux binary.
package helperbin

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
)

// EnvBinary names a Linux agent-display binary to use as the helper in
// place of the built-in one.
const EnvBinary = "AGENT_DISPLAY_HELPER_BINARY"

// maxBinary bounds a helper binary.
const maxBinary = 256 << 20

// Helper is a Linux agent-display binary.
type Helper struct {
	Data []byte
	// Hash is the first 16 hex digits of Data's SHA-256.
	Hash string
}

// For returns the helper for a container of architecture arch (amd64 or
// arm64). getenv reads EnvBinary.
func For(arch string, getenv func(string) string) (Helper, error) {
	var data []byte
	var err error
	switch {
	case getenv(EnvBinary) != "":
		data, err = readFile(getenv(EnvBinary))
		if err != nil {
			return Helper{}, fmt.Errorf("%s: %w", EnvBinary, err)
		}
	case runtime.GOOS == "linux" && runtime.GOARCH == arch:
		exe, err := os.Executable()
		if err != nil {
			return Helper{}, err
		}
		if data, err = readFile(strings.TrimSuffix(exe, " (deleted)")); err != nil {
			return Helper{}, err
		}
	default:
		gz := compressed(arch)
		if gz == nil {
			return Helper{}, fmt.Errorf("this agent-display build has no Linux %s helper for the Docker container (a development build): use a release build, build with `make dist`, or set %s to a Linux agent-display binary for %s", arch, EnvBinary, arch)
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			return Helper{}, err
		}
		if data, err = io.ReadAll(io.LimitReader(zr, maxBinary+1)); err != nil {
			return Helper{}, err
		}
	}
	if err := check(data, arch); err != nil {
		return Helper{}, err
	}
	sum := sha256.Sum256(data)
	return Helper{Data: data, Hash: hex.EncodeToString(sum[:8])}, nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBinary+1))
}

// check makes sure data is a Linux executable for arch.
func check(data []byte, arch string) error {
	if len(data) > maxBinary {
		return fmt.Errorf("the helper binary is over %d bytes", maxBinary)
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("the helper is not a Linux binary: %w", err)
	}
	want := map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}[arch]
	if f.Machine != want || f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return fmt.Errorf("the helper binary is not a Linux %s executable", arch)
	}
	return nil
}
