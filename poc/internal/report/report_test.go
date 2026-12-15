package report

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/iotest"
)

// fullLog renders a synthetic complete full-tier log: every metric name
// Required lists for every stage, with the values of a passing run, wrapped
// in ordinary `go test -v` output. Like the harness, every stage emits the
// environment fingerprint first.
func fullLog() []string {
	var lines []string
	env := [][2]string{
		{"goos", "darwin"}, {"goarch", "arm64"}, {"ncpu", "14"}, {"go_version", "go1.26.4"},
		{"cgo_enabled", "false"}, {"race_enabled", "false"}, {"cpu_model", "Apple M4 Pro"}, {"mem_total_gb", "48"},
		{MMode, ModeFull}, {"sqlite_version", "3.53.3"}, {"sqlite_vec_version", "v0.1.9"},
		{"version_gosqlite.org", "v0.14.0"}, {"version_modernc.org/sqlite", "v1.54.0"},
		{"version_github.com/vmikhailov/cypher-sql-go", "v0.6.0"}, {"version_github.com/go-ego/gse", "v1.3.3"},
	}
	for _, stage := range Stages {
		lines = append(lines, "=== RUN   Test"+stage)
		for _, e := range env {
			lines = append(lines, "    metrics.go:74: "+Metric{StageEnv, e[0], e[1]}.String())
		}
		for _, name := range Required(stage) {
			lines = append(lines, "    stage_test.go:12: "+Metric{stage, name, sampleValue(stage, name)}.String())
		}
		lines = append(lines, "--- PASS: Test"+stage+" (1.00s)")
	}
	lines = append(lines,
		"    stage2_test.go:99: "+Metric{Stage2, S2FeatureMatch + S2FeatureNoteSuffix, "multi-type [:A|B] compiles to JOIN SQL"}.String(),
		"    stage4_test.go:99: "+Metric{Stage4, S4VectorsTotal, "100000"}.String(),
		"PASS",
		"ok  \tgithub.com/openfoundry/poc\t1.000s",
	)
	return lines
}

// sampleValue gives a required metric the value it has in a passing run.
func sampleValue(stage, name string) string {
	switch name {
	case MMode:
		return ModeFull
	case S6PathBZeroDrift:
		return "true"
	case S6TypedAPITxBoundary:
		return "not_joinable"
	case S6PathA1Status:
		return "self_deadlock_reproduced"
	case S6PathA2Status:
		return "drift_detected"
	case S3ColocatedSupported:
		return "false"
	case S4RecallAt10Cold, S4RecallAt10Hot, S5MappingPrecision:
		return "1.0000"
	case S7FilterJSONPlan:
		return "SCAN c"
	case S7FilterPromotedPlan:
		return "SEARCH c USING INDEX idx_nodes_kind (kind=? AND tier=?)"
	}
	for _, feature := range S2Features {
		if name == feature {
			return CoverSupported
		}
	}
	switch {
	case strings.HasSuffix(name, "_truncated"):
		return "false"
	case strings.HasSuffix(name, "_error_rate"):
		return "0"
	case name == MStatus || strings.HasSuffix(name, "_status"):
		return StatusPass
	}
	return "1"
}

func parseLines(t *testing.T, lines []string) *Log {
	t.Helper()
	log, err := Parse(strings.NewReader(strings.Join(lines, "\n") + "\n"))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return log
}

// removeMetric drops every emission of one metric from the log.
func removeMetric(lines []string, stage, name string) []string {
	var out []string
	for _, line := range lines {
		if m, ok := ParseLine(line); ok && m.Stage == stage && m.Name == name {
			continue
		}
		out = append(out, line)
	}
	return out
}

// replaceMetric rewrites every emission of one metric, including a removal
// when value is empty.
func replaceMetric(lines []string, stage, name, value string) []string {
	var out []string
	for _, line := range lines {
		if m, ok := ParseLine(line); ok && m.Stage == stage && m.Name == name {
			if value != "" {
				out = append(out, "    x_test.go:1: "+Metric{stage, name, value}.String())
			}
			continue
		}
		out = append(out, line)
	}
	return out
}

// checkTables verifies the shape of every Markdown table in text: each
// block starts with a header and a separator row, and every row carries
// exactly as many unescaped pipes as its header (a value pipe that escaped
// cell() would shift the columns).
func checkTables(t *testing.T, text string) {
	t.Helper()
	pipes := func(line string) int {
		return strings.Count(strings.ReplaceAll(line, `\|`, ""), "|")
	}
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "|") {
			continue
		}
		start, want := i, pipes(lines[i])
		for ; i < len(lines) && strings.HasPrefix(lines[i], "|"); i++ {
			if got := pipes(lines[i]); got != want {
				t.Errorf("line %d: table row has %d pipes, header has %d: %s", i+1, got, want, lines[i])
			}
		}
		if i-start < 2 {
			t.Errorf("table at line %d has no separator row", start+1)
		}
	}
}

func TestParseFullLogPassesGate(t *testing.T) {
	log := parseLines(t, fullLog())
	if err := log.Gate(); err != nil {
		t.Fatalf("a complete full-tier log must pass the gate: %v", err)
	}
	if got := log.Text(Stage4, S4VectorsTotal, ""); got != "100000" {
		t.Errorf("stage4 vectors_total = %q, want the last emitted value 100000", got)
	}
	if got, _ := log.Get(Stage2, S2FeatureMatch+S2FeatureNoteSuffix); got != "multi-type [:A|B] compiles to JOIN SQL" {
		t.Errorf("a value keeps its pipes, got %q", got)
	}
	if log.Skips != 0 || log.Failures != 0 {
		t.Errorf("--- PASS lines are not skips or failures: skips=%d failures=%d", log.Skips, log.Failures)
	}
	want := append([]string{StageEnv}, Stages...)
	if strings.Join(log.Order, ",") != strings.Join(want, ",") {
		t.Errorf("stage order = %v, want %v", log.Order, want)
	}
}

func TestParseIgnoresNoiseAndCountsRepeats(t *testing.T) {
	lines := fullLog()
	lines = append(lines,
		"noise without the prefix",
		"    x_test.go:3: POCMETRIC looks like a metric but has no separator",
		"    x_test.go:4: POCMETRIC|stage1|only_two_parts",
		"    x_test.go:5: POCMETRIC|stage1||empty_name",
		"random text | with | pipes",
		"    x_test.go:6: "+Metric{"harness", "gc_pause_ms", "3"}.String(),
		"    x_test.go:7: "+Metric{Stage1, S1QueriesTotal, "42"}.String(),
		"    x_test.go:8: "+Metric{Stage1, S1QueriesTotal, "43"}.String(),
	)
	log := parseLines(t, lines)
	if _, ok := log.Stages["stage1"]["only_two_parts"]; ok {
		t.Errorf("a line with two parts is not a metric")
	}
	if got := log.Text(Stage1, S1QueriesTotal, ""); got != "43" {
		t.Errorf("repeated metric keeps its last value, got %q", got)
	}
	if got := log.Repeats[Stage1]; got != 2 {
		t.Errorf("Repeats[stage1] = %d, want 2 (the env repeats belong to the env stage)", got)
	}
	if got := log.Repeats[StageEnv]; got != 6*15 {
		t.Errorf("Repeats[env] = %d, want %d: seven stages re-emit the fifteen fingerprint lines", got, 6*15)
	}
	if got := log.Text("harness", "gc_pause_ms", ""); got != "3" {
		t.Errorf("a metric of a stage outside the checklist is kept, got %q", got)
	}
	if got := log.Order[len(log.Order)-1]; got != "harness" {
		t.Errorf("last stage = %q, want the unknown stage kept after the checklist stages", got)
	}
}

func TestParsePropagatesReaderErrors(t *testing.T) {
	if _, err := Parse(iotest.ErrReader(errors.New("disk gone"))); err == nil || !strings.Contains(err.Error(), "disk gone") {
		t.Fatalf("Parse must return the reader's error, got %v", err)
	}
}

func TestGateRejectsIncompleteLogs(t *testing.T) {
	all := func(stage string) func([]string) []string {
		return func(lines []string) []string {
			var out []string
			for _, line := range lines {
				if m, ok := ParseLine(line); ok && m.Stage == stage {
					continue
				}
				out = append(out, line)
			}
			return out
		}
	}
	appendLine := func(line string) func([]string) []string {
		return func(lines []string) []string { return append(append([]string{}, lines...), line) }
	}
	tests := []struct {
		name   string
		mutate func([]string) []string
		// want lists the problems in the order the gate must report them.
		want []string
	}{
		{"missing stage", all(Stage4), []string{"stage4: no metrics in the log"}},
		{"missing required metric", func(l []string) []string { return removeMetric(l, Stage4, S4RecallAt10Hot) },
			[]string{`stage4: metric "recall_at10_hot" missing`}},
		{"empty metric value", func(l []string) []string { return replaceMetric(l, Stage7, S7HybridQPS, " ") },
			[]string{`stage7: metric "hybrid_qps" missing`}},
		{"smoke tier", func(l []string) []string { return replaceMetric(l, Stage3, MMode, ModeSmoke) },
			[]string{"stage3: mode=smoke, want full"}},
		{"absent mode", func(l []string) []string { return removeMetric(l, Stage2, MMode) },
			[]string{`stage2: metric "mode" missing`}},
		{"skipped test", appendLine("--- SKIP: TestStage4VectorKNN (0.00s)"), []string{"1 skipped test(s) marked --- SKIP:"}},
		{"skipped subtest", appendLine("    --- SKIP: TestStage2Cypher/varlen (0.00s)"), []string{"1 skipped test(s) marked --- SKIP:"}},
		{"failed test", appendLine("--- FAIL: TestStage5HybridSearch (0.01s)"), []string{"1 failed test(s) marked --- FAIL:"}},
		{"failed subtest", appendLine("    --- FAIL: TestStage5HybridSearch/edge (0.01s)"), []string{"1 failed test(s) marked --- FAIL:"}},
		{"several problems", func(l []string) []string {
			return appendLine("--- SKIP: TestX (0.00s)")(all(Stage7)(l))
		}, []string{"stage7: no metrics in the log", "1 skipped test(s) marked --- SKIP:"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := parseLines(t, tc.mutate(fullLog()))
			err := log.Gate()
			var gateErr *GateError
			if !errors.As(err, &gateErr) {
				t.Fatalf("Gate() = %v, want a *GateError", err)
			}
			if len(gateErr.Problems) != len(tc.want) {
				t.Errorf("problems = %v, want %d problem(s) %v", gateErr.Problems, len(tc.want), tc.want)
			}
			for i, want := range tc.want {
				if i >= len(gateErr.Problems) || !strings.Contains(gateErr.Problems[i], want) {
					t.Errorf("problem %d = %q, want it to contain %q", i, gateErr.Problems[i], want)
				}
			}
			if !strings.HasPrefix(err.Error(), "report: the log is not a complete full-tier run") {
				t.Errorf("error text = %q, want it to name the cause", err.Error())
			}
		})
	}
}

func TestGateListsEveryMissingStageOfAnEmptyLog(t *testing.T) {
	log := parseLines(t, nil)
	err := log.Gate()
	var gateErr *GateError
	if !errors.As(err, &gateErr) {
		t.Fatalf("Gate() = %v, want a *GateError", err)
	}
	if len(gateErr.Problems) != len(Stages) {
		t.Fatalf("problems = %v, want one per stage", gateErr.Problems)
	}
	for i, stage := range Stages {
		if want := stage + ": no metrics in the log"; gateErr.Problems[i] != want {
			t.Errorf("problem %d = %q, want %q", i, gateErr.Problems[i], want)
		}
	}
}

func TestRenderFullLog(t *testing.T) {
	text := Render(parseLines(t, fullLog()), nil)
	for _, want := range []string{
		"# SQLite Cypher + Gosqlite PoC 验证报告",
		"## 1. 运行环境与复现命令",
		"## 2. 验证清单总览（7/7）",
		"## 3. 阶段 1：SQLite 兼容性与参数绑定",
		"## 4. 阶段 2：Cypher 8 类特性覆盖矩阵",
		"## 5. 阶段 3：中文分词与 `FTS5_TOKEN_COLOCATED` 边界",
		"## 6. 阶段 4：100,000 × 1 维向量 KNN：冷/热 Recall@10、延迟与三阶段内存",
		"## 7. 阶段 5：RRF 混合召回与 ID 映射",
		"## 8. 阶段 6：事务边界与残余风险",
		"### 8.3 残余风险：`SIGKILL` 与断电未覆盖",
		"## 9. 阶段 7：多跳、过滤对比、混合召回与并发",
		"## 10. 限制与风险",
		"## 11. Go / No-Go 决策建议：Go（有条件）",
		// The seven checklist items of poc/docs/poc.md.
		"SQLite 兼容性", "Cypher 覆盖", "FTS5 中文", "向量检索", "混合检索", "事务一致性", "性能",
		// Reproduction commands.
		"POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db",
		"go run ./cmd/genreport",
		// Evidence values reach the report.
		"multi-type [:A\\|B] compiles to JOIN SQL",
		"Apple M4 Pro",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	if strings.Contains(text, "附录 A") {
		t.Errorf("a report without benchmarks must not carry the G5 appendix")
	}
	if strings.Contains(text, "决策建议：No-Go") {
		t.Errorf("a passing log must not recommend No-Go")
	}
	checkTables(t, text)
	checkFormatted(t, text)
}

// checkFormatted fails on format verbs or Sprintf diagnostics that leaked
// into the report: a sentence assembled without Sprintf shows up here as a
// bare %s next to its arguments on a line of their own.
func checkFormatted(t *testing.T, text string) {
	t.Helper()
	for _, bad := range []string{"%!", "%s", "%d", "%g", "%.2f", "%.4f", "%.6f"} {
		if strings.Contains(text, bad) {
			t.Errorf("report contains the unformatted verb %q", bad)
		}
	}
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name   string
		mutate func([]string) []string
		want   string
	}{
		{"failed stage", func(l []string) []string { return replaceMetric(l, Stage3, MStatus, StatusFail) }, "阶段 stage3 的 status=fail"},
		{"low hot recall", func(l []string) []string { return replaceMetric(l, Stage4, S4RecallAt10Hot, "0.9100") }, "热态 Recall@10 = 0.9100"},
		{"low cold recall", func(l []string) []string { return replaceMetric(l, Stage4, S4RecallAt10Cold, "0.9000") }, "冷态 Recall@10 = 0.9000"},
		{"path b drift", func(l []string) []string { return replaceMetric(l, Stage6, S6PathBZeroDrift, "false") }, "`path_b_zero_drift=false`"},
		{"concurrent rmw failed", func(l []string) []string { return replaceMetric(l, Stage6, S6ConcurrentRMW, StatusFail) }, "`concurrent_rmw_status=fail`"},
		{"mapping below one", func(l []string) []string { return replaceMetric(l, Stage5, S5MappingPrecision, "0.9980") }, "ID 映射精度 = 0.9980"},
		{"truncated hops", func(l []string) []string {
			return replaceMetric(l, Stage7, "hop5_truncated", "true")
		}, "5 跳查询的返回行数"},
		{"reader errors", func(l []string) []string {
			return replaceMetric(l, Stage7, "read32_error_rate", "0.0100")
		}, "`read32_error_rate=0.0100`"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			log := parseLines(t, tc.mutate(fullLog()))
			// A wrong value is still a complete log: the gate passes and the
			// decision, not the gate, has to catch it.
			if err := log.Gate(); err != nil {
				t.Fatalf("gate: %v", err)
			}
			d := log.Decide()
			if d.Go {
				t.Fatalf("Decide() recommends Go, want a blocker")
			}
			if len(d.Blockers) != 1 || !strings.Contains(d.Blockers[0], tc.want) {
				t.Errorf("blockers = %v, want one containing %q", d.Blockers, tc.want)
			}
			text := Render(log, nil)
			if !strings.Contains(text, "## 11. Go / No-Go 决策建议：No-Go") {
				t.Errorf("the report must carry the No-Go heading")
			}
			if !strings.Contains(text, tc.want) {
				t.Errorf("the report must list the blocker %q", tc.want)
			}
		})
	}
}

func TestDecideGoListsConditions(t *testing.T) {
	log := parseLines(t, fullLog())
	d := log.Decide()
	if !d.Go || len(d.Blockers) != 0 {
		t.Fatalf("Decide() = %+v, want Go without blockers", d)
	}
	joined := strings.Join(d.Conditions, "\n")
	for _, want := range []string{"Path B", "`FTS5_TOKEN_COLOCATED`", "`SIGKILL`"} {
		if !strings.Contains(joined, want) {
			t.Errorf("conditions lack %q:\n%s", want, joined)
		}
	}
	if len(log.limitedFeatures()) != 0 {
		t.Errorf("supported features must not be listed as limited: %v", log.limitedFeatures())
	}
	// Limited features, a measurable WAL penalty and a hydration shape other
	// than the plan's all become conditions.
	limited := replaceMetric(fullLog(), Stage2, S2FeatureUnwind, CoverLimited)
	limited = replaceMetric(limited, Stage2, S2FeatureWith, CoverLimited)
	limited = append(limited, "    x_test.go:1: "+Metric{Stage7, S7WalGrowthSlowdown, "1.90"}.String())
	limited = append(limited, "    x_test.go:1: "+Metric{Stage5, "hydration_shape", "in_list"}.String())
	limited = append(limited, "    x_test.go:1: "+Metric{Stage7, "wal_growth_knn_p50_ms_commits_0", "18.84"}.String())
	limited = append(limited, "    x_test.go:1: "+Metric{Stage7, "wal_growth_knn_p50_ms_commits_250", "24.66"}.String())
	limited = append(limited, "    x_test.go:1: "+Metric{Stage7, "wal_growth_knn_p50_ms_commits_1000", "35.77"}.String())
	limited = append(limited,
		"    x_test.go:1: "+Metric{Stage7, S7PeakSpeedup, "2.53"}.String(),
		"    x_test.go:1: "+Metric{Stage7, S7PeakReaders, "8"}.String(),
		"    x_test.go:1: "+Metric{Stage7, "rw32_after_checkpoint_p50_ms", "356.123"}.String(),
		"    x_test.go:1: "+Metric{Stage7, fmt.Sprintf(S7HybridWalResidentMs, "p50"), "21.5"}.String(),
		"    x_test.go:1: "+Metric{Stage7, S7HybridP50MS, "20.0"}.String())
	log = parseLines(t, limited)
	if got := strings.Join(log.limitedFeatures(), ","); got != "with,unwind" {
		t.Errorf("limitedFeatures() = %q, want with,unwind in checklist order", got)
	}
	if steps := log.walGrowthSteps(); len(steps) != 3 || steps[0] != 0 || steps[1] != 250 || steps[2] != 1000 {
		t.Errorf("walGrowthSteps() = %v, want ascending [0 250 1000]", steps)
	}
	joined = strings.Join(log.Decide().Conditions, "\n")
	for _, want := range []string{"2 类特性受限（with、unwind）", "1.90×", "`in_list` 形态", "2.53×（8 个读者）"} {
		if !strings.Contains(joined, want) {
			t.Errorf("conditions lack %q:\n%s", want, joined)
		}
	}
	text := Render(log, nil)
	if !strings.Contains(text, "读延迟随提交数单调上升") {
		t.Errorf("a rising WAL growth table must be described as monotonic")
	}
	if !strings.Contains(text, "读写 ×32（截断 checkpoint 之后）") {
		t.Errorf("the checkpointed rw32 phase must be listed when the log carries it")
	}
	// 21.5 ms before the checkpoint against 20.0 ms after is within 10%.
	if !strings.Contains(text, "截断 checkpoint 前后的串行延迟基本相同") {
		t.Errorf("an equal pre/post-checkpoint latency must be reported as such")
	}
	checkTables(t, text)
	checkFormatted(t, text)
}

func TestParseBenchmarks(t *testing.T) {
	in := `goos: darwin
goarch: arm64
pkg: github.com/openfoundry/poc
BenchmarkStage7Hop/H1-14          	    9406	    122220 ns/op	     688 B/op	      31 allocs/op
BenchmarkStage7HybridSearch-14    	  100	  25984167 ns/op	 1834200 B/op	     21562 allocs/op
BenchmarkStage7Filter/JSON-14    	   1000	   3370123.5 ns/op
BenchmarkBroken-14   abc   1 ns/op
BenchmarkNoTime-14   1000   3.37 ms
PASS
`
	benches, err := ParseBenchmarks(strings.NewReader(in))
	if err != nil {
		t.Fatalf("ParseBenchmarks: %v", err)
	}
	if len(benches) != 3 {
		t.Fatalf("parsed %d benchmarks, want 3 (lines without ns/op are skipped): %+v", len(benches), benches)
	}
	want := []Benchmark{
		{Name: "BenchmarkStage7Hop/H1", Iterations: 9406, NSPerOp: 122220, BytesPerOp: 688, AllocsPerOp: 31, HasMem: true},
		{Name: "BenchmarkStage7HybridSearch", Iterations: 100, NSPerOp: 25984167, BytesPerOp: 1834200, AllocsPerOp: 21562, HasMem: true},
		{Name: "BenchmarkStage7Filter/JSON", Iterations: 1000, NSPerOp: 3370123.5, HasMem: false},
	}
	for i, w := range want {
		if benches[i] != w {
			t.Errorf("benchmark %d = %+v, want %+v", i, benches[i], w)
		}
	}
	text := Render(parseLines(t, fullLog()), benches)
	if !strings.Contains(text, "## 附录 A：Go 基准（G5，`-benchmem`）") {
		t.Errorf("benchmarks must produce the appendix")
	}
	for _, want := range []string{"`BenchmarkStage7Hop/H1`", "9,406", "122.22 µs", "1,834,200 B", "3.370 ms"} {
		if !strings.Contains(text, want) {
			t.Errorf("appendix lacks %q", want)
		}
	}
	checkTables(t, text)
}

// TestRealSmokeLog parses a captured log of a real smoke run of the suite
// (testdata/smoke.txt). Its only gate problems must be the seven mode=smoke
// lines: that proves the stages really emit every metric name Required
// lists, and that rendering copes with real values (pipes, quotes, plans).
func TestRealSmokeLog(t *testing.T) {
	raw, err := os.ReadFile("testdata/smoke.txt")
	if err != nil {
		t.Fatalf("read the fixture: %v", err)
	}
	log, err := Parse(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(log.Order) != len(Stages)+1 || log.Order[0] != StageEnv {
		t.Errorf("stages = %v, want the env fingerprint and the seven stages", log.Order)
	}
	gateErr, ok := log.Gate().(*GateError)
	if !ok {
		t.Fatalf("a smoke log must fail the gate")
	}
	smoke := regexp.MustCompile(`^stage[1-7]: mode=smoke, want full$`)
	var other []string
	for _, p := range gateErr.Problems {
		if !smoke.MatchString(p) {
			other = append(other, p)
		}
	}
	if len(other) > 0 || len(gateErr.Problems) != len(Stages) {
		t.Errorf("the real stages must emit every required metric; unexpected problems: %v", other)
	}
	text := Render(log, nil)
	for _, want := range []string{
		"multi-type [:A\\|B], undirected",
		"jieba / zh_s",
		"```cypher\nMATCH (c:Chunk) WHERE c.id IN $chunk_ids",
		"SEARCH c USING INDEX sqlite_autoindex_nodes_1 (id=?)\nLIST SUBQUERY 1\n",
		"self_deadlock_reproduced",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	// The real log carries every evidence line of every stage, so this is
	// the rendering path a full-tier run takes.
	for _, want := range []string{"读写混跑要配合 checkpoint", "读路径吞吐有上限", "向量规模成本"} {
		if !strings.Contains(text, want) {
			t.Errorf("the real stage 4/7 evidence must reach the conditions: %q", want)
		}
	}
	checkTables(t, text)
	checkFormatted(t, text)
}

// TestReadScalingWording pins both branches of the read-scaling statement:
// the wording follows the measured peak against the CPU count, never a
// fixed claim.
func TestReadScalingWording(t *testing.T) {
	scaling := append(fullLog(),
		"    x_test.go:1: "+Metric{Stage7, S7PeakSpeedup, "1.80"}.String(),
		"    x_test.go:1: "+Metric{Stage7, S7PeakReaders, "4"}.String())
	log := parseLines(t, scaling)
	if log.readScalesLinearly() {
		t.Fatalf("a 1.80x peak on 14 CPUs must not count as linear scaling")
	}
	joined := strings.Join(log.Decide().Conditions, "\n")
	if !strings.Contains(joined, "**读路径吞吐有上限**：并发只读的峰值是串行的 1.80×（4 个读者）") {
		t.Errorf("conditions lack the capped-throughput wording:\n%s", joined)
	}
	// The same peak on a 2-CPU machine is linear; the env fingerprint is
	// re-emitted per stage, so the last value wins.
	scaling = append(scaling, "    x_test.go:1: "+Metric{StageEnv, "ncpu", "2"}.String())
	text := Render(parseLines(t, scaling), nil)
	for _, want := range []string{"读路径在到达峰值前接近线性扩展", "**读路径吞吐峰值**：并发只读的峰值是串行的 1.80×（4 个读者）"} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q", want)
		}
	}
	if strings.Contains(text, "读路径不随核数线性扩展") {
		t.Errorf("a linear read path must not be called non-linear")
	}
}

func TestGroupInt(t *testing.T) {
	tests := map[string]string{
		"100000": "100,000", "1000": "1,000", "999": "999", "0": "0",
		"1234.5": "1,234.5", "-42": "-42", "-1234567": "-1,234,567",
		"abc": "abc", "": "", "1e-06": "1e-06", "3.53.3": "3.53.3",
	}
	for in, want := range tests {
		if got := groupInt(in); got != want {
			t.Errorf("groupInt(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHumanNS(t *testing.T) {
	tests := []struct {
		ns   float64
		want string
	}{{122, "122 ns"}, {122220, "122.22 µs"}, {3370123.5, "3.370 ms"}, {2903000, "2.903 ms"}}
	for _, tc := range tests {
		if got := humanNS(tc.ns); got != tc.want {
			t.Errorf("humanNS(%v) = %q, want %q", tc.ns, got, tc.want)
		}
	}
}
