//go:build darwin

package harness

import (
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

func hostInfo() (memTotal uint64, cpuModel string) {
	if v, err := syscall.Sysctl("hw.memsize"); err == nil {
		memTotal, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
	}
	if v, err := syscall.Sysctl("machdep.cpu.brand_string"); err == nil {
		cpuModel = v
	}
	return memTotal, cpuModel
}
