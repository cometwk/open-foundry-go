// Command genreport renders poc/docs/poc-validation-report.md from the
// `go test -v` log of a POC_FULL=1 run of the PoC validation suite. It
// refuses to write a report when the log is not a complete full-tier run (a
// missing stage, mode=smoke, a skipped or failed test, or a missing required
// metric) and exits 1 with the list of problems, so no conclusion can be
// drawn from an incomplete run.
//
// Usage:
//
//	GOWORK=off CGO_ENABLED=0 go run ./cmd/genreport \
//	  -in /tmp/poc-full.log -bench-in /tmp/poc-bench.log -out docs/poc-validation-report.md
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/openfoundry/poc/internal/report"
)

func main() {
	in := flag.String("in", "", "`go test -v` log of a POC_FULL=1 run (required)")
	benchIn := flag.String("bench-in", "", "optional `go test -bench` log for the G5 appendix")
	out := flag.String("out", "", "output `path`; empty writes to stdout")
	flag.Parse()
	if *in == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*in, *benchIn, *out); err != nil {
		fmt.Fprintln(os.Stderr, "genreport:", err)
		os.Exit(1)
	}
}

func run(in, benchIn, out string) error {
	f, err := os.Open(in)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer f.Close()
	log, err := report.Parse(f)
	if err != nil {
		return err
	}
	if err := log.Gate(); err != nil {
		return err
	}
	var benches []report.Benchmark
	if benchIn != "" {
		benches, err = parseBenchmarks(benchIn)
		if err != nil {
			return err
		}
	}
	text := report.Render(log, benches)
	if out == "" {
		_, err = fmt.Print(text)
		return err
	}
	if dir := filepath.Dir(out); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
	}
	if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	fmt.Fprintf(os.Stderr, "genreport: wrote %s\n", out)
	return nil
}

// parseBenchmarks reads the G5 log; a log without a single benchmark result
// is an error rather than a silently missing appendix.
func parseBenchmarks(path string) ([]report.Benchmark, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open benchmark log: %w", err)
	}
	defer f.Close()
	benches, err := report.ParseBenchmarks(f)
	if err != nil {
		return nil, err
	}
	if len(benches) == 0 {
		return nil, fmt.Errorf("benchmark log %s carries no Benchmark result lines", path)
	}
	return benches, nil
}
