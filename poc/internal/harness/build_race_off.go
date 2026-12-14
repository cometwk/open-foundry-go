//go:build !race

package harness

// RaceEnabled reports whether the binary was built with the race detector.
const RaceEnabled = false
