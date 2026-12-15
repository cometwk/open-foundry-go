package report

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// minRecallAt10 is the lowest stage 4 Recall@10 (cold or hot) the Go/No-Go
// recommendation tolerates before it turns into a blocker.
const minRecallAt10 = 0.95

// Stage 7 metric names that are evidence rather than gate inputs.
const (
	S7HybridFTSP50MS      = "hybrid_fts_p50_ms"
	S7HybridKNNP50MS      = "hybrid_knn_p50_ms"
	S7HybridSamples       = "hybrid_samples"
	S7HybridScaleNote     = "hybrid_scale_note"
	S7ReadSpeedup         = "read%d_speedup" // read<N>_qps / hybrid_qps
	S7ReadSamples         = "read%d_samples"
	S7RWWriteBusyErrs     = "rw%d_write_busy_errors"
	S7PeakReaders         = "read_throughput_peak_readers"
	S7PeakSpeedup         = "read_throughput_peak_speedup"
	S7WalGrowthKNNP50MS   = "wal_growth_knn_p50_ms_commits_%d" // %d = commits since the last WAL reset
	S7WalGrowthWalBusy    = "wal_growth_wal_busy_commits_%d"
	S7WalGrowthWalFrames  = "wal_growth_wal_frames_commits_%d"
	S7WalGrowthSlowdown   = "wal_growth_slowdown_factor"
	S7WalGrowthRecovered  = "wal_growth_recovered_knn_p50_ms"
	S7BuildWalBusy        = "build_wal_busy"
	S7BuildWalFrames      = "build_wal_frames"
	S7BuildWalBackfilled  = "build_wal_backfilled_frames"
	S7HybridWalResidentMs = "hybrid_wal_resident_%s_ms" // p50 | p95 | p99
)

// Render produces docs/poc-validation-report.md from a gated log. Every
// number and verdict in the output is read from l; the prose only connects
// them. benches is the optional G5 appendix and may be nil.
func Render(l *Log, benches []Benchmark) string {
	r := &renderer{l: l}
	r.preamble()
	r.environment()
	r.overview()
	r.stage1()
	r.stage2()
	r.stage3()
	r.stage4()
	r.stage5()
	r.stage6()
	r.stage7()
	r.risks()
	r.decision()
	r.appendix(benches)
	text := r.b.String()
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	return strings.TrimRight(text, "\n") + "\n"
}

// renderer accumulates the Markdown of one report while it walks the log.
type renderer struct {
	b strings.Builder
	l *Log
}

// p writes one line of Markdown.
func (r *renderer) p(format string, args ...any) {
	fmt.Fprintf(&r.b, format, args...)
	r.b.WriteByte('\n')
}

// v returns a metric value, or an em dash when the log lacks it.
func (r *renderer) v(stage, name string) string {
	return r.l.Text(stage, name, "—")
}

// n returns a count-like metric value with thousands separators.
func (r *renderer) n(stage, name string) string {
	return groupInt(r.v(stage, name))
}

// w renders a status value as "中文（`raw`）" through dict, or an em dash.
func (r *renderer) w(stage, name string, dict map[string]string) string {
	v, ok := r.l.Get(stage, name)
	if !ok {
		return "—"
	}
	if zh, ok := dict[v]; ok {
		return fmt.Sprintf("%s（`%s`）", zh, v)
	}
	return fmt.Sprintf("`%s`", v)
}

// zh renders a status value as its Chinese word alone, or as the raw value
// when dict has no entry for it.
func (r *renderer) zh(stage, name string, dict map[string]string) string {
	v, ok := r.l.Get(stage, name)
	if !ok {
		return "—"
	}
	if word, ok := dict[v]; ok {
		return word
	}
	return v
}

// wFormat expands a present metric value through format's %s; an absent one
// yields an em dash.
func (r *renderer) wFormat(format, stage, name string) string {
	if v, ok := r.l.Get(stage, name); ok {
		return fmt.Sprintf(format, v)
	}
	return "—"
}

// table writes a GitHub-flavored Markdown table; rows with fewer cells than
// the header are padded.
func (r *renderer) table(head []string, rows ...[]string) {
	r.p("| %s |", strings.Join(head, " | "))
	r.p("|%s", strings.Repeat(" --- |", len(head)))
	for _, row := range rows {
		cells := make([]string, len(head))
		for i := range cells {
			if i < len(row) {
				cells[i] = cell(row[i])
			}
		}
		r.p("| %s |", strings.Join(cells, " | "))
	}
	r.p("")
}

// notes writes a bulleted list of labelled evidence lines; a metric the log
// does not carry is omitted.
func (r *renderer) notes(stage string, pairs ...[2]string) {
	for _, pair := range pairs {
		if v, ok := r.l.Get(stage, pair[0]); ok {
			r.p("- %s（`%s`）：%s", pair[1], pair[0], v)
		}
	}
}

// cell makes a value safe on one line of a Markdown table row.
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", `\|`)
	return strings.Join(strings.FieldsFunc(s, func(c rune) bool { return c == '\n' || c == '\r' }), " ")
}

// Report vocabulary for status values.
var (
	stageWords    = map[string]string{StatusPass: "通过", StatusLimited: "受限", StatusFail: "失败"}
	coverWords    = map[string]string{CoverSupported: "支持", CoverLimited: "受限", CoverUnsupported: "不支持"}
	limitWords    = map[string]string{"rejected": "编译期拒绝", "accepted": "被接受"}
	truncWords    = map[string]string{"detected": "检测到静默截断", "silent": "静默", "not_reached": "未触及"}
	attrWords     = map[string]string{"none": "无故障", "registration": "注册层", "segmentation": "分词层"}
	boundaryWords = map[string]string{"joinable": "可加入", "not_joinable": "不可加入"}
	a1Words       = map[string]string{"self_deadlock_reproduced": "复现自锁", "not_reproduced": "未复现", "unexpected": "非预期"}
	a2Words       = map[string]string{"drift_detected": "检测到漂移", "no_drift": "无漂移"}
	boolWords     = map[string]string{"true": "是", "false": "否"}
)

func (r *renderer) preamble() {
	env := func(name string) string { return r.v(StageEnv, name) }
	r.p("# SQLite Cypher + Gosqlite PoC 验证报告")
	r.p("")
	r.p("本文档由 `poc/cmd/genreport` 从 `POC_FULL=1` 全量日志生成，请勿手工修改。" +
		"全部数字与结论取自日志中的 `POCMETRIC|stage|name|value` 指标行；生成前已通过完整性闸门：" +
		"7/7 阶段齐全且均为 `mode=full`、没有 `--- SKIP:` / `--- FAIL:`、各阶段必需指标无缺失。")
	r.p("")
	r.p("- 执行计划：`poc/docs/plans/2026-12-14-001-feat-sqlite-cypher-poc-validation-plan.md`")
	r.p("- 验证清单：`poc/docs/poc.md` 的 7 项待验证问题")
	r.p("- 被测组件：cypher-sql-go %s、gosqlite.org %s（SQLite %s、sqlite-vec %s）、modernc.org/sqlite %s、gse %s；全程 `CGO_ENABLED=0`，纯 Go 构建。",
		env("version_github.com/vmikhailov/cypher-sql-go"), env("version_gosqlite.org"), env("sqlite_version"),
		env("sqlite_vec_version"), env("version_modernc.org/sqlite"), env("version_github.com/go-ego/gse"))
	r.p("")
}

func (r *renderer) environment() {
	r.p("## 1. 运行环境与复现命令")
	r.p("")
	r.p("环境指纹由测试进程在运行时采集（`POCMETRIC|env|…`）：")
	r.p("")
	r.table([]string{"项", "值"},
		[]string{"操作系统 / 架构", r.v(StageEnv, "goos") + " / " + r.v(StageEnv, "goarch")},
		[]string{"CPU", fmt.Sprintf("%s，%s 逻辑核", r.v(StageEnv, "cpu_model"), r.v(StageEnv, "ncpu"))},
		[]string{"内存", r.v(StageEnv, "mem_total_gb") + " GB"},
		[]string{"Go", fmt.Sprintf("%s（`cgo_enabled=%s`，`race_enabled=%s`）", r.v(StageEnv, "go_version"),
			r.v(StageEnv, "cgo_enabled"), r.v(StageEnv, "race_enabled"))},
		[]string{"SQLite", r.v(StageEnv, "sqlite_version")},
		[]string{"sqlite-vec", r.v(StageEnv, "sqlite_vec_version")},
		[]string{"gosqlite.org", r.v(StageEnv, "version_gosqlite.org")},
		[]string{"modernc.org/sqlite", r.v(StageEnv, "version_modernc.org/sqlite")},
		[]string{"cypher-sql-go", r.v(StageEnv, "version_github.com/vmikhailov/cypher-sql-go")},
		[]string{"gse", r.v(StageEnv, "version_github.com/go-ego/gse")},
		[]string{"运行档（`mode`）", r.v(StageEnv, "mode")},
	)
	r.p("复现命令（在 `poc/` 目录下执行；`GOWORK=off` 让独立模块脱离仓库根的 `go.work`）：")
	r.p("")
	r.p("```sh")
	for _, cmd := range reproduce {
		r.p("%s", cmd)
	}
	r.p("```")
	r.p("")
}

// reproduce lists the gate commands that produce the inputs of this report,
// in the order G1 to G6.
var reproduce = []string{
	"GOWORK=off CGO_ENABLED=0 go test -count=1 -v ./...                                               # G1 冒烟档，7 个阶段",
	"GOWORK=off go test -race -count=1 ./...                                                          # G2 竞态检测",
	"GOWORK=off CGO_ENABLED=0 go test -count=1 -v -run 'TestStage<N>' .                                # G3 单阶段，N = 1..7",
	"GOWORK=off CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db \\",
	"  go test -p 1 -count=1 -timeout 30m -v ./... | tee /tmp/poc-full.log                             # G4 全量档（本报告的数据来源）",
	"GOWORK=off CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db \\",
	"  go test -p 1 -run '^$' -bench 'BenchmarkStage(4|7)' -benchmem -count=1 . | tee /tmp/poc-bench.log  # G5 基准",
	"GOWORK=off CGO_ENABLED=0 go run ./cmd/genreport \\",
	"  -in /tmp/poc-full.log -bench-in /tmp/poc-bench.log -out docs/poc-validation-report.md           # G6 生成本文档",
}

func (r *renderer) overview() {
	r.p("## 2. 验证清单总览（7/7）")
	r.p("")
	r.p("七个阶段与 `poc/docs/poc.md` 的 7 项验证清单一一对应。结论取各阶段的 `status`：`pass` = 通过，`limited` = 可用但有明确限制，`fail` = 失败。")
	r.p("")
	s1, s2, s3, s4, s5, s6, s7 := Stage1, Stage2, Stage3, Stage4, Stage5, Stage6, Stage7
	r.table([]string{"#", "验证项", "阶段", "结论", "关键数据", "通过 / 总数"},
		[]string{"1", "SQLite 兼容性", s1, r.status(s1),
			fmt.Sprintf("兼容性%s；参数绑定%s；参数种类 %s",
				r.zh(s1, S1CompatStatus, stageWords), r.zh(s1, S1ParamBindingStatus, stageWords), r.v(s1, S1ParamKinds)),
			fmt.Sprintf("%s / %s 条查询", r.n(s1, S1QueriesPassed), r.n(s1, S1QueriesTotal))},
		[]string{"2", "Cypher 覆盖", s2, r.status(s2),
			fmt.Sprintf("支持 %s / 受限 %s / 不支持 %s 类", r.v(s2, S2FeaturesSupported), r.v(s2, S2FeaturesLimited), r.v(s2, S2FeaturesUnsupported)),
			r.passed(s2)},
		[]string{"3", "FTS5 中文", s3, r.status(s3),
			fmt.Sprintf("分词层%s；连接池层%s；`FTS5_TOKEN_COLOCATED` %s",
				r.zh(s3, S3TokenizerLayerStatus, stageWords), r.zh(s3, S3PoolLayerStatus, stageWords), r.zh(s3, S3ColocatedSupported, boolWords)),
			r.passed(s3)},
		[]string{"4", "向量检索", s4, r.status(s4),
			fmt.Sprintf("%s × %s 维；Recall@10 冷 %s / 热 %s；热 P50 %s ms", r.n(s4, S4VectorsTotal), r.v(s4, S4Dim),
				r.v(s4, S4RecallAt10Cold), r.v(s4, S4RecallAt10Hot), r.v(s4, S4LatHotP50MS)),
			"—"},
		[]string{"5", "混合检索", s5, r.status(s5),
			fmt.Sprintf("双路命中排第 %s；ID 映射 %s / %s，精度 %s", r.v(s5, S5DualHitRank), r.n(s5, S5MappingResolved),
				r.n(s5, S5MappingTotal), r.v(s5, S5MappingPrecision)),
			r.passed(s5)},
		[]string{"6", "事务一致性", s6, r.status(s6),
			fmt.Sprintf("类型化 API %s；Path B 故障注入 %s / %s；零漂移 %s", r.w(s6, S6TypedAPITxBoundary, boundaryWords),
				r.v(s6, S6PathBFaultsPassed), r.v(s6, S6PathBFaultsTotal), r.zh(s6, S6PathBZeroDrift, boolWords)),
			r.passed(s6)},
		[]string{"7", "性能", s7, r.status(s7),
			fmt.Sprintf("%s 节点 / %s 边 / %s 向量；1 跳 P50 %s ms；提升列过滤快 %s×；混合召回 P50 %s ms", r.n(s7, S7NodesTotal),
				r.n(s7, S7EdgesTotal), r.n(s7, S7VectorsTotal), r.v(s7, fmt.Sprintf(S7HopExecP50MS, Hops[0])), r.v(s7, S7FilterSpeedupP50), r.v(s7, S7HybridP50MS)),
			r.passed(s7)},
	)
}

// status renders a stage's status metric.
func (r *renderer) status(stage string) string {
	return r.w(stage, MStatus, stageWords)
}

// passed renders "<cases_passed> / <cases_total>".
func (r *renderer) passed(stage string) string {
	if p, ok := r.l.Get(stage, "cases_passed"); ok {
		return p + " / " + r.v(stage, "cases_total")
	}
	return "—"
}

func (r *renderer) stage1() {
	s := Stage1
	r.p("## 3. 阶段 1：SQLite 兼容性与参数绑定")
	r.p("")
	r.p("结论：%s。在 `CGO_ENABLED=0` 的 modernc.org/sqlite 驱动上执行 cypher-sql-go 编译出的 SQL，逐类验证参数绑定，并确认编译期错误与事务可见性。",
		r.status(s))
	r.p("")
	r.table([]string{"检查点", "结论 / 实测"},
		[]string{"SQLite 兼容性（`compat_status`）", r.w(s, S1CompatStatus, stageWords)},
		[]string{"参数绑定（`param_binding_status`）", r.w(s, S1ParamBindingStatus, stageWords)},
		[]string{"通过的查询", fmt.Sprintf("%s / %s 条", r.n(s, S1QueriesPassed), r.n(s, S1QueriesTotal))},
		[]string{"已验证的参数种类（`param_kinds`）", r.v(s, S1ParamKinds)},
		[]string{"事务可见性（`tx_visibility_status`）", r.v(s, "tx_visibility_status")},
		[]string{"UTF-8 文本（`utf8_status`）", r.v(s, "utf8_status")},
	)
	r.p("绑定与编译边界：")
	r.p("")
	r.notes(s,
		[2]string{"param_binding_swap_note", "实参互换"},
		[2]string{"param_kind_numeric_note", "数值类型"},
		[2]string{"param_kind_null_note", "NULL"},
		[2]string{"param_kind_type_mismatch_note", "类型不匹配"},
		[2]string{"list_bind_slice_error", "把切片直接绑定为列表参数"},
		[2]string{"positional_bind_error", "缺失命名实参"},
		[2]string{"compile_error_create", "写子句 `CREATE`，应在编译期被拒绝"},
		[2]string{"compile_error_delete", "写子句 `DELETE`，应在编译期被拒绝"},
		[2]string{"compile_error_syntax", "语法错误，应在编译期被拒绝"},
	)
	r.p("")
}

func (r *renderer) stage2() {
	s := Stage2
	r.p("## 4. 阶段 2：Cypher 8 类特性覆盖矩阵")
	r.p("")
	r.p("结论：%s。8 类特性中 %s 类支持、%s 类受限、%s 类不支持；用例 %s / %s 通过。每类的结论来自实际编译并执行的用例，右列是观察到的编译器行为。",
		r.status(s), r.v(s, S2FeaturesSupported), r.v(s, S2FeaturesLimited), r.v(s, S2FeaturesUnsupported),
		r.v(s, S2CasesPassed), r.v(s, S2CasesTotal))
	r.p("")
	features := [][2]string{
		{S2FeatureMatch, "MATCH（多标签、无向、入边、菱形 2 跳）"},
		{S2FeatureOptionalMatch, "OPTIONAL MATCH"},
		{S2FeatureWith, "WITH（投影、过滤、聚合）"},
		{S2FeatureUnwind, "UNWIND"},
		{S2FeatureVarLenPath, "变长路径（可变长度关系）"},
		{S2FeatureAggregation, "聚合（count、collect、sum、avg、min、max）"},
		{S2FeatureExists, "EXISTS"},
		{S2FeaturePatternCompr, "模式推导（pattern comprehension）"},
	}
	rows := make([][]string, 0, len(features))
	for _, f := range features {
		rows = append(rows, []string{f[1], r.w(s, f[0], coverWords), r.v(s, f[0]+S2FeatureNoteSuffix)})
	}
	r.table([]string{"特性", "结论", "实测现象"}, rows...)
	r.p("编译器硬限制（不属于 8 类特性，但直接决定可用性）：")
	r.p("")
	r.table([]string{"限制", "结论", "实测"},
		[]string{"`*0..`（下界为 0 的变长路径）", r.w(s, S2LimitStarZeroLowerBound, limitWords), r.v(s, "limit_star_zero_lower_bound_error")},
		[]string{"未锚定的变长路径", r.w(s, S2LimitUnanchoredVarLen, limitWords), r.v(s, "limit_unanchored_varlen_error")},
		[]string{"`MaxPathTraversals` 截断", r.w(s, S2MaxPathTruncation, truncWords), r.v(s, "max_path_traversals_note")},
	)
	r.notes(s,
		[2]string{"varlen_default_max_depth", "变长路径默认最大深度"},
		[2]string{"shortestpath_note", "shortestPath 与 `RETURN p`"},
	)
	r.p("")
}

func (r *renderer) stage3() {
	s := Stage3
	r.p("## 5. 阶段 3：中文分词与 `FTS5_TOKEN_COLOCATED` 边界")
	r.p("")
	r.p("结论：%s。验证拆成两层以便定位故障：分词层只经过 gse 适配器，连接池层经过 FTS5 与连接池。故障归属：%s；用例 %s。",
		r.status(s), r.zh(s, S3FaultAttribution, attrWords), r.passed(s))
	r.p("")
	r.table([]string{"检查点", "结论 / 实测"},
		[]string{"分词层：gse 适配器，不经过 SQLite（`tokenizer_layer_status`）", r.w(s, S3TokenizerLayerStatus, stageWords)},
		[]string{"连接池层：FTS5 经连接池（`pool_layer_status`）", r.w(s, S3PoolLayerStatus, stageWords)},
		[]string{"分词器 / 词典", r.v(s, S3TokenizerName) + " / " + r.v(s, S3SegmenterDict)},
		[]string{"连接池大小 / 探测到的物理连接", r.v(s, S3PoolConnections) + " / " + r.v(s, "pool_physical_connections_probed")},
		[]string{"索引文档数（`docs_indexed`）", r.n(s, S3DocsIndexed)},
	)
	r.table([]string{"能力", "结论"},
		[]string{"词条查询", r.w(s, S3TermQueryStatus, stageWords)},
		[]string{"短语查询", r.w(s, S3PhraseQueryStatus, stageWords)},
		[]string{"BM25 排序", r.w(s, S3BM25Status, stageWords)},
		[]string{"snippet", r.w(s, S3SnippetStatus, stageWords)},
		[]string{"更新后索引同步", r.w(s, S3UpdateSyncStatus, stageWords)},
		[]string{"删除后索引同步", r.w(s, S3DeleteSyncStatus, stageWords)},
		[]string{"负向对照：未注册的分词器被拒绝", r.w(s, S3NegativeControl, stageWords)},
		[]string{"能传入 `FTS5_TOKEN_COLOCATED`（`colocated_flag_supported`）", r.w(s, S3ColocatedSupported, boolWords)},
	)
	colocated := r.l.Text(s, S3ColocatedSupported, "")
	switch colocated {
	case "false":
		r.p("**`FTS5_TOKEN_COLOCATED` 边界**：gosqlite.org 的自定义分词回调无法为 token 附加 FTS5 标志位。产生重叠片段的分词器会改变 token 位置，破坏重叠处的短语邻接；落地约束是自定义中文分词器必须保持非重叠（本 PoC 的 jieba 适配器即如此）。")
	case "true":
		r.p("**`FTS5_TOKEN_COLOCATED` 边界**：gosqlite.org 可以传入该标志，重叠片段的分词器可用。")
	}
	r.p("")
	r.p("分词与排序边界：")
	r.p("")
	r.notes(s,
		[2]string{"segmentation_note", "分词边界"},
		[2]string{"segmentation_miss_query", "未命中的查询及归属"},
		[2]string{"bm25_note", "BM25"},
		[2]string{"bm25_top_rank", "最高 BM25 得分"},
		[2]string{"fts_typed_open_status", "gosqlite.org 类型化 FTS 接口打开同一库"},
	)
	r.p("")
	r.p("负向对照与重叠 token 探针：")
	r.p("")
	r.notes(s,
		[2]string{"negative_control_error", "未注册分词器的报错"},
		[2]string{"negative_control_attribution", "故障归属"},
		[2]string{"colocated_probe_detail", "重叠 token 探针"},
		[2]string{"colocated_note", "结论"},
	)
	r.p("")
	if r.l.Has(s, "concurrent_operations") {
		ops := r.wFormat("%s 次操作", s, "concurrent_operations") + r.wFormat("，%s 个 goroutine", s, "ae1_goroutines") +
			r.wFormat(" 各 %s 轮", s, "ae1_iterations")
		r.p("连接池并发（写、查、改、删混合）：%s。", ops)
		r.p("")
	}
}

func (r *renderer) stage4() {
	s := Stage4
	r.p("## 6. 阶段 4：%s × %s 维向量 KNN：冷/热 Recall@10、延迟与三阶段内存", r.n(s, S4VectorsTotal), r.v(s, S4Dim))
	r.p("")
	r.p("结论：%s。向量由固定种子生成的聚簇语料加噪声构成，真值由暴力计算得出，再与 vec0 的 KNN 结果比对。冷态是重开数据库后的首批查询，热态是预热之后的查询。",
		r.status(s))
	r.p("")
	r.p("### 6.1 数据集与写入")
	r.p("")
	corpus := "—"
	if clusters, ok := r.l.Get(s, "corpus_clusters"); ok {
		corpus = fmt.Sprintf("%s 个簇，噪声 %s", clusters, r.v(s, "cluster_noise"))
	}
	write := r.v(s, S4WriteSecs) + " s"
	if batches, ok := r.l.Get(s, "write_batches"); ok {
		write += fmt.Sprintf("，%s 个批次，%s 次 checkpoint", batches, r.v(s, "wal_checkpoints"))
	}
	truth := r.v(s, S4GroundTruthSecs) + " s"
	if workers, ok := r.l.Get(s, "gt_workers"); ok {
		truth += fmt.Sprintf("（%s 个 worker）", workers)
	}
	persisted := r.v(s, S4PersistDB)
	if tier, ok := r.l.Get(s, "db_path_tier"); ok {
		persisted += fmt.Sprintf("（`db_path_tier=%s`）", tier)
	}
	r.table([]string{"项", "值"},
		[]string{"向量总数 / 维度", r.n(s, S4VectorsTotal) + " / " + r.v(s, S4Dim)},
		[]string{"查询数（`query_count`）", r.n(s, S4QueryCount)},
		[]string{"随机种子（`seed`）", r.v(s, S4Seed)},
		[]string{"语料", corpus},
		[]string{"分块大小（`chunk_size`）", r.v(s, S4ChunkSize)},
		[]string{"`cache_size_kib` / `synchronous`", r.v(s, S4CacheSizeKiB) + " / " + r.v(s, S4Synchronous)},
		[]string{"真值计算耗时", truth},
		[]string{"写入耗时", write},
		[]string{"写入速率（`write_rate_per_sec`）", r.n(s, S4WriteRatePerSec) + " 条/秒"},
		[]string{"库大小（`db_size_mb`）", r.v(s, S4DBSizeMB) + " MB"},
		[]string{"落库位置（`persisted_db`）", persisted},
		[]string{"丢弃的预热样本（`warmup_discarded`）", r.n(s, S4WarmupDiscarded)},
	)
	r.p("### 6.2 Recall@10 与延迟")
	r.p("")
	r.table([]string{"指标", "冷态（重开后的首批查询）", "热态（预热后）"},
		[]string{"Recall@10", r.v(s, S4RecallAt10Cold), r.v(s, S4RecallAt10Hot)},
		[]string{"P50（ms）", r.v(s, S4LatColdP50MS), r.v(s, S4LatHotP50MS)},
		[]string{"P95（ms）", r.v(s, S4LatColdP95MS), r.v(s, S4LatHotP95MS)},
		[]string{"P99（ms）", r.v(s, S4LatColdP99MS), r.v(s, S4LatHotP99MS)},
		[]string{"样本数", r.n(s, S4SamplesCold), r.n(s, S4SamplesHot)},
	)
	r.p("### 6.3 三阶段内存")
	r.p("")
	r.p("Go 堆分配取自 `runtime.MemStats`，RSS 取自进程占用；检查点依次是构建峰值、释放语料后的基线、查询峰值。")
	r.p("")
	r.table([]string{"检查点", "Go 堆分配（MB）", "进程 RSS（MB）"},
		[]string{"构建峰值", r.v(s, S4MemHeapBuildPeakMB), r.v(s, S4MemRSSBuildPeakMB)},
		[]string{"释放语料后的基线", r.v(s, S4MemHeapBaselineMB), r.v(s, S4MemRSSBaselineMB)},
		[]string{"查询峰值", r.v(s, S4MemHeapQueryPeakMB), r.v(s, S4MemRSSQueryPeakMB)},
	)
	r.p("全程 RSS 峰值：%s。", r.wFormat("%s MB", s, "mem_peak_rss_mb"))
	r.p("")
	r.p("### 6.4 校验")
	r.p("")
	r.table([]string{"检查点", "结论 / 实测"},
		[]string{"同种子复现真值（`repeatability_status`）", r.w(s, S4Repeatability, stageWords)},
		[]string{"更新与删除后的召回（`update_delete_status`）", r.w(s, S4UpdateDelete, stageWords)},
		[]string{"错误路径（`error_paths_status`）", r.w(s, S4ErrorPaths, stageWords)},
		[]string{"事务内的 KNN（`knn_in_transaction_status`）", r.w(s, "knn_in_transaction_status", stageWords)},
		[]string{"vec0 距离与真值的最大偏差（`knn_distance_check`）", r.v(s, "knn_distance_check")},
		[]string{"存在并列第 10 名的查询数（`queries_with_ties`）", r.n(s, "queries_with_ties") + "（相对容差 `" + r.v(s, "tie_tolerance") + "`）"},
	)
	r.p("")
}

// codeBlock writes a titled fenced block with one plan step per line; an
// absent body is skipped.
func (r *renderer) codeBlock(title, body string) {
	if body == "" || body == "—" {
		return
	}
	r.p("%s：", title)
	r.p("")
	r.p("```text")
	for _, step := range strings.Split(body, " || ") {
		r.p("%s", step)
	}
	r.p("```")
	r.p("")
}

func (r *renderer) stage5() {
	s := Stage5
	r.p("## 7. 阶段 5：RRF 混合召回与 ID 映射")
	r.p("")
	r.p("结论：%s。两路召回（FTS5 关键词、vec0 向量）各取前 %s 条，按 RRF 融合（`k=%s`，得分为各路 `1/(k+名次)` 之和），再把搜索 ID 映射为图节点并回表取上下文；用例 %s 通过。",
		r.status(s), r.v(s, S5TopKPerRoute), r.v(s, S5RRFK), r.passed(s))
	r.p("")
	scale := r.wFormat("%s 个语料块", s, "corpus_chunks")
	if r.l.Has(s, "scale_chunks") {
		scale += fmt.Sprintf("；扩容验证 %s 块 × %s 个查询", r.n(s, "scale_chunks"), r.v(s, "scale_queries"))
	}
	r.table([]string{"项", "值"},
		[]string{"语料", scale},
		[]string{"每路召回深度（`top_k_per_route`）", r.v(s, S5TopKPerRoute)},
		[]string{"RRF 常数（`rrf_k`）", r.v(s, S5RRFK)},
		[]string{"FTS 查询形态（`fts_query_mode`）", r.v(s, "fts_query_mode")},
	)
	r.p("### 7.1 融合结果")
	r.p("")
	r.table([]string{"指标", "值"},
		[]string{"同时被两路命中的块在融合结果中的名次（`dual_hit_rank`）", r.v(s, S5DualHitRank)},
		[]string{"它的融合得分（`dual_hit_score`）", r.v(s, S5DualHitScore)},
		[]string{"它在 FTS 路 / 向量路的名次", r.v(s, "dual_hit_fts_rank") + " / " + r.v(s, "dual_hit_vec_rank")},
		[]string{"仅 FTS 命中的块在融合结果中的名次", r.v(s, "fts_only_fused_rank")},
		[]string{"仅向量命中的块在融合结果中的名次", r.v(s, "vec_only_fused_rank")},
		[]string{"RRF 公式校验（`rrf_formula_check`）", r.w(s, "rrf_formula_check", stageWords)},
		[]string{"结果与输入顺序无关（`input_order_validation_status`）", r.w(s, "input_order_validation_status", stageWords)},
	)
	// Recompute the dual-hit score from its ranks as an independent check of
	// the reported value.
	k, hasK := r.l.Number(s, S5RRFK)
	ftsRank, hasFTS := r.l.Number(s, "dual_hit_fts_rank")
	vecRank, hasVec := r.l.Number(s, "dual_hit_vec_rank")
	if hasK && hasFTS && hasVec {
		r.p("按 RRF 公式用两路名次复算双路命中得分：1/(%g+%g) + 1/(%g+%g) = %.6f（实测 `%s`）。",
			k, ftsRank, k, vecRank, 1/(k+ftsRank)+1/(k+vecRank), r.v(s, S5DualHitScore))
		r.p("")
	}
	r.p("### 7.2 搜索 ID → 图节点映射与孤儿")
	r.p("")
	r.table([]string{"指标", "值"},
		[]string{"映射总数 / 解析成功（`mapping_total` / `mapping_resolved`）", r.n(s, S5MappingTotal) + " / " + r.n(s, S5MappingResolved)},
		[]string{"映射精度（`mapping_precision`）", r.v(s, S5MappingPrecision)},
		[]string{"注入 / 检测到的孤儿（`orphans_injected` / `orphans_detected`）", r.v(s, S5OrphansInjected) + " / " + r.v(s, S5OrphansDetected)},
		[]string{"孤儿以错误上报（`orphan_error_reported`）", r.w(s, "orphan_error_reported", stageWords)},
		[]string{"回表取上下文（`hydration_status`）", r.w(s, S5HydrationStatus, stageWords)},
		[]string{"更新后重建索引（`update_reindex_status`）", r.w(s, S5UpdateReindex, stageWords)},
		[]string{"边界用例通过 / 总数", r.v(s, S5EdgeCasesPassed) + " / " + r.v(s, S5EdgeCasesTotal)},
	)
	r.p("### 7.3 图回表（hydration）")
	r.p("")
	if r.l.Has(s, "hydration_shape") {
		r.p("采用的 Cypher 形态：`%s`。", r.v(s, "hydration_shape"))
		r.p("")
		r.p("```cypher")
		r.p("%s", r.v(s, "hydration_cypher"))
		r.p("```")
		r.p("")
		r.notes(s, [2]string{"hydration_shape_note", "形态选择说明"})
		r.p("")
		r.codeBlock("实际执行计划（`hydration_plan_used`）", r.v(s, "hydration_plan_used"))
		r.codeBlock("计划中字面 UNWIND 形态的执行计划（`hydration_plan_unwind`）", r.v(s, "hydration_plan_unwind"))
	}
	r.p("边界说明：")
	r.p("")
	r.notes(s,
		[2]string{"fts_query_note", "FTS 查询表达式"},
		[2]string{"tie_break_note", "同分排序"},
	)
	r.p("")
}

func (r *renderer) stage6() {
	s := Stage6
	r.p("## 8. 阶段 6：事务边界与残余风险")
	r.p("")
	r.p("结论：%s。图节点、边、搜索映射、FTS5、vec0 五个存储必须在一个事务内同进同退；一致性由审计器判定——事务前后比对快照，并在事务内的每一步之后注入故障验证回滚。用例 %s 通过。",
		r.status(s), r.passed(s))
	r.p("")
	r.p("**类型化 API 的事务边界**：%s调用方的 `*sql.Tx`。", r.zh(s, S6TypedAPITxBoundary, boundaryWords))
	r.p("")
	r.p("### 8.1 Path A：gosqlite.org 类型化 API（`fts.Index` / `vec.Table`）")
	r.p("")
	r.table([]string{"路径", "检查点", "实测"},
		[]string{"A1：调用方事务持有写锁，再用类型化 API 写入", "状态（`path_a1_status`）", r.w(s, S6PathA1Status, a1Words)},
		[]string{"", "类型化写入的驱动报错（`path_a1_error`）", r.v(s, S6PathA1Error)},
		[]string{"", "耗时（`path_a1_elapsed_ms`）", r.wFormat("%s ms", s, S6PathA1ElapsedMS)},
		[]string{"", "其中 FTS 写入：报错 / 耗时", r.v(s, "path_a1_fts_error") + " / " + r.wFormat("%s ms", s, "path_a1_fts_elapsed_ms")},
		[]string{"", "延迟事务 + 陈旧快照：类型化写入 / 调用方事务的报错", r.v(s, "path_a1_deferred_snapshot_error")},
		[]string{"", "单连接连接池：报错", r.v(s, "path_a1_single_conn_error")},
		[]string{"A2：类型化写入落在调用方事务之外，调用方事务随后回滚", "状态（`path_a2_status`）", r.w(s, S6PathA2Status, a2Words)},
		[]string{"", "残留的孤儿索引行（`path_a2_orphan_rows`）", r.v(s, S6PathA2OrphanRows)},
		[]string{"", "归类（`path_a2_classification`）", r.v(s, "path_a2_classification")},
	)
	r.p("### 8.2 Path B：原生 SQL 写入单条 `BEGIN IMMEDIATE` 事务")
	r.p("")
	steps := func(name string) string {
		return strings.ReplaceAll(r.v(s, name), ",", " → ")
	}
	r.table([]string{"操作", "事务内步骤（`path_b_steps_*`）", "故障注入通过 / 总数"},
		[]string{"创建", steps("path_b_steps_create"), r.v(s, S6PathBCreatePassed) + " / " + r.v(s, S6PathBCreateFaults)},
		[]string{"更新", steps("path_b_steps_update"), r.v(s, S6PathBUpdatePassed) + " / " + r.v(s, S6PathBUpdateFaults)},
		[]string{"删除", steps("path_b_steps_delete"), r.v(s, S6PathBDeletePassed) + " / " + r.v(s, S6PathBDeleteFaults)},
		[]string{"合计", "—", r.v(s, S6PathBFaultsPassed) + " / " + r.v(s, S6PathBFaultsTotal)},
	)
	r.table([]string{"检查点", "结论 / 实测"},
		[]string{"回滚后零漂移（`path_b_zero_drift`）", r.w(s, S6PathBZeroDrift, boolWords)},
		[]string{"审计器能发现故意注入的漂移（`auditor_status`）", r.w(s, S6AuditorStatus, stageWords)},
		[]string{"约束冲突后回滚（`constraint_rollback_status`）", r.w(s, S6ConstraintRollback, stageWords)},
		[]string{"事务开始方式（`path_b_begin_mode`）", r.v(s, "path_b_begin_mode")},
		[]string{"第二个写者排队等锁（`path_b_begin_lock_status` / `_ms`）", r.v(s, "path_b_begin_lock_status") + " / " + r.wFormat("%s ms", s, "path_b_begin_lock_ms")},
		[]string{"并发读改写（`concurrent_rmw_status`）", r.w(s, S6ConcurrentRMW, stageWords)},
		[]string{"读改写冲突次数（`concurrent_rmw_conflicts`）", r.v(s, S6RMWConflicts)},
		[]string{"写者排队时长（`concurrent_rmw_queued_ms`）", r.wFormat("%s ms", s, "concurrent_rmw_queued_ms")},
	)
	r.notes(s,
		[2]string{"path_b_in_tx_vec0_note", "事务内的 vec0 写入"},
		[2]string{"concurrent_rmw_timeout_error", "等待超过 busy_timeout 的写者报错"},
	)
	r.p("")
	r.p("### 8.3 残余风险：`SIGKILL` 与断电未覆盖")
	r.p("")
	r.p("本阶段的回滚验证全部通过**事务内故障注入**完成：错误返回后由 Go 代码回滚事务。进程被 `SIGKILL`、崩溃或断电时没有机会执行回滚，只能依赖 SQLite 的 WAL 崩溃恢复——这条路径不在本 PoC 的覆盖范围内，未做验证。落地前需要补 kill -9 注入测试：在写入事务提交前后各杀一次进程，重开后用同一个审计器检查五个存储的一致性。")
	r.p("")
}

func (r *renderer) stage7() {
	s := Stage7
	r.p("## 9. 阶段 7：多跳、过滤对比、混合召回与并发")
	r.p("")
	r.p("结论：%s。在一个确定性 SQLite 文件上测量嵌入式中图运行时会走到的读路径：批量构建后执行 `ANALYZE`，预热之后每个查询类采集 %s 个样本；用例 %s 通过。",
		r.status(s), r.v(s, S7SamplesPerQuery), r.passed(s))
	r.p("")
	r.p("### 9.1 数据集")
	r.p("")
	r.table([]string{"项", "值"},
		[]string{"节点 / 边 / 向量", r.n(s, S7NodesTotal) + " / " + r.n(s, S7EdgesTotal) + " / " + r.n(s, S7VectorsTotal)},
		[]string{"Document / Chunk / Topic", r.n(s, "docs_total") + " / " + r.n(s, "chunks_total") + " / " + r.n(s, "topics_total")},
		[]string{"每个主题的 RELATED_TO 出度（`topic_out_degree`）", r.v(s, "topic_out_degree")},
		[]string{"构建耗时（`build_seconds`）", r.v(s, "build_seconds") + " s"},
		[]string{"每个查询的样本数（`samples_per_query`）", r.v(s, S7SamplesPerQuery)},
		[]string{"连接池上限（`max_open_conns`）", r.v(s, S7MaxOpenConns)},
		[]string{"并发阶段每个 goroutine 的操作数（`per_goroutine_ops`）", r.v(s, "per_goroutine_ops")},
		[]string{"写者的提交节奏（`write_cadence_ms`）", r.v(s, "write_cadence_ms") + " ms"},
	)
	if r.l.Has(s, S7BuildWalBusy) {
		r.p("构建完成后执行 `wal_checkpoint(TRUNCATE)`：busy=%s，WAL 中 %s 帧，已回填 %s 帧（`build_wal_*`）。",
			r.v(s, S7BuildWalBusy), r.n(s, S7BuildWalFrames), r.n(s, S7BuildWalBackfilled))
		r.p("")
	}

	r.p("### 9.2 多跳遍历（1 / 2 / 3 / 5 跳）")
	r.p("")
	degree, err := strconv.Atoi(r.v(s, "topic_out_degree"))
	pattern := "每个主题指向后续若干主题"
	if err == nil {
		pattern = fmt.Sprintf("每个主题指向后续 %d 个主题", degree)
	}
	r.p("从锚点 `topic:0000` 沿 RELATED_TO 关系遍历主题图，%s。每个样本的返回行数必须是 出度^跳数（保留路径多重性），并且与关闭 `MaxPathTraversals` 上限后的重跑一致——否则结果被截断时不会有任何报错。编译耗时与 SQL 执行耗时分开记录。", pattern)
	r.p("")
	hopRows := make([][]string, 0, len(Hops))
	for _, h := range Hops {
		hopRows = append(hopRows, []string{
			fmt.Sprintf("%d 跳", h),
			r.n(s, fmt.Sprintf(S7HopRows, h)),
			r.w(s, fmt.Sprintf(S7HopTruncated, h), boolWords),
			r.v(s, fmt.Sprintf(S7HopCompileUS, h)),
			r.v(s, fmt.Sprintf(S7HopExecP50MS, h)),
			r.v(s, fmt.Sprintf(S7HopExecP95MS, h)),
			r.v(s, fmt.Sprintf(S7HopExecP99MS, h)),
			r.v(s, fmt.Sprintf(S7HopQPS, h)),
			r.n(s, fmt.Sprintf("hop%d_exec_samples", h)),
		})
	}
	r.table([]string{"跳数", "返回行数", "结果被截断", "编译 P50（µs）", "执行 P50（ms）", "执行 P95（ms）", "执行 P99（ms）", "QPS", "样本"}, hopRows...)
	r.p("5 跳 `RETURN DISTINCT b.id` 的不同端点数：%s。", r.n(s, "hop5_distinct_endpoints"))
	r.p("")

	r.p("### 9.3 过滤对比：`json_extract` 对比提升列")
	r.p("")
	r.p("`WHERE c.tier = 'gold'` 命中 %s 行，选择率 %s。默认 schema 把属性留在 JSON 里（`json_extract`）；提升列（`NodePromotedProps`）把属性物化为带索引的物理列。两种写法必须返回同一组 ID。",
		r.n(s, S7FilterMatchedRows), r.v(s, S7FilterSelectivity))
	r.p("")
	r.table([]string{"方案", "P50（ms）", "P95（ms）", "P99（ms）", "样本"},
		[]string{"`json_extract`", r.v(s, S7FilterJSONP50MS), r.v(s, S7FilterJSONP95MS), r.v(s, S7FilterJSONP99MS), r.n(s, "filter_json_samples")},
		[]string{"提升列", r.v(s, S7FilterPromotedP50MS), r.v(s, S7FilterPromotedP95MS), r.v(s, S7FilterPromotedP99MS), r.n(s, "filter_promoted_samples")},
	)
	r.p("P50 提速 **%s×**（`filter_speedup_p50`）。", r.v(s, S7FilterSpeedupP50))
	r.p("")
	r.codeBlock("`json_extract` 的执行计划（`filter_json_plan`）", r.v(s, S7FilterJSONPlan))
	r.codeBlock("提升列的执行计划（`filter_promoted_plan`）", r.v(s, S7FilterPromotedPlan))

	r.p("### 9.4 混合召回（端到端）")
	r.p("")
	r.p("阶段 5 的 `store.Search` 流水线端到端：FTS5 与 vec0 两路召回、RRF 融合、ID 映射、图回表。**语料规模：阶段 7 的 %s 条向量，而阶段 4 是 %s 条，两者不可直接比较。**（`hybrid_scale_note`：%s）",
		r.n(s, S7HybridCorpusVectors), r.n(Stage4, S4VectorsTotal), r.v(s, S7HybridScaleNote))
	r.p("")
	r.table([]string{"指标", "值"},
		[]string{"P50 / P95 / P99（ms）", r.v(s, S7HybridP50MS) + " / " + r.v(s, S7HybridP95MS) + " / " + r.v(s, S7HybridP99MS)},
		[]string{"吞吐（`hybrid_qps`）", r.v(s, S7HybridQPS)},
		[]string{"其中 KNN P50 / FTS P50（ms）", r.v(s, S7HybridKNNP50MS) + " / " + r.v(s, S7HybridFTSP50MS)},
		[]string{"样本数", r.n(s, S7HybridSamples)},
		[]string{"构建后 WAL 仍驻留全部页面时（checkpoint 之前）的 P50 / P95 / P99（ms）",
			r.v(s, fmt.Sprintf(S7HybridWalResidentMs, "p50")) + " / " + r.v(s, fmt.Sprintf(S7HybridWalResidentMs, "p95")) + " / " + r.v(s, fmt.Sprintf(S7HybridWalResidentMs, "p99"))},
	)
	// Compare the pre- and post-checkpoint serial latency instead of
	// asserting that a truncating checkpoint changes nothing.
	resident, hasResident := r.l.Number(s, fmt.Sprintf(S7HybridWalResidentMs, "p50"))
	after, hasAfter := r.l.Number(s, S7HybridP50MS)
	if hasResident && hasAfter && after > 0 {
		if resident <= after*1.1 {
			r.p("截断 checkpoint 前后的串行延迟基本相同（%s ms 对 %s ms）：WAL 驻留本身不增加单个读者的成本，上面这一行只是 9.6 节的参照值。",
				r.v(s, fmt.Sprintf(S7HybridWalResidentMs, "p50")), r.v(s, S7HybridP50MS))
		} else {
			r.p("截断 checkpoint 之前，串行延迟是之后的 %.2f 倍（%s ms 对 %s ms）。",
				resident/after, r.v(s, fmt.Sprintf(S7HybridWalResidentMs, "p50")), r.v(s, S7HybridP50MS))
		}
		r.p("")
	}

	r.p("### 9.5 并发：只读与读写混合")
	r.p("")
	r.p("%d / %d / %d 个 goroutine 在上限 %s 连接的连接池上并发执行混合检索。读写混合阶段另有一个写者，按 %s ms 的节奏在 `BEGIN IMMEDIATE` 事务里更新同一个块；阶段结束后校验各存储的行数不变，且该块的状态是完整的旧值或新值。每个 goroutine 执行 %s 次操作。",
		Readers[0], Readers[1], Readers[2], r.v(s, S7MaxOpenConns), r.v(s, "write_cadence_ms"), r.v(s, "per_goroutine_ops"))
	r.p("")
	phaseRows := make([][]string, 0, 2*len(Readers)+1)
	for _, n := range Readers {
		phaseRows = append(phaseRows, []string{
			fmt.Sprintf("只读 ×%d", n),
			r.v(s, fmt.Sprintf(S7ReadP50MS, n)), r.v(s, fmt.Sprintf(S7ReadP95MS, n)), r.v(s, fmt.Sprintf(S7ReadP99MS, n)),
			r.v(s, fmt.Sprintf(S7ReadQPS, n)), r.v(s, fmt.Sprintf(S7ReadSpeedup, n)), r.n(s, fmt.Sprintf(S7ReadSamples, n)),
			r.v(s, fmt.Sprintf(S7ReadErrRate, n)), r.v(s, fmt.Sprintf(S7ReadBusyErrs, n)), "—",
		})
	}
	rwCells := func(n int) []string {
		return []string{
			fmt.Sprintf("读写 ×%d", n),
			r.v(s, fmt.Sprintf(S7RWP50MS, n)), r.v(s, fmt.Sprintf(S7RWP95MS, n)), r.v(s, fmt.Sprintf(S7RWP99MS, n)),
			r.v(s, fmt.Sprintf(S7RWQPS, n)), "—", r.n(s, fmt.Sprintf("rw%d_samples", n)),
			r.v(s, fmt.Sprintf(S7RWErrRate, n)), r.v(s, fmt.Sprintf(S7RWBusyErrs, n)),
			fmt.Sprintf("%s / %s / %s", r.v(s, fmt.Sprintf(S7RWWriteTx, n)), r.v(s, fmt.Sprintf(S7RWWriteFail, n)), r.v(s, fmt.Sprintf(S7RWWriteBusyErrs, n))),
		}
	}
	for _, n := range Readers {
		phaseRows = append(phaseRows, rwCells(n))
	}
	if r.l.Has(s, "rw32_after_checkpoint_p50_ms") {
		phaseRows = append(phaseRows, []string{
			"读写 ×32（截断 checkpoint 之后）",
			r.v(s, "rw32_after_checkpoint_p50_ms"), r.v(s, "rw32_after_checkpoint_p95_ms"), r.v(s, "rw32_after_checkpoint_p99_ms"),
			r.v(s, "rw32_after_checkpoint_qps"), "—", r.n(s, "rw32_after_checkpoint_samples"),
			r.v(s, "rw32_after_checkpoint_error_rate"), r.v(s, "rw32_after_checkpoint_busy_errors"),
			r.v(s, "rw32_after_checkpoint_write_tx_total") + " / " + r.v(s, "rw32_after_checkpoint_write_tx_failed") + " / " + r.v(s, "rw32_after_checkpoint_write_busy_errors"),
		})
	}
	r.table([]string{"阶段", "P50（ms）", "P95（ms）", "P99（ms）", "QPS", "吞吐倍数", "样本", "错误率", "busy 错误", "写事务：总数 / 失败 / busy"}, phaseRows...)
	speedups := make([]string, 0, len(Readers))
	for _, n := range Readers {
		speedups = append(speedups, fmt.Sprintf("%d 个读者 %s×", n, r.v(s, fmt.Sprintf(S7ReadSpeedup, n))))
	}
	scaling := "读路径不随核数线性扩展"
	if r.l.readScalesLinearly() {
		scaling = "读路径在到达峰值前接近线性扩展"
	}
	r.p("吞吐倍数是并发 QPS 相对串行混合检索（`hybrid_qps` = %s）的比值：%s，峰值出现在 %s 个读者时，为 %s×。",
		r.v(s, S7HybridQPS), scaling, r.v(s, S7PeakReaders), r.v(s, S7PeakSpeedup))
	r.p("")

	steps := r.l.walGrowthSteps()
	if len(steps) > 0 {
		r.p("### 9.6 WAL 增长对读延迟的影响")
		r.p("")
		r.p("一个固定连接持续做 KNN 查询，另一个连接持有更早的快照（使 WAL 无法重启），写入连接不断提交同一个块。下表是自上次 WAL 重置以来不同提交数下的单读者 KNN P50；最后执行 `wal_checkpoint(TRUNCATE)` 再测一次。")
		r.p("")
		lat := make([]float64, len(steps))
		rows := make([][]string, 0, len(steps))
		for i, n := range steps {
			p50 := r.v(s, fmt.Sprintf(S7WalGrowthKNNP50MS, n))
			lat[i], _ = r.l.Number(s, fmt.Sprintf(S7WalGrowthKNNP50MS, n))
			rows = append(rows, []string{
				groupInt(strconv.Itoa(n)), p50,
				r.v(s, fmt.Sprintf(S7WalGrowthWalBusy, n)), r.n(s, fmt.Sprintf(S7WalGrowthWalFrames, n)),
			})
		}
		r.table([]string{"提交数", "单读者 KNN P50（ms）", "WAL busy", "WAL 帧"}, rows...)
		if len(steps) >= 2 {
			monotonic := true
			for i := 1; i < len(lat); i++ {
				if lat[i] <= lat[i-1] {
					monotonic = false
				}
			}
			trend := "读延迟随提交数变化"
			if monotonic {
				trend = "读延迟随提交数单调上升"
			}
			r.p("%s：从 %s 次提交时的 %s ms 到 %s 次提交时的 %s ms，最慢是最初的 %s 倍（`wal_growth_slowdown_factor`）；`wal_checkpoint(TRUNCATE)` 之后回到 %s ms。",
				trend, groupInt(strconv.Itoa(steps[0])), r.v(s, fmt.Sprintf(S7WalGrowthKNNP50MS, steps[0])),
				groupInt(strconv.Itoa(steps[len(steps)-1])), r.v(s, fmt.Sprintf(S7WalGrowthKNNP50MS, steps[len(steps)-1])),
				r.v(s, S7WalGrowthSlowdown), r.v(s, S7WalGrowthRecovered))
			r.p("")
		}
	}
	if r.l.Has(s, "rw32_after_checkpoint_p50_ms") {
		r.p("同样的 32 读写混合阶段在截断 checkpoint 之后重跑：P50 %s ms、P95 %s ms（checkpoint 之前是 %s ms / %s ms）。",
			r.v(s, "rw32_after_checkpoint_p50_ms"), r.v(s, "rw32_after_checkpoint_p95_ms"), r.v(s, fmt.Sprintf(S7RWP50MS, 32)), r.v(s, fmt.Sprintf(S7RWP95MS, 32)))
		r.p("")
	}
}

func (r *renderer) risks() {
	r.p("## 10. 限制与风险")
	r.p("")
	s2, s4, s7 := Stage2, Stage4, Stage7
	for _, c := range r.l.Conditions() {
		r.p("- %s", c)
	}
	if r.l.Has(s2, S2MaxPathTruncation) {
		r.p("- **变长路径的结果可能被静默截断**：`MaxPathTraversals` 超限时不报错也不打标记，本次探测的结论是“%s”；调用方无法区分截断的结果和完整的结果，只能调大或关闭上限后重跑比对。",
			r.zh(s2, S2MaxPathTruncation, truncWords))
	}
	if r.l.Has(s7, S7HybridCorpusVectors) {
		r.p("- **阶段 7 的混合召回只覆盖 %s 条向量**，而阶段 4 是 %s 条；KNN 成本随语料增长，这里的延迟不能外推到更大的语料。",
			r.n(s7, S7HybridCorpusVectors), r.n(s4, S4VectorsTotal))
	}
	if r.l.Has(s4, "queries_with_ties") {
		ties := "- **Recall 真值里的并列**：真值由暴力计算得出；相对容差 `%s` 下有 %s 个查询存在并列第 10 名"
		if v, _ := r.l.Number(s4, "queries_with_ties"); v > 0 {
			ties += "，这些查询的 Recall@10 按容差判定"
		}
		r.p(ties+"。", r.v(s4, "tie_tolerance"), r.n(s4, "queries_with_ties"))
	}
	r.p("- **测量局限**：全部数字来自单台 %s（%s 逻辑核）上的一次全量运行，不代表生产硬件；延迟分位数来自每个查询类 %s 个样本；内存数字包含 Go 测试进程自身。",
		r.v(StageEnv, "cpu_model"), r.v(StageEnv, "ncpu"), r.v(s7, S7SamplesPerQuery))
	r.p("")
}

func (r *renderer) decision() {
	d := r.l.Decide()
	if d.Go {
		r.p("## 11. Go / No-Go 决策建议：Go（有条件）")
	} else {
		r.p("## 11. Go / No-Go 决策建议：No-Go")
	}
	r.p("")
	r.p("判定规则由 `internal/report` 写死，输入全部来自日志：")
	r.p("")
	r.p("- **阻断项**（任一成立即 No-Go）：某阶段 `status=fail`；阶段 4 冷或热 Recall@10 < %.2f；阶段 6 `path_b_zero_drift` 不为 `true` 或 `concurrent_rmw_status=fail`；阶段 5 `mapping_precision` < 1；阶段 7 某个跳数的返回行数与关闭上限后的重跑不一致（`hop<N>_truncated=true`）；任一并发只读阶段出现错误（`read<N>_error_rate>0`）。",
		minRecallAt10)
	r.p("- 没有阻断项时给出 Go，并把下列实测限制作为落地条件。")
	r.p("")
	if len(d.Blockers) == 0 {
		r.p("本次全量运行**没有触发任何阻断项**。")
	} else {
		r.p("触发的阻断项：")
		r.p("")
		for _, b := range d.Blockers {
			r.p("- %s", b)
		}
	}
	r.p("")
	if d.Go && len(d.Conditions) > 0 {
		r.p("落地条件：第 10 节列出的全部限制与风险。其中前 %d 条来自实测，是落地方案必须逐条回应的约束、成本和待补验证项；其余是测量本身的局限。", len(d.Conditions))
		r.p("")
	}
}

func (r *renderer) appendix(benches []Benchmark) {
	if len(benches) == 0 {
		return
	}
	r.p("## 附录 A：Go 基准（G5，`-benchmem`）")
	r.p("")
	r.p("基准不输出 `POCMETRIC` 指标，只用来交叉印证阶段 4 / 7 的延迟：`testing.B` 自行选择迭代次数，报告的是每次操作的平均耗时，而不是分位数。")
	r.p("")
	rows := make([][]string, 0, len(benches))
	for _, b := range benches {
		row := []string{"`" + b.Name + "`", groupInt(strconv.Itoa(b.Iterations)), humanNS(b.NSPerOp)}
		if b.HasMem {
			row = append(row, humanCount(b.BytesPerOp)+" B", humanCount(b.AllocsPerOp))
		} else {
			row = append(row, "—", "—")
		}
		rows = append(rows, row)
	}
	r.table([]string{"基准", "迭代次数", "耗时 / 次操作", "分配字节 / 次操作", "分配次数 / 次操作"}, rows...)
}

// Decision is the Go/No-Go recommendation derived from a gated log.
type Decision struct {
	// Go is false when any blocker applies.
	Go bool
	// Blockers are measured facts that rule out adoption as measured.
	Blockers []string
	// Conditions are measured limits any adoption has to carry.
	Conditions []string
}

// Decide applies the Go/No-Go rules the report documents: measured
// correctness regressions block, measured limits become conditions.
func (l *Log) Decide() Decision {
	d := Decision{Go: true}
	block := func(format string, args ...any) {
		d.Go = false
		d.Blockers = append(d.Blockers, fmt.Sprintf(format, args...))
	}
	for _, stage := range Stages {
		if v, _ := l.Get(stage, MStatus); v == StatusFail {
			block("阶段 %s 的 status=%s", stage, StatusFail)
		}
	}
	for _, c := range [][2]string{{"冷", S4RecallAt10Cold}, {"热", S4RecallAt10Hot}} {
		if v, ok := l.Number(Stage4, c[1]); ok && v < minRecallAt10 {
			block("阶段 4 %s态 Recall@10 = %.4f，低于 %.2f", c[0], v, minRecallAt10)
		}
	}
	if v, ok := l.Get(Stage6, S6PathBZeroDrift); ok && v != "true" {
		block("阶段 6 Path B 回滚后存在漂移（`path_b_zero_drift=%s`）", v)
	}
	if v, _ := l.Get(Stage6, S6ConcurrentRMW); v == StatusFail {
		block("阶段 6 并发读改写 `concurrent_rmw_status=fail`")
	}
	if v, ok := l.Number(Stage5, S5MappingPrecision); ok && v < 1-1e-9 {
		block("阶段 5 ID 映射精度 = %.4f，低于 1", v)
	}
	for _, h := range Hops {
		if v, _ := l.Get(Stage7, fmt.Sprintf(S7HopTruncated, h)); v == "true" {
			block("阶段 7 %d 跳查询的返回行数与关闭 `MaxPathTraversals` 后不一致（结果被截断）", h)
		}
	}
	for _, n := range Readers {
		name := fmt.Sprintf(S7ReadErrRate, n)
		if v, ok := l.Number(Stage7, name); ok && v > 0 {
			block("阶段 7 %d 个并发读者出现错误（`read%d_error_rate=%s`）", n, n, l.Text(Stage7, name, ""))
		}
	}
	d.Conditions = l.Conditions()
	return d
}

// Conditions lists the measured limits an adoption of the stack has to
// carry, in stage order. A limit the log does not carry is left out.
func (l *Log) Conditions() []string {
	var out []string
	if limited := l.limitedFeatures(); len(limited) > 0 {
		writes := "。"
		if l.Has(Stage1, "compile_error_create") && l.Has(Stage1, "compile_error_delete") {
			writes = "；写操作在编译期被拒绝。"
		}
		out = append(out, fmt.Sprintf("**Cypher 只在受限范围内可用**：%d 类特性受限（%s）%s超出范围的查询要么编译失败，要么语义与 Neo4j 不同（见第 4 节矩阵）。",
			len(limited), strings.Join(limited, "、"), writes))
	}
	if l.Has(Stage3, S3ColocatedSupported) {
		out = append(out, fmt.Sprintf("**自定义中文分词器必须非重叠**：gosqlite.org 能否传入 `FTS5_TOKEN_COLOCATED` = %s，重叠片段会破坏短语查询（见第 5 节）。",
			l.Text(Stage3, S3ColocatedSupported, "")))
	}
	if v, _ := l.Get(Stage6, S6TypedAPITxBoundary); v == "not_joinable" {
		out = append(out, "**写入必须走 Path B**：gosqlite.org 类型化 API（`fts.Index` / `vec.Table`）不加入调用方的 `*sql.Tx`，五个存储的一致写入只能在单条 `BEGIN IMMEDIATE` 事务里用原生 SQL（含 vec0 虚拟表）完成（见第 8 节）。")
	}
	if v, ok := l.Get(Stage5, "hydration_shape"); ok && v != "unwind" {
		out = append(out, fmt.Sprintf("**图回表 Cypher 采用 `%s` 形态**（按主键列表驱动，保留没有文档的块），而不是计划里字面的 UNWIND 形态（见 7.3 节）。", v))
	}
	if l.Has(Stage4, S4LatHotP50MS) {
		out = append(out, fmt.Sprintf("**向量规模成本**：%s × %s 维，热态 P50 %s ms / P99 %s ms，批量写入 %s 条/秒，库大小 %s MB。",
			groupInt(l.Text(Stage4, S4VectorsTotal, "")), l.Text(Stage4, S4Dim, ""), l.Text(Stage4, S4LatHotP50MS, ""),
			l.Text(Stage4, S4LatHotP99MS, ""), groupInt(l.Text(Stage4, S4WriteRatePerSec, "")), l.Text(Stage4, S4DBSizeMB, "")))
	}
	if l.Has(Stage7, S7PeakSpeedup) {
		title := "**读路径吞吐有上限**"
		if l.readScalesLinearly() {
			title = "**读路径吞吐峰值**"
		}
		out = append(out, fmt.Sprintf("%s：并发只读的峰值是串行的 %s×（%s 个读者）；需要吞吐时按这个倍数做容量规划（见 9.5 节）。",
			title, l.Text(Stage7, S7PeakSpeedup, ""), l.Text(Stage7, S7PeakReaders, "")))
	}
	if l.Has(Stage7, S7WalGrowthSlowdown) {
		out = append(out, fmt.Sprintf("**读写混跑要配合 checkpoint**：读延迟随两次 WAL 重置之间的写入提交数上升，最多 %s×；`wal_checkpoint(TRUNCATE)` 后恢复（见 9.6 节）。",
			l.Text(Stage7, S7WalGrowthSlowdown, "")))
	}
	out = append(out, "**崩溃恢复未验证**：进程被 `SIGKILL` 或断电时的 WAL 崩溃恢复不在本 PoC 覆盖范围内，落地前补 kill -9 注入测试（见 8.3 节）。")
	return out
}

// readScalesLinearly reports whether the peak read throughput of stage 7
// reaches at least half the logical CPU count, the report's line between a
// read path that scales and one that saturates.
func (l *Log) readScalesLinearly() bool {
	peak, hasPeak := l.Number(Stage7, S7PeakSpeedup)
	ncpu, hasCPU := l.Number(StageEnv, "ncpu")
	return hasPeak && hasCPU && peak >= 0.5*ncpu
}

// limitedFeatures lists the stage 2 feature classes whose coverage is limited.
func (l *Log) limitedFeatures() []string {
	var out []string
	for _, f := range S2Features {
		if v, _ := l.Get(Stage2, f); v == CoverLimited {
			out = append(out, f)
		}
	}
	return out
}

// walGrowthSteps returns the commit counts of the stage 7 WAL growth probe
// in ascending order.
func (l *Log) walGrowthSteps() []int {
	const prefix = "wal_growth_knn_p50_ms_commits_"
	var steps []int
	for name := range l.Stages[Stage7] {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(name, prefix)); err == nil {
			steps = append(steps, n)
		}
	}
	sort.Ints(steps)
	return steps
}

// groupInt adds thousands separators to the integer part of a numeric
// value; anything else is returned unchanged.
func groupInt(s string) string {
	sign, digits, frac := "", s, ""
	if strings.HasPrefix(digits, "-") {
		sign, digits = "-", digits[1:]
	}
	if i := strings.IndexByte(digits, '.'); i >= 0 {
		digits, frac = digits[:i], digits[i:]
	}
	if digits == "" {
		return s
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return s
		}
	}
	return sign + groupDigits(digits) + frac
}

// groupDigits inserts a comma every three digits of an unsigned integer.
func groupDigits(digits string) string {
	var b strings.Builder
	for i := 0; i < len(digits); i++ {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(digits[i])
	}
	return b.String()
}

// humanNS renders nanoseconds in the unit that keeps it readable.
func humanNS(ns float64) string {
	switch {
	case ns < 1e3:
		return fmt.Sprintf("%.0f ns", ns)
	case ns < 1e6:
		return fmt.Sprintf("%.2f µs", ns/1e3)
	default:
		return fmt.Sprintf("%.3f ms", ns/1e6)
	}
}

// humanCount renders a non-negative count with thousands separators and no
// unit.
func humanCount(v float64) string {
	return groupInt(strconv.FormatInt(int64(v), 10))
}
