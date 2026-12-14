//go:build darwin

package harness

import (
	"encoding/binary"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// residentSet returns the current RSS in bytes. ps is the only CGO-free
// source of the live value on macOS; getrusage reports just the peak.
func residentSet() uint64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kb, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0
	}
	return kb * 1024
}

// peakResidentSet returns getrusage's max RSS; darwin reports it in bytes.
func peakResidentSet() uint64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return uint64(ru.Maxrss)
}

// hostInfo returns the physical memory size and the CPU model name. hw.memsize
// is an integer sysctl: Sysctl hands back its raw little-endian bytes with the
// trailing zero trimmed, not a decimal string.
func hostInfo() (memTotal uint64, cpuModel string) {
	if raw, err := syscall.Sysctl("hw.memsize"); err == nil && len(raw) > 0 && len(raw) <= 8 {
		var buf [8]byte
		copy(buf[:], raw)
		memTotal = binary.LittleEndian.Uint64(buf[:])
	}
	if v, err := syscall.Sysctl("machdep.cpu.brand_string"); err == nil {
		cpuModel = v
	}
	return memTotal, cpuModel
}
