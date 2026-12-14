//go:build !darwin && !linux

package harness

func residentSet() uint64        { return 0 }
func peakResidentSet() uint64    { return 0 }
func hostInfo() (uint64, string) { return 0, "unknown" }
