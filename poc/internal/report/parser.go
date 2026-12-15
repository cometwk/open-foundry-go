package report

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Log is a parsed `go test -v` log: the POCMETRIC stream of every stage,
// counted verdict lines of the test runner, and nothing else. The log is the
// single authoritative metric source of the validation report.
type Log struct {
	// Stages maps a stage to its metrics, one value per name. A name emitted
	// more than once (a repeated run inside the same log) keeps its last
	// value.
	Stages map[string]map[string]string
	// Order lists the stages in order of first appearance.
	Order []string
	// Repeats counts, per stage, the metric lines that overwrote an earlier
	// value of the same name.
	Repeats map[string]int
	// Skips is the number of `--- SKIP:` lines.
	Skips int
	// Failures is the number of `--- FAIL:` lines, subtests included.
	Failures int
}

// Parse reads a `go test -v` log and collects every POCMETRIC line. Ordinary
// test output, t.Log debug lines and malformed fragments are ignored; a
// metric whose stage is not one of the validation stages (the "env"
// fingerprint, for example) is kept but never gates the report.
func Parse(r io.Reader) (*Log, error) {
	log := &Log{Stages: map[string]map[string]string{}, Repeats: map[string]int{}}
	sc := bufio.NewScanner(r)
	// A metric value may carry a query plan or a long note.
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "--- SKIP:") {
			log.Skips++
		}
		if strings.Contains(line, "--- FAIL:") {
			log.Failures++
		}
		m, ok := ParseLine(line)
		if !ok {
			continue
		}
		stage, seen := log.Stages[m.Stage]
		if !seen {
			stage = map[string]string{}
			log.Stages[m.Stage] = stage
			log.Order = append(log.Order, m.Stage)
		}
		if _, dup := stage[m.Name]; dup {
			log.Repeats[m.Stage]++
		}
		stage[m.Name] = m.Value
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("report: read log: %w", err)
	}
	return log, nil
}

// Get returns the value of one metric and whether the log carries it.
func (l *Log) Get(stage, name string) (string, bool) {
	v, ok := l.Stages[stage][name]
	return v, ok && v != ""
}

// Text returns the value of one metric, or fallback when it is absent.
func (l *Log) Text(stage, name, fallback string) string {
	if v, ok := l.Get(stage, name); ok {
		return v
	}
	return fallback
}

// Has reports whether stage emitted name with a non-empty value.
func (l *Log) Has(stage, name string) bool {
	_, ok := l.Get(stage, name)
	return ok
}

// Number parses one metric as a float64; ok is false when the metric is
// absent or not a number.
func (l *Log) Number(stage, name string) (v float64, ok bool) {
	text, present := l.Get(stage, name)
	if !present {
		return 0, false
	}
	v, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// GateError lists why a log is not a complete full-tier run.
type GateError struct {
	Problems []string
}

// Error renders every problem on its own line.
func (e *GateError) Error() string {
	return "report: the log is not a complete full-tier run:\n  - " + strings.Join(e.Problems, "\n  - ")
}

// Gate verifies that the log is a complete full-tier run and returns a
// *GateError naming every problem otherwise: a missing stage, a stage that
// is not in mode=full, a skipped or failed test, or a missing required
// metric. The report generator refuses to produce a Go/No-Go conclusion
// from a log that does not pass.
func (l *Log) Gate() error {
	var problems []string
	for _, stage := range Stages {
		metrics, ok := l.Stages[stage]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: no metrics in the log", stage))
			continue
		}
		// An absent mode line is a missing required metric, reported once
		// by the loop below.
		if mode := metrics[MMode]; mode != "" && mode != ModeFull {
			problems = append(problems, fmt.Sprintf("%s: mode=%s, want %s", stage, mode, ModeFull))
		}
		for _, name := range Required(stage) {
			if v, ok := metrics[name]; !ok || v == "" {
				problems = append(problems, fmt.Sprintf("%s: metric %q missing", stage, name))
			}
		}
	}
	if l.Skips > 0 {
		problems = append(problems, fmt.Sprintf("%d skipped test(s) marked --- SKIP:", l.Skips))
	}
	if l.Failures > 0 {
		problems = append(problems, fmt.Sprintf("%d failed test(s) marked --- FAIL:", l.Failures))
	}
	if len(problems) == 0 {
		return nil
	}
	return &GateError{Problems: problems}
}

// Benchmark is one result line of a `go test -bench` run.
type Benchmark struct {
	// Name is the benchmark name without the -GOMAXPROCS suffix, e.g.
	// "BenchmarkStage7Hop/H1".
	Name string
	// Iterations is b.N of the measurement.
	Iterations int
	// NSPerOp is the reported ns/op.
	NSPerOp float64
	// BytesPerOp and AllocsPerOp are the -benchmem figures; HasMem reports
	// whether the log carried them.
	BytesPerOp, AllocsPerOp float64
	HasMem                  bool
}

// ParseBenchmarks reads the benchmark result lines of a `go test -bench`
// log: "BenchmarkX/N  <iters>  <ns> ns/op  <bytes> B/op  <allocs> allocs/op".
func ParseBenchmarks(r io.Reader) ([]Benchmark, error) {
	var out []Benchmark
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") {
			continue
		}
		iters, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		b := Benchmark{Name: trimGOMAXPROCS(fields[0]), Iterations: iters}
		for i := 2; i+1 < len(fields); i++ {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				continue
			}
			switch fields[i+1] {
			case "ns/op":
				b.NSPerOp = v
			case "B/op":
				b.BytesPerOp, b.HasMem = v, true
			case "allocs/op":
				b.AllocsPerOp, b.HasMem = v, true
			}
		}
		if b.NSPerOp > 0 {
			out = append(out, b)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("report: read benchmark log: %w", err)
	}
	return out, nil
}

// trimGOMAXPROCS removes the "-N" suffix the go test runner appends to
// benchmark names.
func trimGOMAXPROCS(name string) string {
	if i := strings.LastIndexByte(name, '-'); i > len("Benchmark") {
		return name[:i]
	}
	return name
}
