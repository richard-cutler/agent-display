package proto

import (
	"os"
	"strings"
)

func readHost() {
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		hostBootID = strings.TrimSpace(string(b))
	}
	if l, err := os.Readlink("/proc/self/ns/pid"); err == nil {
		hostPIDNS = l
	}
}
