package poc

// Stage 7 of the PoC validation suite (requirements R3, R12): latency
// distributions, throughput and error rates of the read paths an embedded
// graph runtime would run, measured over one deterministic SQLite file built
// in a temp directory and ANALYZEd after the bulk load. Smoke scale is 100
// documents + 800 chunks + 100 topics; POC_FULL=1 is the plan's full scale of
// 1,000 Document + 8,000 Chunk (with FTS5 and 8,000 vectors of 1024
// dimensions) + 1,000 Topic, 10,000 nodes. Measured per query class after
// warm-up, with harness.Scale(30, 100) timed samples each:
//
//	hops     - anchored 1/2/3/5-hop traversals over the RELATED_TO topic
//	           graph (every topic links to the next 4), Cypher compile time
//	           and SQL execution time recorded separately. Every sample must
//	           return 4^hops rows (path multiplicity is preserved) and a
//	           re-run with the traversal cap disabled must return the same
//	           count: MaxPathTraversals truncation is otherwise silent.
//	filter   - `WHERE c.tier = 'gold'` at a fixed ~3% selectivity, compiled
//	           against the default schema (json_extract) and against the
//	           promoted column (NodePromotedProps), both EXPLAIN QUERY PLANs
//	           captured.
//	hybrid   - the stage 5 pipeline (store.Search) end to end over the 8,000
//	           chunk vectors, once right after the bulk load while the WAL
//	           still carries every page, and once after a truncating
//	           checkpoint. This is a different corpus from stage 4's
//	           100,000-vector scan and the metrics say so.
//	readers  - 8/16/32 goroutines running hybrid searches on a pool with 32
//	           connections, read-only and read-mostly-write (one writer at a
//	           fixed cadence in BEGIN IMMEDIATE transactions), 12 operations
//	           per goroutine at the full tier and 4 at smoke; then the same
//	           32-reader write phase again after a truncating checkpoint.
//	wal      - the read penalty of write commits accumulating between WAL
//	           restarts, measured on a single pinned reader while another
//	           connection keeps an older snapshot alive.
//
// BenchmarkStage7* are the supplementary G5 benchmarks (plain `go test
// -bench` output, no POCMETRIC lines). The performance package runs with
// `-p 1` so no other stage competes for the CPU.
//
// Every assertion below encodes behavior first observed with scratch probes
// against the pinned libraries (cypher-sql-go v0.6.0, gosqlite.org v0.14.0
// over modernc.org/sqlite v1.54.0). Probed on an Apple M4 Pro at full scale:
//
//   - A variable-length pattern is anchored only by an inline `{id: …}`
//     property. It compiles to a recursive CTE that walks edge-simple paths
//     (an `instr(trail, …) = 0` check forbids reusing a directed edge) and
//     the cap is applied as `(SELECT * FROM _vl1 LIMIT 50000)` BEFORE the
//     join, so a truncated result looks like a complete one. From
//     topic:0000 the row counts are 4 / 16 / 64 / 1024 for 1 / 2 / 3 / 5
//     hops, identical with the cap disabled; `RETURN DISTINCT b.id` yields
//     16 endpoints at 5 hops. Execution P50 0.10 / 0.12 / 0.22 / 2.61 ms,
//     compile 11-223 µs.
//   - cyphersql.Compile (default schema) renders an unpromoted property as
//     `json_extract(c.properties, '$.tier')` with the plan `SCAN c` (P50
//     2.85 ms over 8,000 chunks); CompileWithSchema with NodePromotedProps
//     renders the physical column with the plan `SEARCH c USING INDEX
//     idx_nodes_kind (kind=? AND tier=?)` (P50 0.09 ms). Both return the
//     same 243 ids.
//   - After the bulk load the WAL still carries every page until a write
//     restarts it. A serial hybrid search costs the same before and after a
//     truncating checkpoint (25.1 ms P50 both ways), so WAL-resident pages
//     add no measurable cost to a single reader; the suite checkpoints after
//     the build anyway and reports the pre-checkpoint measurement as a
//     reference. vec0 reads its vector chunks through sqlite3_blob_read, and
//     every page of such a read is first looked up in the WAL index
//     (sqlite3WalFindFrame); modernc.org implements the WAL index's atomic
//     16-bit loads behind one process-wide mutex, so those lookups
//     serialize across connections.
//   - Read latency grows with the number of write commits since the last WAL
//     restart whenever some reader still holds an older snapshot (which is
//     what keeps a WAL from restarting under continuous read activity): on a
//     single pinned reader, KNN P50 measured 19 / 25 / 32 / 50 / 74 ms after
//     0 / 500 / 1,000 / 2,000 / 3,500 commits of the same chunk, and
//     wal_checkpoint(TRUNCATE) restored 18 ms at once. One foreign commit
//     alone changes nothing (the reader's page cache survives it). With 32
//     readers the effect is amplified out of proportion: the read-mostly-
//     write phase has been observed collapsing to about 1.5 s P50 and 5 s
//     P95 with ZERO lock errors once a few hundred commits had accumulated
//     (goroutine stacks sit in sqlite3WalFindFrame, not in a busy handler, and
//     a 200 ms busy_timeout leaves the stall unchanged), and the very same
//     phase runs at read-only latency right after a truncating checkpoint.
//   - The read path does not scale linearly. Process CPU time confirms the
//     goroutines really run in parallel (a plain SQL scan scales about 6.8x
//     at 16 goroutines), yet aggregate hybrid-search throughput peaks near
//     2-4 concurrent queries (86-98 qps against 40-45 qps serial) and stays
//     flat or declines beyond, with latency growing linearly in the reader
//     count. The suite therefore also reports, per reader count, the
//     aggregate throughput relative to the serial hybrid search
//     (read<N>_speedup) and the peak of that curve.
//   - One BEGIN IMMEDIATE writer never blocks WAL readers with an error
//     (stage 6 pins the queueing of a second writer), so the
//     read-mostly-write phase keeps exactly one writer goroutine.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cyphersql "github.com/vmikhailov/cypher-sql-go"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
	"github.com/openfoundry/poc/internal/store"
)

// Fixed stage 7 fingerprint: the seeds, the graph shape and the query knobs
// are part of the metric set, so a rerun reproduces every number.
const (
	// stage7Seed drives the chunk vectors; the first vector drawn is the
	// hot chunk's.
	stage7Seed = uint64(20261216)
	// stage7QuerySeed drives the query vectors of the serial hybrid phase.
	stage7QuerySeed = uint64(20261217)
	// stage7ReaderSeed is the base of the per-goroutine vector streams of
	// the concurrency phases (reader w uses stage7ReaderSeed + w).
	stage7ReaderSeed = uint64(20261218)
	// stage7WalSeed drives the query vectors of the WAL-resident hybrid
	// measurement and of the WAL growth probe.
	stage7WalSeed = uint64(20261219)

	// stage7TopicDegree is the RELATED_TO out-degree of every topic: topic
	// i links to the next stage7TopicDegree topics. Four sits in the plan's
	// 3-4 band and makes the hop row counts exactly degree^hops.
	stage7TopicDegree = 4
	// stage7Anchor is the fixed traversal anchor.
	stage7Anchor = "topic:0000"
	// stage7TierProp is the promoted chunk property the filter compares on.
	stage7TierProp = "tier"
	// stage7TierValue marks every stage7TierEvery-th chunk: 243 of 8,000
	// chunks (3.04%) at full scale, 25 of 800 at smoke.
	stage7TierValue = "gold"
	stage7TierEvery = 33
	// stage7Query tokenizes to 归档 / 记录, two terms every chunk text
	// carries, so both routes of every hybrid search have hits.
	stage7Query = "归档 记录"
	// stage7FTSExpr is the MATCH expression store.Search derives from
	// stage7Query (quoted tokens, implicit AND).
	stage7FTSExpr = `"归档" "记录"`
	// stage7TopK is the per-route depth of every hybrid search.
	stage7TopK = 10
	// stage7ChunksPerDoc fixes the HAS_CHUNK fan-out.
	stage7ChunksPerDoc = 8

	// stage7MaxPathCap is cypher-sql-go's default MaxPathTraversals; the
	// capped and the disabled-cap runs are compared against it.
	stage7MaxPathCap = 50000
	// stage7FiveHopRowCeiling is the plan's bound for the 5-hop row count.
	stage7FiveHopRowCeiling = 2000
	// stage7MinPool is the plan's pool floor for the concurrency phases.
	stage7MinPool = 32
	// stage7Warmups is the number of untimed runs before a timed phase.
	stage7Warmups = 5

	// The two statuses the read-mostly-write writer alternates on the hot
	// chunk.
	stage7HotStatusA = "hot-a"
	stage7HotStatusB = "hot-b"
)

// stage7WriteCadence is the interval between the writer's BEGIN IMMEDIATE
// transactions in the read-mostly-write phases.
var stage7WriteCadence = 25 * time.Millisecond

func stage7Docs() int            { return harness.Scale(100, 1000) }
func stage7Chunks() int          { return harness.Scale(800, 8000) }
func stage7Topics() int          { return harness.Scale(100, 1000) }
func stage7Samples() int         { return harness.Scale(30, 100) }
func stage7PerGoroutine() int    { return harness.Scale(4, 12) }
func stage7TopicID(i int) string { return fmt.Sprintf("topic:%04d", i) }
func stage7DocID(i int) string   { return fmt.Sprintf("doc:%04d", i) }
func stage7ChunkID(i int) string { return fmt.Sprintf("chunk:%05d", i) }

// stage7GrowthSteps lists the numbers of hot-chunk commits between the KNN
// measurements of the WAL growth probe.
func stage7GrowthSteps() []int {
	if harness.Full() {
		return []int{250, 250, 500} // cumulative 250, 500, 1000
	}
	return []int{100, 100, 200} // cumulative 100, 200, 400
}

// stage7ChunkText is the text of chunk i; every text carries the hybrid
// query's terms.
func stage7ChunkText(i int) string { return fmt.Sprintf("分块文本第%d号，记录归档。", i) }

// stage7ChunkTopics returns the two topics chunk i is ABOUT.
func stage7ChunkTopics(i, topics int) (int, int) {
	return (i * 7) % topics, (i*13 + 31) % topics
}

// stage7GoldIDs lists the chunk ids that carry the tier property, in
// lexicographic order (the ids are zero-padded).
func stage7GoldIDs() []string {
	var ids []string
	for i := 0; i < stage7Chunks(); i += stage7TierEvery {
		ids = append(ids, stage7ChunkID(i))
	}
	return ids
}

// stage7ExpectedHopRows is the exact row count of the anchored h-hop
// traversal: every path is edge-simple (h steps of at most degree never wrap
// around the topic ring at either scale), so the count is the number of
// paths, degree^h.
func stage7ExpectedHopRows(h int) int {
	n := 1
	for i := 0; i < h; i++ {
		n *= stage7TopicDegree
	}
	return n
}

// stage7Options is the plan's stage 7 pool: the promoted tier column, a
// 32-connection pool so goroutine concurrency is never capped by Go pool
// queuing, and BEGIN IMMEDIATE for the writer's transactions.
func stage7Options() harness.Options {
	o := harness.DefaultOptions()
	o.Promoted = []harness.PromotedCol{{Prop: stage7TierProp, Decl: "TEXT"}}
	o.MaxOpenConns = stage7MinPool
	o.MaxIdleConns = stage7MinPool
	o.TxLock = "immediate"
	return o
}

func stage7Fmt(v float64, prec int) string { return strconv.FormatFloat(v, 'f', prec, 64) }

// stage7Checkpoint runs PRAGMA wal_checkpoint(mode) and returns the busy
// flag, the number of frames in the WAL and the number backfilled into the
// database file.
func stage7Checkpoint(ctx context.Context, q harness.DBTX, mode string) (busy, frames, backfilled int, err error) {
	err = q.QueryRowContext(ctx, "PRAGMA wal_checkpoint("+mode+")").Scan(&busy, &frames, &backfilled)
	return busy, frames, backfilled, err
}

// -------------------------------------------------------------- dataset ----

// stage7HotChunk is the chunk the read-mostly-write writer keeps updating in
// place (same text and vector, alternating status).
type stage7HotChunk struct {
	nodeID, text string
	vector       []float32
	searchID     int64
}

// stage7Build loads the whole performance dataset in ONE BEGIN IMMEDIATE
// transaction and runs ANALYZE (the plan requires it before any plan is
// captured); the data stays in the WAL until the caller checkpoints. It
// returns the hot chunk together with the load time. Deterministic: same
// seed, same rows.
func stage7Build(tb testing.TB, ctx context.Context, db *harness.DB) (stage7HotChunk, time.Duration) {
	tb.Helper()
	docs, chunks, topics := stage7Docs(), stage7Chunks(), stage7Topics()
	dim := db.Opts.VectorDim
	rnd := harness.NewRand(stage7Seed)
	var hotVector []float32
	start := time.Now()
	err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
		for i := 0; i < topics; i++ {
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID: stage7TopicID(i), Kind: harness.KindTopic,
				Props: map[string]any{harness.PropName: fmt.Sprintf("主题%d", i)},
			}); err != nil {
				return err
			}
		}
		for i := 0; i < topics; i++ {
			for j := 1; j <= stage7TopicDegree; j++ {
				if err := harness.InsertEdge(ctx, q, harness.Edge{
					From: stage7TopicID(i), To: stage7TopicID((i + j) % topics), Kind: harness.RelRelatedTo,
				}); err != nil {
					return err
				}
			}
		}
		for i := 0; i < docs; i++ {
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID: stage7DocID(i), Kind: harness.KindDocument,
				Props: map[string]any{harness.PropTitle: fmt.Sprintf("文档%d", i)},
			}); err != nil {
				return err
			}
		}
		for i := 0; i < chunks; i++ {
			text := stage7ChunkText(i)
			props := map[string]any{harness.PropText: text, harness.PropStatus: "active"}
			if i%stage7TierEvery == 0 {
				props[stage7TierProp] = stage7TierValue
			}
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: stage7ChunkID(i), Kind: harness.KindChunk, Props: props}); err != nil {
				return err
			}
			if err := harness.InsertEdge(ctx, q, harness.Edge{
				From: stage7DocID(i / stage7ChunksPerDoc), To: stage7ChunkID(i), Kind: harness.RelHasChunk,
			}); err != nil {
				return err
			}
			t1, t2 := stage7ChunkTopics(i, topics)
			for _, topic := range []int{t1, t2} {
				if err := harness.InsertEdge(ctx, q, harness.Edge{
					From: stage7ChunkID(i), To: stage7TopicID(topic), Kind: harness.RelAbout,
				}); err != nil {
					return err
				}
			}
			vec := harness.UnitVector(rnd, dim)
			if _, err := harness.InsertSearchRow(ctx, q, stage7ChunkID(i), text, vec); err != nil {
				return err
			}
			if i == 0 {
				hotVector = vec
			}
		}
		return nil
	})
	if err != nil {
		tb.Fatalf("stage7: build dataset: %v", err)
	}
	if _, err := db.ExecContext(ctx, "ANALYZE"); err != nil {
		tb.Fatalf("stage7: ANALYZE: %v", err)
	}
	hotSearchID, err := harness.SearchID(ctx, db, stage7ChunkID(0))
	if err != nil {
		tb.Fatalf("stage7: search id of the hot chunk: %v", err)
	}
	return stage7HotChunk{nodeID: stage7ChunkID(0), text: stage7ChunkText(0), vector: hotVector, searchID: hotSearchID}, time.Since(start)
}

// stage7Counts holds the row counts of the five stores, captured once after
// the build and again after every read-mostly-write phase.
type stage7Counts struct {
	nodes, edges, mappings, fts, vectors int
}

// stage7Count reads the row counts of the five stores.
func stage7Count(ctx context.Context, q harness.DBTX) (stage7Counts, error) {
	var c stage7Counts
	for _, s := range []struct {
		dst   *int
		query string
	}{
		{&c.nodes, "SELECT count(*) FROM " + harness.NodesTable},
		{&c.edges, "SELECT count(*) FROM " + harness.EdgesTable},
		{&c.mappings, "SELECT count(*) FROM " + harness.SearchMappingTable},
		{&c.fts, "SELECT count(*) FROM " + harness.FTSTable},
		{&c.vectors, "SELECT count(*) FROM " + harness.VectorsTable},
	} {
		if err := q.QueryRowContext(ctx, s.query).Scan(s.dst); err != nil {
			return c, err
		}
	}
	return c, nil
}

// ------------------------------------------------------------- queries ----

// stage7MustCompile compiles cypher with params under cfg.
func stage7MustCompile(tb testing.TB, cypher string, params map[string]any, cfg cyphersql.SchemaConfig) *cyphersql.CompiledQuery {
	tb.Helper()
	q, err := cyphersql.CompileWithOptions(cypher, params, cfg)
	if err != nil {
		tb.Fatalf("stage7: compile %q: %v", cypher, err)
	}
	return q
}

// stage7HopCypher is the anchored h-hop traversal of the topic ring.
func stage7HopCypher(h int) string {
	return fmt.Sprintf("MATCH (a:Topic {id: $anchor})-[:RELATED_TO*%d..%d]->(b) RETURN b.id", h, h)
}

// stage7RunHop executes a compiled query through q, reading every row, and
// returns the row count.
func stage7RunHop(ctx context.Context, q harness.DBTX, c *cyphersql.CompiledQuery) (int, error) {
	rows, err := q.QueryContext(ctx, c.SQL, c.NamedArgs()...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		n++
	}
	return n, rows.Err()
}

// stage7StringIDs executes sqlText through q with args and returns the single
// string column of every row, sorted.
func stage7StringIDs(ctx context.Context, q harness.DBTX, sqlText string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids, rows.Err()
}

// stage7Plan flattens EXPLAIN QUERY PLAN of sqlText to one line.
func stage7Plan(ctx context.Context, q harness.DBTX, sqlText string) (string, error) {
	rows, err := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sqlText)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			return "", err
		}
		lines = append(lines, detail)
	}
	return strings.Join(lines, " || "), rows.Err()
}

// stage7Time runs fn stage7Warmups times untimed, then samples times, and
// returns the timed durations. fn reports whether its result was valid; an
// invalid result aborts the phase, so a truncated or empty result never
// enters the latency samples.
func stage7Time(tb testing.TB, samples int, fn func() bool) []time.Duration {
	tb.Helper()
	for i := 0; i < stage7Warmups; i++ {
		if !fn() {
			tb.Fatalf("stage7: warm-up run returned an invalid result")
		}
	}
	timed := make([]time.Duration, 0, samples)
	for i := 0; i < samples; i++ {
		start := time.Now()
		ok := fn()
		timed = append(timed, time.Since(start))
		if !ok {
			tb.Fatalf("stage7: timed sample %d returned an invalid result", i)
		}
	}
	return timed
}

// stage7Total sums a sample set.
func stage7Total(samples []time.Duration) time.Duration {
	var total time.Duration
	for _, d := range samples {
		total += d
	}
	return total
}

// stage7SearchVectors derives count query vectors from seed.
func stage7SearchVectors(seed uint64, count, dim int) [][]float32 {
	rnd := harness.NewRand(seed)
	vectors := make([][]float32, count)
	for i := range vectors {
		vectors[i] = harness.UnitVector(rnd, dim)
	}
	return vectors
}

// stage7HybridLatency times len(vectors) hybrid searches, cycling over the
// query vectors. Every sample must return hits from both routes.
func stage7HybridLatency(tb testing.TB, ctx context.Context, db *harness.DB, vectors [][]float32) []time.Duration {
	tb.Helper()
	next := 0
	return stage7Time(tb, len(vectors), func() bool {
		hits, rep, err := store.Search(ctx, db, store.Request{Query: stage7Query, Vector: vectors[next%len(vectors)]},
			store.Options{TopK: stage7TopK})
		next++
		return err == nil && len(hits) > 0 && rep != nil && rep.FTSHits > 0 && rep.VectorHits > 0
	})
}

// ------------------------------------------------------------ hop case ----

// stage7HopCase measures the anchored h-hop traversal: the truncation probe
// first (nothing truncated is ever timed), then Cypher compile time and SQL
// execution time separately, every timed sample re-checked for the exact row
// count.
func stage7HopCase(t *testing.T, ctx context.Context, db *harness.DB, h int) {
	t.Helper()
	samples := stage7Samples()
	cypher := stage7HopCypher(h)
	params := map[string]any{"anchor": stage7Anchor}
	want := stage7ExpectedHopRows(h)

	schema := db.Opts.Schema()
	capped := stage7MustCompile(t, cypher, params, schema)
	cappedRows, err := stage7RunHop(ctx, db, capped)
	if err != nil {
		t.Fatalf("hop %d, default cap: %v", h, err)
	}
	// The cap drops rows silently, so the only detector is a re-run with
	// the cap disabled and a row-count comparison (stage 2 pins this).
	uncapped := schema
	uncapped.MaxPathTraversals = -1
	uncappedRows, err := stage7RunHop(ctx, db, stage7MustCompile(t, cypher, params, uncapped))
	if err != nil {
		t.Fatalf("hop %d, cap disabled: %v", h, err)
	}
	truncated := cappedRows != uncappedRows || cappedRows >= stage7MaxPathCap
	if truncated || cappedRows != want || cappedRows == 0 {
		harness.EmitValue(t, report.Stage7, fmt.Sprintf(report.S7HopTruncated, h), strconv.FormatBool(truncated))
		t.Fatalf("hop %d: rows %d with the default cap, %d with it disabled, want %d (truncated %v)",
			h, cappedRows, uncappedRows, want, truncated)
	}
	if h == 5 && cappedRows >= stage7FiveHopRowCeiling {
		t.Fatalf("5-hop rows %d reach the plan's ceiling of %d", cappedRows, stage7FiveHopRowCeiling)
	}

	var compile []time.Duration
	for i := 0; i < samples; i++ {
		start := time.Now()
		if _, err := cyphersql.CompileWithOptions(cypher, params, schema); err != nil {
			t.Fatalf("hop %d: compile sample %d: %v", h, i, err)
		}
		compile = append(compile, time.Since(start))
	}
	compileLat, err := harness.Percentiles(compile)
	if err != nil {
		t.Fatalf("hop %d: compile percentiles: %v", h, err)
	}
	exec := stage7Time(t, samples, func() bool {
		n, err := stage7RunHop(ctx, db, capped)
		return err == nil && n == want
	})
	execLat, err := harness.Percentiles(exec)
	if err != nil {
		t.Fatalf("hop %d: execution percentiles: %v", h, err)
	}

	harness.Emit(t, report.Stage7, fmt.Sprintf(report.S7HopRows, h), cappedRows)
	harness.EmitValue(t, report.Stage7, fmt.Sprintf(report.S7HopTruncated, h), strconv.FormatBool(false))
	harness.Emit(t, report.Stage7, fmt.Sprintf(report.S7HopCompileUS, h),
		stage7Fmt(float64(compileLat.P50.Nanoseconds())/1000.0, 1))
	execLat.EmitPercentiles(t, report.Stage7, fmt.Sprintf("hop%d_exec", h), "")
	harness.Emit(t, report.Stage7, fmt.Sprintf(report.S7HopQPS, h),
		stage7Fmt(float64(samples)/stage7Total(exec).Seconds(), 2))
}

// ------------------------------------------------------- concurrency ----

// stage7IsLockError reports whether an error text names a lock wait:
// SQLITE_BUSY or database is locked.
func stage7IsLockError(text string) bool {
	return strings.Contains(text, "SQLITE_BUSY") || strings.Contains(text, "database is locked")
}

// stage7Phase is the outcome of one concurrency phase: the latency of every
// successful reader operation, the error counters of all reader operations
// and the wall time from the first reader start to the last reader finish.
type stage7Phase struct {
	samples   []time.Duration
	ops       int
	errs      int
	busy      int
	firstErrs []string // up to three error texts per goroutine
	wall      time.Duration
}

// stage7WriterStats counts the writer's transactions of a read-mostly-write
// phase.
type stage7WriterStats struct {
	total, failed, busy int
	firstErr            string
}

// stage7HotInput is the writer's update of the hot chunk with status.
func stage7HotInput(hot *stage7HotChunk, status string) store.ChunkInput {
	return store.ChunkInput{ID: hot.nodeID, Text: hot.text, Status: status, Vector: hot.vector}
}

// stage7RunPhase runs readers goroutines, each performing per hybrid
// searches with its own vector stream, and — when hot is non-nil — one
// writer goroutine that updates the hot chunk in a BEGIN IMMEDIATE
// transaction on a fixed cadence until the readers are done. Every
// goroutine is joined before the call returns, and none of them touches the
// testing.T.
func stage7RunPhase(ctx context.Context, db *harness.DB, readers, per int, hot *stage7HotChunk) (*stage7Phase, stage7WriterStats) {
	ph := &stage7Phase{ops: readers * per}
	var wr stage7WriterStats
	dim := db.Opts.VectorDim
	done := make(chan struct{})

	var writerWG sync.WaitGroup
	if hot != nil {
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			ticker := time.NewTicker(stage7WriteCadence)
			defer ticker.Stop()
			status := stage7HotStatusB
			for {
				// The done check runs first so a pending tick cannot extend
				// the phase past the readers.
				select {
				case <-done:
					return
				default:
				}
				select {
				case <-done:
					return
				case <-ticker.C:
				}
				if status == stage7HotStatusA {
					status = stage7HotStatusB
				} else {
					status = stage7HotStatusA
				}
				_, err := store.Write(ctx, db.SQL(), db.Opts, store.OpUpdate, stage7HotInput(hot, status), hot.searchID, nil)
				wr.total++
				if err != nil {
					wr.failed++
					if stage7IsLockError(err.Error()) {
						wr.busy++
					}
					if wr.firstErr == "" {
						wr.firstErr = err.Error()
					}
				}
			}
		}()
	}

	// Each goroutine writes only its own slot; the WaitGroup publishes the
	// slots to the caller.
	type local struct {
		samples   []time.Duration
		errs      int
		busy      int
		firstErrs []string
	}
	locals := make([]local, readers)
	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < readers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rnd := harness.NewRand(stage7ReaderSeed + uint64(w))
			lc := &locals[w]
			for i := 0; i < per; i++ {
				vec := harness.UnitVector(rnd, dim)
				at := time.Now()
				_, _, err := store.Search(ctx, db, store.Request{Query: stage7Query, Vector: vec}, store.Options{TopK: stage7TopK})
				elapsed := time.Since(at)
				if err != nil {
					lc.errs++
					if stage7IsLockError(err.Error()) {
						lc.busy++
					}
					if len(lc.firstErrs) < 3 {
						lc.firstErrs = append(lc.firstErrs, err.Error())
					}
					continue
				}
				lc.samples = append(lc.samples, elapsed)
			}
		}(w)
	}
	wg.Wait()
	ph.wall = time.Since(start)
	close(done)
	writerWG.Wait()

	for i := range locals {
		ph.samples = append(ph.samples, locals[i].samples...)
		ph.errs += locals[i].errs
		ph.busy += locals[i].busy
		ph.firstErrs = append(ph.firstErrs, locals[i].firstErrs...)
	}
	return ph, wr
}

// stage7EmitPhase prints the latency percentiles, throughput and error
// counters of a phase under "<prefix>_…".
func stage7EmitPhase(t *testing.T, prefix string, ph *stage7Phase) {
	t.Helper()
	lat, err := harness.Percentiles(ph.samples)
	if err != nil {
		t.Fatalf("stage7: %s: %v", prefix, err)
	}
	lat.EmitPercentiles(t, report.Stage7, prefix, "")
	harness.Emit(t, report.Stage7, prefix+"_qps", stage7Fmt(float64(ph.ops)/ph.wall.Seconds(), 2))
	harness.Emit(t, report.Stage7, prefix+"_error_rate", stage7Fmt(float64(ph.errs)/float64(ph.ops), 4))
	harness.Emit(t, report.Stage7, prefix+"_busy_errors", ph.busy)
}

// stage7EmitWriter prints the writer's transaction counters under prefix.
func stage7EmitWriter(t *testing.T, prefix string, wr stage7WriterStats) {
	t.Helper()
	harness.Emit(t, report.Stage7, prefix+"_write_tx_total", wr.total)
	harness.Emit(t, report.Stage7, prefix+"_write_tx_failed", wr.failed)
	harness.Emit(t, report.Stage7, prefix+"_write_busy_errors", wr.busy)
	if wr.firstErr != "" {
		harness.EmitValue(t, report.Stage7, prefix+"_write_first_error", wr.firstErr)
	}
}

// stage7CheckReaders fails the test for every reader error that is not a
// lock wait; lock waits are reported through the metrics, never hidden and
// never silently turned into a pass.
func stage7CheckReaders(t *testing.T, prefix string, ph *stage7Phase) {
	t.Helper()
	for _, text := range ph.firstErrs {
		harness.EmitValue(t, report.Stage7, prefix+"_first_error", text)
		break
	}
	if ph.busy < ph.errs {
		t.Errorf("%s: %d of %d reader errors are not lock waits: %v", prefix, ph.errs-ph.busy, ph.errs, ph.firstErrs)
	}
}

// stage7CheckHotChunk asserts that the writer only updated in place: the
// five stores keep their row counts and the hot chunk holds one of its two
// statuses.
func stage7CheckHotChunk(t *testing.T, ctx context.Context, db *harness.DB, prefix string, counts stage7Counts, hot *stage7HotChunk) {
	t.Helper()
	after, err := stage7Count(ctx, db)
	if err != nil {
		t.Fatalf("%s: count stores after the phase: %v", prefix, err)
	}
	if after != counts {
		t.Errorf("%s: store counts changed from %+v to %+v", prefix, counts, after)
	}
	var status string
	if err := db.QueryRowContext(ctx,
		"SELECT json_extract(properties, '$."+harness.PropStatus+"') FROM "+harness.NodesTable+" WHERE id = ?",
		hot.nodeID).Scan(&status); err != nil {
		t.Fatalf("%s: read the hot chunk status: %v", prefix, err)
	}
	if status != stage7HotStatusA && status != stage7HotStatusB {
		t.Errorf("%s: hot chunk status %q, want %q or %q", prefix, status, stage7HotStatusA, stage7HotStatusB)
	}
}

// stage7KNNMedian times runs KNN searches of vec on q and returns the median
// latency.
func stage7KNNMedian(ctx context.Context, q harness.DBTX, vec []float32, runs int) (time.Duration, error) {
	lat := make([]time.Duration, 0, runs)
	for i := 0; i < runs; i++ {
		start := time.Now()
		c, err := store.VectorRoute(ctx, q, vec, stage7TopK)
		if err != nil {
			return 0, err
		}
		if len(c) == 0 {
			return 0, fmt.Errorf("KNN returned no rows")
		}
		lat = append(lat, time.Since(start))
	}
	slices.Sort(lat)
	return lat[len(lat)/2], nil
}

// ---------------------------------------------------------------- test ----

// stage7Suite accumulates the per-case verdicts feeding the stage 7 status,
// so it is computed from what actually happened and emitted exactly once.
type stage7Suite struct {
	total, passed int
}

// runCase wraps one case in a subtest and counts it whatever its outcome.
func (s *stage7Suite) runCase(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	s.total++
	if t.Run(name, fn) {
		s.passed++
	}
}

// TestStage7Performance is the R12 stage 7 entry. Running it via -run
// TestStage7Performance exercises the whole stage standalone: it builds the
// deterministic graph in a temp database, measures hops, filter, hybrid
// recall, concurrency and the WAL growth penalty, and emits the complete
// stage 7 metric set exactly once.
func TestStage7Performance(t *testing.T) {
	ctx := context.Background()
	s := &stage7Suite{}

	db := harness.Open(t, stage7Options())
	hot, buildTime := stage7Build(t, ctx, db)
	counts, err := stage7Count(ctx, db)
	if err != nil {
		t.Fatalf("stage7: count stores: %v", err)
	}
	docs, chunks, topics := stage7Docs(), stage7Chunks(), stage7Topics()

	// Throughput of the serial hybrid search and of every read-only reader
	// count, kept to derive the concurrency scaling after both were measured.
	var serialQPS float64
	readQPS := make(map[int]float64, len(report.Readers))

	harness.Emit(t, report.Stage7, report.S7NodesTotal, counts.nodes)
	harness.Emit(t, report.Stage7, report.S7EdgesTotal, counts.edges)
	harness.Emit(t, report.Stage7, report.S7VectorsTotal, counts.vectors)
	harness.Emit(t, report.Stage7, "docs_total", docs)
	harness.Emit(t, report.Stage7, "chunks_total", chunks)
	harness.Emit(t, report.Stage7, "topics_total", topics)
	harness.Emit(t, report.Stage7, "topic_out_degree", stage7TopicDegree)
	harness.Emit(t, report.Stage7, "build_seconds", stage7Fmt(buildTime.Seconds(), 3))
	harness.Emit(t, report.Stage7, report.S7SamplesPerQuery, stage7Samples())
	harness.Emit(t, report.Stage7, report.S7MaxOpenConns, db.Opts.MaxOpenConns)
	harness.Emit(t, report.Stage7, "per_goroutine_ops", stage7PerGoroutine())
	harness.Emit(t, report.Stage7, "write_cadence_ms", stage7WriteCadence.Milliseconds())
	harness.EmitValue(t, report.Stage7, "hybrid_scale_note",
		fmt.Sprintf("hybrid recall runs over the %d-vector stage 7 corpus, not stage 4's standalone vector corpus", chunks))

	// Right after the bulk load the WAL still carries every page. One
	// hybrid measurement in that state serves as the reference for what the
	// checkpoint below changes; everything else is measured after it.
	s.runCase(t, "wal_resident_reads", func(t *testing.T) {
		lat, err := harness.Percentiles(stage7HybridLatency(t, ctx, db, stage7SearchVectors(stage7WalSeed, stage7Samples(), db.Opts.VectorDim)))
		if err != nil {
			t.Fatalf("WAL-resident hybrid percentiles: %v", err)
		}
		lat.EmitPercentiles(t, report.Stage7, "hybrid_wal_resident", "")
	})

	// Bulk-load hygiene: restart the WAL so the read measurements below
	// start from a settled database.
	busy, frames, backfilled, err := stage7Checkpoint(ctx, db, "TRUNCATE")
	if err != nil {
		t.Fatalf("stage7: checkpoint after the build: %v", err)
	}
	harness.Emit(t, report.Stage7, "build_wal_busy", busy)
	harness.Emit(t, report.Stage7, "build_wal_frames", frames)
	harness.Emit(t, report.Stage7, "build_wal_backfilled_frames", backfilled)

	s.runCase(t, "dataset", func(t *testing.T) {
		// RELATED_TO: topics x degree; HAS_CHUNK: one per chunk; ABOUT: two
		// per chunk.
		wantEdges := topics*stage7TopicDegree + chunks*3
		if counts.nodes != docs+chunks+topics || counts.edges != wantEdges {
			t.Errorf("graph = %d nodes / %d edges, want %d / %d", counts.nodes, counts.edges, docs+chunks+topics, wantEdges)
		}
		if counts.mappings != chunks || counts.fts != chunks || counts.vectors != chunks {
			t.Errorf("index rows = mapping %d, fts %d, vectors %d, want %d each", counts.mappings, counts.fts, counts.vectors, chunks)
		}
		if db.Opts.MaxOpenConns < stage7MinPool {
			t.Errorf("MaxOpenConns = %d, want >= %d so pool queuing cannot mask lock contention", db.Opts.MaxOpenConns, stage7MinPool)
		}
	})

	s.runCase(t, "hops", func(t *testing.T) {
		for _, h := range report.Hops {
			t.Run(fmt.Sprintf("hop%d", h), func(t *testing.T) { stage7HopCase(t, ctx, db, h) })
		}
	})

	s.runCase(t, "five_hop_no_truncation", func(t *testing.T) {
		rows := stage7ExpectedHopRows(5)
		if rows >= stage7FiveHopRowCeiling || rows >= stage7MaxPathCap {
			t.Fatalf("5-hop rows %d: want below the plan ceiling %d and the cap %d", rows, stage7FiveHopRowCeiling, stage7MaxPathCap)
		}
		distinct := stage7MustCompile(t,
			"MATCH (a:Topic {id: $anchor})-[:RELATED_TO*5..5]->(b) RETURN DISTINCT b.id",
			map[string]any{"anchor": stage7Anchor}, db.Opts.Schema())
		endpoints, err := stage7StringIDs(ctx, db, distinct.SQL, distinct.NamedArgs()...)
		if err != nil {
			t.Fatalf("distinct 5-hop endpoints: %v", err)
		}
		// Sixteen sums of five steps of 1..4: 5 through 20.
		if len(endpoints) != 16 {
			t.Errorf("distinct 5-hop endpoints = %d, want 16", len(endpoints))
		}
		harness.Emit(t, report.Stage7, "hop5_distinct_endpoints", len(endpoints))
	})

	s.runCase(t, "filter_json_vs_promoted", func(t *testing.T) {
		const cypher = "MATCH (c:Chunk) WHERE c.tier = 'gold' RETURN c.id"
		// The same statement on the same database: only the schema the
		// compiler is given differs.
		jsonQ, err := cyphersql.Compile(cypher)
		if err != nil {
			t.Fatalf("compile json variant: %v", err)
		}
		promQ, err := cyphersql.CompileWithSchema(cypher, db.Opts.Schema())
		if err != nil {
			t.Fatalf("compile promoted variant: %v", err)
		}
		if !strings.Contains(jsonQ.SQL, "json_extract(c.properties, '$.tier')") || strings.Contains(jsonQ.SQL, "c.tier = ") {
			t.Errorf("json variant SQL does not read the property through json_extract: %s", jsonQ.SQL)
		}
		if !strings.Contains(promQ.SQL, "c.tier = 'gold'") || strings.Contains(promQ.SQL, "json_extract(c.properties, '$.tier')") {
			t.Errorf("promoted variant SQL does not read the physical column: %s", promQ.SQL)
		}
		jsonPlan, err := stage7Plan(ctx, db, jsonQ.SQL)
		if err != nil {
			t.Fatalf("plan of the json variant: %v", err)
		}
		promPlan, err := stage7Plan(ctx, db, promQ.SQL)
		if err != nil {
			t.Fatalf("plan of the promoted variant: %v", err)
		}
		if !strings.Contains(jsonPlan, "SCAN c") {
			t.Errorf("json plan does not scan nodes: %s", jsonPlan)
		}
		if !strings.Contains(promPlan, "idx_nodes_kind (kind=? AND tier=?)") {
			t.Errorf("promoted plan does not use the covering kind/tier index: %s", promPlan)
		}

		// Both variants must return exactly the marked chunks.
		gold := stage7GoldIDs()
		jsonIDs, err := stage7StringIDs(ctx, db, jsonQ.SQL)
		if err != nil {
			t.Fatalf("run json variant: %v", err)
		}
		promIDs, err := stage7StringIDs(ctx, db, promQ.SQL)
		if err != nil {
			t.Fatalf("run promoted variant: %v", err)
		}
		if !slices.Equal(jsonIDs, gold) || !slices.Equal(promIDs, gold) {
			t.Errorf("filter ids: json %d, promoted %d, want the %d marked chunks", len(jsonIDs), len(promIDs), len(gold))
		}
		selectivity := float64(len(gold)) / float64(chunks)
		if selectivity < 0.01 || selectivity > 0.05 {
			t.Fatalf("filter selectivity %.4f leaves the plan's 1%%-5%% band", selectivity)
		}

		samples := stage7Samples()
		jsonLat := stage7Time(t, samples, func() bool {
			ids, err := stage7StringIDs(ctx, db, jsonQ.SQL)
			return err == nil && len(ids) == len(gold)
		})
		promLat := stage7Time(t, samples, func() bool {
			ids, err := stage7StringIDs(ctx, db, promQ.SQL)
			return err == nil && len(ids) == len(gold)
		})
		jsonPercentiles, err := harness.Percentiles(jsonLat)
		if err != nil {
			t.Fatalf("json percentiles: %v", err)
		}
		promPercentiles, err := harness.Percentiles(promLat)
		if err != nil {
			t.Fatalf("promoted percentiles: %v", err)
		}

		harness.Emit(t, report.Stage7, report.S7FilterMatchedRows, len(gold))
		harness.EmitValue(t, report.Stage7, report.S7FilterSelectivity, stage7Fmt(selectivity, 4))
		harness.EmitValue(t, report.Stage7, report.S7FilterJSONPlan, jsonPlan)
		harness.EmitValue(t, report.Stage7, report.S7FilterPromotedPlan, promPlan)
		jsonPercentiles.EmitPercentiles(t, report.Stage7, "filter_json", "")
		promPercentiles.EmitPercentiles(t, report.Stage7, "filter_promoted", "")
		harness.EmitValue(t, report.Stage7, report.S7FilterSpeedupP50,
			stage7Fmt(float64(jsonPercentiles.P50)/float64(promPercentiles.P50), 2))
	})

	s.runCase(t, "hybrid_recall", func(t *testing.T) {
		samples := stage7Samples()
		vectors := stage7SearchVectors(stage7QuerySeed, samples, db.Opts.VectorDim)
		hybrid := stage7HybridLatency(t, ctx, db, vectors)
		next := 0
		fts := stage7Time(t, samples, func() bool {
			c, err := store.FTSRoute(ctx, db, stage7FTSExpr, stage7TopK)
			next++
			return err == nil && len(c) > 0
		})
		next = 0
		knn := stage7Time(t, samples, func() bool {
			c, err := store.VectorRoute(ctx, db, vectors[next%len(vectors)], stage7TopK)
			next++
			return err == nil && len(c) > 0
		})
		hybridLat, err := harness.Percentiles(hybrid)
		if err != nil {
			t.Fatalf("hybrid percentiles: %v", err)
		}
		ftsLat, err := harness.Percentiles(fts)
		if err != nil {
			t.Fatalf("fts percentiles: %v", err)
		}
		knnLat, err := harness.Percentiles(knn)
		if err != nil {
			t.Fatalf("knn percentiles: %v", err)
		}

		harness.Emit(t, report.Stage7, report.S7HybridCorpusVectors, counts.vectors)
		hybridLat.EmitPercentiles(t, report.Stage7, "hybrid", "")
		serialQPS = float64(samples) / stage7Total(hybrid).Seconds()
		harness.EmitValue(t, report.Stage7, report.S7HybridQPS, stage7Fmt(serialQPS, 2))
		harness.EmitValue(t, report.Stage7, "hybrid_fts_p50_ms", harness.Millis(ftsLat.P50))
		harness.EmitValue(t, report.Stage7, "hybrid_knn_p50_ms", harness.Millis(knnLat.P50))
	})

	s.runCase(t, "concurrent_read", func(t *testing.T) {
		for _, n := range report.Readers {
			t.Run(fmt.Sprintf("read%d", n), func(t *testing.T) {
				ph, _ := stage7RunPhase(ctx, db, n, stage7PerGoroutine(), nil)
				prefix := fmt.Sprintf("read%d", n)
				stage7EmitPhase(t, prefix, ph)
				stage7CheckReaders(t, prefix, ph)
				readQPS[n] = float64(ph.ops) / ph.wall.Seconds()
				if ph.errs != 0 {
					t.Errorf("%s: %d reader errors, want 0 on a read-only pool", prefix, ph.errs)
				}
			})
		}
	})

	// The three read-mostly-write phases run back to back on one database,
	// so the writer's commits accumulate between them exactly as they would
	// in a continuously running system. Latency is reported as measured.
	s.runCase(t, "concurrent_read_write", func(t *testing.T) {
		for _, n := range report.Readers {
			t.Run(fmt.Sprintf("rw%d", n), func(t *testing.T) {
				ph, wr := stage7RunPhase(ctx, db, n, stage7PerGoroutine(), &hot)
				prefix := fmt.Sprintf("rw%d", n)
				stage7EmitPhase(t, prefix, ph)
				stage7CheckReaders(t, prefix, ph)
				stage7EmitWriter(t, prefix, wr)
				if wr.busy < wr.failed {
					t.Errorf("%s: %d of %d writer errors are not lock waits: %s", prefix, wr.failed-wr.busy, wr.failed, wr.firstErr)
				}
				if harness.Full() && wr.total == 0 {
					t.Errorf("%s: the writer completed no transaction during the phase", prefix)
				}
				stage7CheckHotChunk(t, ctx, db, prefix, counts, &hot)
			})
		}
	})

	// The same 32-reader write phase once more, after a truncating
	// checkpoint restarted the WAL: shows how much of the latency above was
	// the accumulated-WAL penalty.
	s.runCase(t, "rw32_after_checkpoint", func(t *testing.T) {
		if _, _, _, err := stage7Checkpoint(ctx, db, "TRUNCATE"); err != nil {
			t.Fatalf("checkpoint before the phase: %v", err)
		}
		const prefix = "rw32_after_checkpoint"
		ph, wr := stage7RunPhase(ctx, db, 32, stage7PerGoroutine(), &hot)
		stage7EmitPhase(t, prefix, ph)
		stage7CheckReaders(t, prefix, ph)
		stage7EmitWriter(t, prefix, wr)
		if wr.busy < wr.failed {
			t.Errorf("%s: %d of %d writer errors are not lock waits: %s", prefix, wr.failed-wr.busy, wr.failed, wr.firstErr)
		}
		stage7CheckHotChunk(t, ctx, db, prefix, counts, &hot)
	})

	// The penalty itself, isolated on a single pinned reader: commits of the
	// hot chunk pile up while another connection keeps an older snapshot
	// alive (so the WAL cannot restart), and one checkpoint undoes it.
	s.runCase(t, "wal_growth_penalty", func(t *testing.T) {
		reader, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin reader: %v", err)
		}
		t.Cleanup(func() { _ = reader.Close() })
		blocker, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin blocker: %v", err)
		}
		t.Cleanup(func() { _ = blocker.Close() })
		if _, err := blocker.ExecContext(ctx, "BEGIN"); err != nil {
			t.Fatalf("begin blocker transaction: %v", err)
		}
		var n int
		if err := blocker.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.NodesTable).Scan(&n); err != nil {
			t.Fatalf("blocker read: %v", err)
		}
		vec := harness.UnitVector(harness.NewRand(stage7WalSeed+1), db.Opts.VectorDim)
		knn := func(what string) time.Duration {
			t.Helper()
			median, err := stage7KNNMedian(ctx, reader, vec, 9)
			if err != nil {
				t.Fatalf("KNN %s: %v", what, err)
			}
			return median
		}
		status := stage7HotStatusA
		commits := func(count int) {
			for i := 0; i < count; i++ {
				if status == stage7HotStatusA {
					status = stage7HotStatusB
				} else {
					status = stage7HotStatusA
				}
				if _, err := store.Write(ctx, db.SQL(), db.Opts, store.OpUpdate, stage7HotInput(&hot, status), hot.searchID, nil); err != nil {
					t.Fatalf("hot commit: %v", err)
				}
			}
		}

		base := knn("before any commit")
		harness.EmitValue(t, report.Stage7, "wal_growth_knn_p50_ms_commits_0", harness.Millis(base))
		last := base
		total := 0
		for _, step := range stage7GrowthSteps() {
			commits(step)
			total += step
			last = knn(fmt.Sprintf("after %d commits", total))
			harness.Emit(t, report.Stage7, fmt.Sprintf("wal_growth_knn_p50_ms_commits_%d", total), harness.Millis(last))
			// A passive checkpoint reports the WAL state; it cannot pass the
			// blocker's snapshot.
			busy, frames, _, err := stage7Checkpoint(ctx, db, "PASSIVE")
			if err != nil {
				t.Fatalf("passive checkpoint after %d commits: %v", total, err)
			}
			harness.Emit(t, report.Stage7, fmt.Sprintf("wal_growth_wal_busy_commits_%d", total), busy)
			harness.Emit(t, report.Stage7, fmt.Sprintf("wal_growth_wal_frames_commits_%d", total), frames)
		}
		if last <= base {
			t.Errorf("KNN P50 did not grow with %d commits since the WAL restart: %s before, %s after", total, base, last)
		}
		harness.EmitValue(t, report.Stage7, "wal_growth_slowdown_factor", stage7Fmt(float64(last)/float64(base), 2))

		if _, err := blocker.ExecContext(ctx, "COMMIT"); err != nil {
			t.Fatalf("commit blocker transaction: %v", err)
		}
		if _, _, _, err := stage7Checkpoint(ctx, db, "TRUNCATE"); err != nil {
			t.Fatalf("checkpoint after the blocker released: %v", err)
		}
		recovered := knn("after the checkpoint")
		harness.EmitValue(t, report.Stage7, "wal_growth_recovered_knn_p50_ms", harness.Millis(recovered))
		if recovered > base*3/2 {
			t.Errorf("KNN P50 after the checkpoint = %s, want at most 1.5x the %s before the commits", recovered, base)
		}
	})

	// Scaling of the read path, derived from the two measurements above: the
	// aggregate throughput of each read-only reader count relative to the
	// serial hybrid search, and the peak of that curve. Zero lock errors
	// with a flat curve means the limit is CPU work, not WAL locking.
	if serialQPS > 0 {
		peakReaders, peakSpeedup := 0, 0.0
		for _, n := range report.Readers {
			speedup := readQPS[n] / serialQPS
			harness.Emit(t, report.Stage7, fmt.Sprintf("read%d_speedup", n), stage7Fmt(speedup, 2))
			if speedup > peakSpeedup {
				peakReaders, peakSpeedup = n, speedup
			}
		}
		harness.Emit(t, report.Stage7, "read_throughput_peak_readers", peakReaders)
		harness.Emit(t, report.Stage7, "read_throughput_peak_speedup", stage7Fmt(peakSpeedup, 2))
	}

	// Every case must pass for status=pass; the status is computed from the
	// case results, never hard-coded.
	status := report.StatusPass
	if s.total != s.passed {
		status = report.StatusFail
	}
	harness.EmitValue(t, report.Stage7, report.MMode, harness.Mode())
	harness.Emit(t, report.Stage7, "cases_total", s.total)
	harness.Emit(t, report.Stage7, "cases_passed", s.passed)
	harness.EmitValue(t, report.Stage7, report.MStatus, status)
}

// ----------------------------------------------------------- benchmarks ----

// stage7OpenBenchmark builds the performance dataset in a temp database for
// a benchmark and checkpoints the bulk load, so the timing runs on the
// settled database. It emits no metric.
func stage7OpenBenchmark(b *testing.B) (*harness.DB, context.Context) {
	b.Helper()
	ctx := context.Background()
	db := harness.Open(b, stage7Options())
	stage7Build(b, ctx, db)
	if _, _, _, err := stage7Checkpoint(ctx, db, "TRUNCATE"); err != nil {
		b.Fatalf("checkpoint after the build: %v", err)
	}
	return db, ctx
}

// BenchmarkStage7Hop times the anchored 1/2/3/5-hop traversals. It emits no
// POCMETRIC lines — plain `go test -bench` output only.
func BenchmarkStage7Hop(b *testing.B) {
	db, ctx := stage7OpenBenchmark(b)
	params := map[string]any{"anchor": stage7Anchor}
	for _, h := range report.Hops {
		q := stage7MustCompile(b, stage7HopCypher(h), params, db.Opts.Schema())
		want := stage7ExpectedHopRows(h)
		b.Run(fmt.Sprintf("H%d", h), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				n, err := stage7RunHop(ctx, db, q)
				if err != nil {
					b.Fatal(err)
				}
				if n != want {
					b.Fatalf("hop %d returned %d rows, want %d", h, n, want)
				}
			}
		})
	}
}

// BenchmarkStage7Filter times the tier filter through json_extract and
// through the promoted column. It emits no POCMETRIC lines.
func BenchmarkStage7Filter(b *testing.B) {
	db, ctx := stage7OpenBenchmark(b)
	const cypher = "MATCH (c:Chunk) WHERE c.tier = 'gold' RETURN c.id"
	jsonQ, err := cyphersql.Compile(cypher)
	if err != nil {
		b.Fatalf("compile json variant: %v", err)
	}
	promQ, err := cyphersql.CompileWithSchema(cypher, db.Opts.Schema())
	if err != nil {
		b.Fatalf("compile promoted variant: %v", err)
	}
	want := len(stage7GoldIDs())
	for _, v := range []struct {
		name string
		q    *cyphersql.CompiledQuery
	}{{"JSON", jsonQ}, {"Promoted", promQ}} {
		b.Run(v.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ids, err := stage7StringIDs(ctx, db, v.q.SQL)
				if err != nil {
					b.Fatal(err)
				}
				if len(ids) != want {
					b.Fatalf("filter returned %d rows, want %d", len(ids), want)
				}
			}
		})
	}
}

// BenchmarkStage7HybridSearch times the end-to-end hybrid search over the
// stage 7 corpus. It emits no POCMETRIC lines.
func BenchmarkStage7HybridSearch(b *testing.B) {
	db, ctx := stage7OpenBenchmark(b)
	vectors := stage7SearchVectors(stage7QuerySeed, 16, db.Opts.VectorDim)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hits, rep, err := store.Search(ctx, db, store.Request{Query: stage7Query, Vector: vectors[i%len(vectors)]},
			store.Options{TopK: stage7TopK})
		if err != nil {
			b.Fatal(err)
		}
		if len(hits) == 0 || rep.FTSHits == 0 || rep.VectorHits == 0 {
			b.Fatalf("hybrid search returned %d hits (fts %d, vector %d), want non-empty routes", len(hits), rep.FTSHits, rep.VectorHits)
		}
	}
}
