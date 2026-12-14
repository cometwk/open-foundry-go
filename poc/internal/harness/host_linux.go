//go:build linux

package harness

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// residentSet returns the current RSS in bytes from /proc/self/statm.
func residentSet() uint64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}

// peakResidentSet returns getrusage's max RSS; Linux reports it in kilobytes.
func peakResidentSet() uint64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return uint64(ru.Maxrss) * 1024
}

func hostInfo() (memTotal uint64, cpuModel string) {
	if data, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if v, ok := strings.CutPrefix(line, "MemTotal:"); ok {
				kb, _ := strconv.ParseUint(strings.TrimSpace(strings.TrimSuffix(v, "kB")), 10, 64)
				memTotal = kb * 1024
			}
		}
	}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if v, ok := strings.CutPrefix(line, "model name"); ok {
				if _, after, found := strings.Cut(v, ":"); found {
					cpuModel = strings.TrimSpace(after)
				}
			}
		}
	}
	return memTotal, cpuModel
}
