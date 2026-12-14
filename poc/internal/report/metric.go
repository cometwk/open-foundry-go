// Package report defines the POCMETRIC wire format shared by the validation
// stages (producers, through internal/harness) and the report generator
// (consumer), gates incomplete full-run logs, and renders
// docs/poc-validation-report.md. It depends only on the standard library.
package report

import (
	"fmt"
	"strings"
)

// Prefix opens every structured metric line in a `go test -v` log.
const Prefix = "POCMETRIC|"

// Sep separates stage, name and value. Values may contain it; stages and names may not.
const Sep = "|"

// Stage identifiers: env carries the environment fingerprint, stage1-stage7
// map one-to-one onto the validation checklist in poc/docs/poc.md section 6.
const (
	StageEnv = "env"
	Stage1   = "stage1"
	Stage2   = "stage2"
	Stage3   = "stage3"
	Stage4   = "stage4"
	Stage5   = "stage5"
	Stage6   = "stage6"
	Stage7   = "stage7"
)

// Stages lists the seven validation stages in checklist order.
var Stages = []string{Stage1, Stage2, Stage3, Stage4, Stage5, Stage6, Stage7}

// Run tiers.
const (
	ModeFull  = "full"
	ModeSmoke = "smoke"
)

// Stage outcome values.
const (
	StatusPass    = "pass"
	StatusLimited = "limited"
	StatusFail    = "fail"
)

// Cypher coverage values.
const (
	CoverSupported   = "supported"
	CoverLimited     = "limited"
	CoverUnsupported = "unsupported"
)

// Metric names every stage emits.
const (
	MMode   = "mode"   // full | smoke
	MStatus = "status" // pass | limited | fail
)

// Metric is one structured measurement.
type Metric struct {
	Stage string
	Name  string
	Value string
}

// String renders the wire line.
func (m Metric) String() string {
	return Prefix + m.Stage + Sep + m.Name + Sep + m.Value
}

// ParseLine extracts the metric carried by line. `go test -v` prefixes
// (file:line, subtest indentation) are tolerated; a line that carries no
// metric reports ok=false.
func ParseLine(line string) (Metric, bool) {
	i := strings.Index(line, Prefix)
	if i < 0 {
		return Metric{}, false
	}
	parts := strings.SplitN(line[i+len(Prefix):], Sep, 3)
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return Metric{}, false
	}
	return Metric{Stage: parts[0], Name: parts[1], Value: strings.TrimRight(parts[2], " \t\r")}, true
}

// Valid reports whether stage is a known stage identifier.
func Valid(stage string) bool {
	if stage == StageEnv {
		return true
	}
	for _, s := range Stages {
		if s == stage {
			return true
		}
	}
	return false
}

// Stage 1: SQLite compatibility and parameter binding.
const (
	S1CompatStatus       = "compat_status"        // pass | fail
	S1ParamBindingStatus = "param_binding_status" // pass | fail
	S1QueriesTotal       = "queries_total"
	S1QueriesPassed      = "queries_passed"
	S1ParamKinds         = "param_kinds" // bound parameter kinds verified, comma-separated
)

// Stage 2: the eight OpenCypher feature classes plus the compiler's hard limits.
const (
	S2FeatureMatch         = "match"
	S2FeatureOptionalMatch = "optional_match"
	S2FeatureWith          = "with"
	S2FeatureUnwind        = "unwind"
	S2FeatureVarLenPath    = "varlen_path"
	S2FeatureAggregation   = "aggregation"
	S2FeatureExists        = "exists"
	S2FeaturePatternCompr  = "pattern_comprehension"

	S2FeatureNoteSuffix = "_note" // "<feature>_note" carries the observed evidence

	S2FeaturesSupported   = "features_supported"
	S2FeaturesLimited     = "features_limited"
	S2FeaturesUnsupported = "features_unsupported"
	S2CasesTotal          = "cases_total"
	S2CasesPassed         = "cases_passed"

	S2LimitStarZeroLowerBound = "limit_star_zero_lower_bound"    // rejected | accepted
	S2LimitUnanchoredVarLen   = "limit_unanchored_varlen"        // rejected | accepted
	S2MaxPathTruncation       = "max_path_traversals_truncation" // detected | silent | not_reached
)

// S2Features lists the eight feature classes in checklist order.
var S2Features = []string{
	S2FeatureMatch, S2FeatureOptionalMatch, S2FeatureWith, S2FeatureUnwind,
	S2FeatureVarLenPath, S2FeatureAggregation, S2FeatureExists, S2FeaturePatternCompr,
}

// Stage 3: Chinese FTS5 tokenizer, split into segmentation and pool layers.
const (
	S3TokenizerLayerStatus = "tokenizer_layer_status" // pass | fail: gse adapter only, no SQLite
	S3PoolLayerStatus      = "pool_layer_status"      // pass | fail: FTS5 through the connection pool
	S3FaultAttribution     = "fault_attribution"      // none | registration | segmentation
	S3TokenizerName        = "tokenizer_name"
	S3SegmenterDict        = "segmenter_dict"
	S3PoolConnections      = "pool_connections"
	S3TermQueryStatus      = "term_query_status" // pass | fail
	S3PhraseQueryStatus    = "phrase_query_status"
	S3BM25Status           = "bm25_status"
	S3SnippetStatus        = "snippet_status"
	S3UpdateSyncStatus     = "update_sync_status"
	S3DeleteSyncStatus     = "delete_sync_status"
	S3NegativeControl      = "negative_control_status"  // pass | fail: unregistered tokenizer is rejected
	S3ColocatedSupported   = "colocated_flag_supported" // true | false
	S3DocsIndexed          = "docs_indexed"
)

// Stage 4: vector KNN recall, latency and memory.
const (
	S4VectorsTotal    = "vectors_total"
	S4Dim             = "dim"
	S4QueryCount      = "query_count"
	S4Seed            = "seed"
	S4ChunkSize       = "chunk_size"
	S4CacheSizeKiB    = "cache_size_kib"
	S4Synchronous     = "synchronous"
	S4GroundTruthSecs = "ground_truth_seconds"
	S4WriteSecs       = "write_seconds"
	S4WriteRatePerSec = "write_rate_per_sec"
	S4DBSizeMB        = "db_size_mb"
	S4RecallAt10Cold  = "recall_at10_cold"
	S4RecallAt10Hot   = "recall_at10_hot"
	S4SamplesCold     = "samples_cold"
	S4SamplesHot      = "samples_hot"
	S4WarmupDiscarded = "warmup_discarded"
	S4Repeatability   = "repeatability_status" // pass | fail: same seed reproduces ground truth
	S4UpdateDelete    = "update_delete_status"
	S4ErrorPaths      = "error_paths_status"
	S4PersistDB       = "persisted_db" // path when POC_VECTOR_DB was honoured, else "none"
)

// Latency percentiles of stage 4, split into cold (first queries after
// reopen) and hot (after warm-up) samples.
const (
	S4LatColdP50MS = "latency_p50_ms_cold"
	S4LatColdP95MS = "latency_p95_ms_cold"
	S4LatColdP99MS = "latency_p99_ms_cold"
	S4LatHotP50MS  = "latency_p50_ms_hot"
	S4LatHotP95MS  = "latency_p95_ms_hot"
	S4LatHotP99MS  = "latency_p99_ms_hot"
)

// Memory checkpoints of stage 4: Go heap and process RSS at the build peak,
// after releasing the corpus (baseline), and at the query peak.
const (
	S4MemHeapBuildPeakMB = "mem_heap_alloc_build_peak_mb"
	S4MemRSSBuildPeakMB  = "mem_rss_build_peak_mb"
	S4MemHeapBaselineMB  = "mem_heap_alloc_baseline_mb"
	S4MemRSSBaselineMB   = "mem_rss_baseline_mb"
	S4MemHeapQueryPeakMB = "mem_heap_alloc_query_peak_mb"
	S4MemRSSQueryPeakMB  = "mem_rss_query_peak_mb"
)

// Stage 5: hybrid search, ID mapping and graph hydration.
const (
	S5RRFK             = "rrf_k"
	S5TopKPerRoute     = "top_k_per_route"
	S5DualHitRank      = "dual_hit_rank" // fused rank of the chunk hit by both routes (1 = top)
	S5DualHitScore     = "dual_hit_score"
	S5MappingTotal     = "mapping_total"
	S5MappingResolved  = "mapping_resolved"
	S5MappingPrecision = "mapping_precision"
	S5OrphansInjected  = "orphans_injected"
	S5OrphansDetected  = "orphans_detected"
	S5HydrationStatus  = "hydration_status" // pass | fail
	S5EdgeCasesTotal   = "edge_cases_total"
	S5EdgeCasesPassed  = "edge_cases_passed"
	S5UpdateReindex    = "update_reindex_status" // pass | fail
)

// Stage 6: transaction boundaries across the five stores.
const (
	S6TypedAPITxBoundary = "typed_api_tx_boundary" // joinable | not_joinable
	S6PathA1Status       = "path_a1_status"        // self_deadlock_reproduced | not_reproduced | unexpected
	S6PathA1Error        = "path_a1_error"         // driver error text observed
	S6PathA1ElapsedMS    = "path_a1_elapsed_ms"
	S6PathA2Status       = "path_a2_status" // drift_detected | no_drift
	S6PathA2OrphanRows   = "path_a2_orphan_rows"
	S6AuditorStatus      = "auditor_status" // pass | fail: auditor catches deliberately injected drift
	S6PathBCreateFaults  = "path_b_create_faults_total"
	S6PathBCreatePassed  = "path_b_create_faults_passed"
	S6PathBUpdateFaults  = "path_b_update_faults_total"
	S6PathBUpdatePassed  = "path_b_update_faults_passed"
	S6PathBDeleteFaults  = "path_b_delete_faults_total"
	S6PathBDeletePassed  = "path_b_delete_faults_passed"
	S6PathBFaultsTotal   = "path_b_faults_total"
	S6PathBFaultsPassed  = "path_b_faults_passed"
	S6PathBZeroDrift     = "path_b_zero_drift"          // true | false
	S6ConstraintRollback = "constraint_rollback_status" // pass | fail
	S6ConcurrentRMW      = "concurrent_rmw_status"      // pass | fail
	S6RMWConflicts       = "concurrent_rmw_conflicts"   // read-modify-write collisions observed
)

// Stage 7: multi-hop, filter, hybrid and concurrency performance. Hop metrics
// take the hop count (1, 2, 3, 5); concurrency metrics take the goroutine
// count (8, 16, 32).
const (
	S7NodesTotal        = "nodes_total"
	S7EdgesTotal        = "edges_total"
	S7VectorsTotal      = "vectors_total"
	S7FilterSelectivity = "filter_selectivity"
	S7SamplesPerQuery   = "samples_per_query"
	S7MaxOpenConns      = "max_open_conns"

	S7HopRows      = "hop%d_rows"
	S7HopTruncated = "hop%d_truncated" // true | false
	S7HopCompileUS = "hop%d_compile_p50_us"
	S7HopExecP50MS = "hop%d_exec_p50_ms"
	S7HopExecP95MS = "hop%d_exec_p95_ms"
	S7HopExecP99MS = "hop%d_exec_p99_ms"
	S7HopQPS       = "hop%d_qps"

	S7FilterMatchedRows   = "filter_matched_rows"
	S7FilterJSONP50MS     = "filter_json_p50_ms"
	S7FilterJSONP95MS     = "filter_json_p95_ms"
	S7FilterJSONP99MS     = "filter_json_p99_ms"
	S7FilterPromotedP50MS = "filter_promoted_p50_ms"
	S7FilterPromotedP95MS = "filter_promoted_p95_ms"
	S7FilterPromotedP99MS = "filter_promoted_p99_ms"
	S7FilterSpeedupP50    = "filter_speedup_p50" // json p50 / promoted p50
	S7FilterJSONPlan      = "filter_json_plan"   // EXPLAIN QUERY PLAN, flattened to one line
	S7FilterPromotedPlan  = "filter_promoted_plan"

	S7HybridCorpusVectors = "hybrid_corpus_vectors"
	S7HybridP50MS         = "hybrid_p50_ms"
	S7HybridP95MS         = "hybrid_p95_ms"
	S7HybridP99MS         = "hybrid_p99_ms"
	S7HybridQPS           = "hybrid_qps"

	S7ReadP50MS    = "read%d_p50_ms"
	S7ReadP95MS    = "read%d_p95_ms"
	S7ReadP99MS    = "read%d_p99_ms"
	S7ReadQPS      = "read%d_qps"
	S7ReadErrRate  = "read%d_error_rate"
	S7ReadBusyErrs = "read%d_busy_errors"

	S7RWP50MS     = "rw%d_p50_ms" // read-mostly: %d readers plus writers on the same pool
	S7RWP95MS     = "rw%d_p95_ms"
	S7RWP99MS     = "rw%d_p99_ms"
	S7RWQPS       = "rw%d_qps"
	S7RWErrRate   = "rw%d_error_rate"
	S7RWBusyErrs  = "rw%d_busy_errors"
	S7RWWriteTx   = "rw%d_write_tx_total"
	S7RWWriteFail = "rw%d_write_tx_failed"
)

// Hops and reader counts are fixed so the report can expand the patterns above.
var (
	Hops    = []int{1, 2, 3, 5}
	Readers = []int{8, 16, 32}
)

// s7Names expands the hop-shaped and reader-shaped stage 7 names.
func s7Names() []string {
	var out []string
	for _, h := range Hops {
		out = append(out,
			fmt.Sprintf(S7HopRows, h), fmt.Sprintf(S7HopTruncated, h), fmt.Sprintf(S7HopCompileUS, h),
			fmt.Sprintf(S7HopExecP50MS, h), fmt.Sprintf(S7HopExecP95MS, h), fmt.Sprintf(S7HopExecP99MS, h),
			fmt.Sprintf(S7HopQPS, h),
		)
	}
	for _, r := range Readers {
		out = append(out,
			fmt.Sprintf(S7ReadP50MS, r), fmt.Sprintf(S7ReadP95MS, r), fmt.Sprintf(S7ReadP99MS, r),
			fmt.Sprintf(S7ReadQPS, r), fmt.Sprintf(S7ReadErrRate, r), fmt.Sprintf(S7ReadBusyErrs, r),
		)
	}
	for _, r := range Readers {
		out = append(out,
			fmt.Sprintf(S7RWP50MS, r), fmt.Sprintf(S7RWP95MS, r), fmt.Sprintf(S7RWP99MS, r),
			fmt.Sprintf(S7RWQPS, r), fmt.Sprintf(S7RWErrRate, r), fmt.Sprintf(S7RWBusyErrs, r),
			fmt.Sprintf(S7RWWriteTx, r), fmt.Sprintf(S7RWWriteFail, r),
		)
	}
	return out
}

// Required lists the metric names a full-tier log must carry for stage. A
// stage that misses any of them, reports mode=smoke, or is skipped fails the
// report gate.
func Required(stage string) []string {
	common := []string{MMode, MStatus}
	switch stage {
	case Stage1:
		return append(common, S1CompatStatus, S1ParamBindingStatus, S1QueriesTotal, S1QueriesPassed, S1ParamKinds)
	case Stage2:
		out := append(common, S2FeaturesSupported, S2FeaturesLimited, S2FeaturesUnsupported,
			S2CasesTotal, S2CasesPassed, S2LimitStarZeroLowerBound, S2LimitUnanchoredVarLen, S2MaxPathTruncation)
		return append(out, S2Features...)
	case Stage3:
		return append(common, S3TokenizerLayerStatus, S3PoolLayerStatus, S3FaultAttribution, S3TokenizerName,
			S3SegmenterDict, S3PoolConnections, S3TermQueryStatus, S3PhraseQueryStatus, S3BM25Status,
			S3SnippetStatus, S3UpdateSyncStatus, S3DeleteSyncStatus, S3NegativeControl, S3ColocatedSupported,
			S3DocsIndexed)
	case Stage4:
		return append(common, S4VectorsTotal, S4Dim, S4QueryCount, S4Seed, S4ChunkSize, S4CacheSizeKiB,
			S4Synchronous, S4GroundTruthSecs, S4WriteSecs, S4WriteRatePerSec, S4DBSizeMB, S4RecallAt10Cold,
			S4RecallAt10Hot, S4SamplesCold, S4SamplesHot, S4WarmupDiscarded, S4Repeatability, S4UpdateDelete,
			S4ErrorPaths, S4PersistDB, S4LatColdP50MS, S4LatColdP95MS, S4LatColdP99MS, S4LatHotP50MS,
			S4LatHotP95MS, S4LatHotP99MS, S4MemHeapBuildPeakMB, S4MemRSSBuildPeakMB, S4MemHeapBaselineMB,
			S4MemRSSBaselineMB, S4MemHeapQueryPeakMB, S4MemRSSQueryPeakMB)
	case Stage5:
		return append(common, S5RRFK, S5TopKPerRoute, S5DualHitRank, S5DualHitScore, S5MappingTotal,
			S5MappingResolved, S5MappingPrecision, S5OrphansInjected, S5OrphansDetected, S5HydrationStatus,
			S5EdgeCasesTotal, S5EdgeCasesPassed, S5UpdateReindex)
	case Stage6:
		return append(common, S6TypedAPITxBoundary, S6PathA1Status, S6PathA1Error, S6PathA1ElapsedMS,
			S6PathA2Status, S6PathA2OrphanRows, S6AuditorStatus, S6PathBCreateFaults, S6PathBCreatePassed,
			S6PathBUpdateFaults, S6PathBUpdatePassed, S6PathBDeleteFaults, S6PathBDeletePassed,
			S6PathBFaultsTotal, S6PathBFaultsPassed, S6PathBZeroDrift, S6ConstraintRollback, S6ConcurrentRMW,
			S6RMWConflicts)
	case Stage7:
		out := append(common, S7NodesTotal, S7EdgesTotal, S7VectorsTotal, S7FilterSelectivity,
			S7SamplesPerQuery, S7MaxOpenConns, S7FilterMatchedRows, S7FilterJSONP50MS, S7FilterJSONP95MS,
			S7FilterJSONP99MS, S7FilterPromotedP50MS, S7FilterPromotedP95MS, S7FilterPromotedP99MS,
			S7FilterSpeedupP50, S7FilterJSONPlan, S7FilterPromotedPlan, S7HybridCorpusVectors, S7HybridP50MS,
			S7HybridP95MS, S7HybridP99MS, S7HybridQPS)
		return append(out, s7Names()...)
	}
	return nil
}
