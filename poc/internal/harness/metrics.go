package harness

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openfoundry/poc/internal/report"
)

// Environment switches (KTD-7).
const (
	// EnvFull selects the full-scale tier; any other value runs the smoke tier.
	EnvFull = "POC_FULL"
	// EnvVectorDB optionally names the path stage 4 persists the full vector database to.
	EnvVectorDB = "POC_VECTOR_DB"
)

// Full reports whether POC_FULL=1 selects the full-scale tier.
func Full() bool { return os.Getenv(EnvFull) == "1" }

// Mode names the active tier.
func Mode() string {
	if Full() {
		return report.ModeFull
	}
	return report.ModeSmoke
}

// Scale returns full in the full tier and smoke otherwise.
func Scale(smoke, full int) int {
	if Full() {
		return full
	}
	return smoke
}

// Emit prints one structured metric through t, so it lands in `go test -v`
// output for the report generator. Values are flattened to a single line.
func Emit(t testing.TB, stage, name string, value any) {
	t.Helper()
	EmitValue(t, stage, name, fmt.Sprint(value))
}

// EmitValue prints a metric whose value is already a string.
func EmitValue(t testing.TB, stage, name, value string) {
	t.Helper()
	t.Log(report.Metric{Stage: stage, Name: name, Value: strings.Join(strings.Fields(value), " ")})
}

// PinnedVersions lists the upstream module versions go.mod locks. Test
// binaries carry no module metadata (debug.ReadBuildInfo reports no
// dependencies), so the fingerprint cites them from here;
// TestPinnedVersions_MatchGoMod keeps the two in step.
var PinnedVersions = []struct{ Path, Version string }{
	{"gosqlite.org", "v0.14.0"},
	{"modernc.org/sqlite", "v1.54.0"},
	{"github.com/vmikhailov/cypher-sql-go", "v0.6.0"},
	{"github.com/go-ego/gse", "v1.3.3"},
}

// EmitEnv prints the environment fingerprint (stage "env"): toolchain,
// hardware, library versions, engine versions when db is non-nil, and tier.
func EmitEnv(ctx context.Context, t testing.TB, db DBTX) {
	t.Helper()
	put := func(name, value string) { Emit(t, report.StageEnv, name, value) }
	memTotal, cpuModel := hostInfo()
	put("goos", runtime.GOOS)
	put("goarch", runtime.GOARCH)
	put("ncpu", strconv.Itoa(runtime.NumCPU()))
	put("go_version", runtime.Version())
	put("cgo_enabled", strconv.FormatBool(CGOEnabled))
	put("race_enabled", strconv.FormatBool(RaceEnabled))
	put("cpu_model", cpuModel)
	put("mem_total_gb", strconv.FormatUint(memTotal/(1<<30), 10))
	put("mode", Mode())
	if db != nil {
		for _, probe := range []struct{ name, sql string }{
			{"sqlite_version", "SELECT sqlite_version()"},
			{"sqlite_vec_version", "SELECT vec_version()"},
		} {
			var v string
			if err := db.QueryRowContext(ctx, probe.sql).Scan(&v); err == nil {
				put(probe.name, v)
			} else {
				put(probe.name, "unavailable: "+err.Error())
			}
		}
	}
	for _, dep := range PinnedVersions {
		put("version_"+dep.Path, dep.Version)
	}
}

// TotalMemory returns the host's physical memory in bytes, 0 when unknown.
func TotalMemory() uint64 {
	total, _ := hostInfo()
	return total
}

// ErrNoSamples is returned by Percentiles for an empty sample set.
var ErrNoSamples = errors.New("harness: no latency samples")

// Latency holds nearest-rank percentiles of a sample set.
type Latency struct {
	P50, P95, P99 time.Duration
	N             int
}

// Percentiles computes the nearest-rank P50, P95 and P99 of samples without
// modifying them.
func Percentiles(samples []time.Duration) (Latency, error) {
	if len(samples) == 0 {
		return Latency{}, ErrNoSamples
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	at := func(q float64) time.Duration {
		rank := int(math.Ceil(q*float64(len(sorted)))) - 1
		return sorted[min(max(rank, 0), len(sorted)-1)]
	}
	return Latency{P50: at(0.50), P95: at(0.95), P99: at(0.99), N: len(sorted)}, nil
}

// Millis formats d as milliseconds with three decimals.
func Millis(d time.Duration) string {
	return strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', 3, 64)
}

// EmitPercentiles prints P50, P95 and P99 of l in milliseconds under
// "<prefix>_p50_ms<suffix>" (likewise p95, p99) and the sample count under
// "<prefix>_samples<suffix>".
func (l Latency) EmitPercentiles(t testing.TB, stage, prefix, suffix string) {
	t.Helper()
	Emit(t, stage, prefix+"_p50_ms"+suffix, Millis(l.P50))
	Emit(t, stage, prefix+"_p95_ms"+suffix, Millis(l.P95))
	Emit(t, stage, prefix+"_p99_ms"+suffix, Millis(l.P99))
	Emit(t, stage, prefix+"_samples"+suffix, l.N)
}

// MemSample is a memory checkpoint in bytes.
type MemSample struct {
	// HeapAlloc is bytes of allocated heap objects.
	HeapAlloc uint64
	// RSS is the current resident set size of the process, 0 when unknown.
	RSS uint64
	// PeakRSS is the high-water resident set size of the process.
	PeakRSS uint64
}

// SampleMem reads the runtime heap statistics and the process RSS.
func SampleMem() MemSample {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return MemSample{HeapAlloc: ms.HeapAlloc, RSS: residentSet(), PeakRSS: peakResidentSet()}
}

// EmitMem prints the heap and RSS of m in megabytes under
// "mem_heap_alloc_<checkpoint>_mb" and "mem_rss_<checkpoint>_mb".
func (m MemSample) EmitMem(t testing.TB, stage, checkpoint string) {
	t.Helper()
	Emit(t, stage, "mem_heap_alloc_"+checkpoint+"_mb", MegaBytes(m.HeapAlloc))
	Emit(t, stage, "mem_rss_"+checkpoint+"_mb", MegaBytes(m.RSS))
}

// MegaBytes formats bytes as megabytes with one decimal.
func MegaBytes(b uint64) string {
	return strconv.FormatFloat(float64(b)/(1<<20), 'f', 1, 64)
}
