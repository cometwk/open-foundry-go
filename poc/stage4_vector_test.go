package poc

// Stage 4 of the PoC validation suite (requirements R3, R8, AE2): brute-force
// sqlite-vec KNN over deterministic clustered synthetic vectors in one SQLite
// file, at smoke scale (1,000 x 1024) by default and at full scale
// (POC_FULL=1: 100,000 x 1024, the GraphRAG target size). Measured against an
// exact brute-force Go ground truth:
//
//	write    - batches of 2,000 rows in BEGIN IMMEDIATE transactions through a
//	           prepared statement, PRAGMA synchronous=NORMAL, a fixed vec0
//	           chunk_size=4096, PRAGMA cache_size=-65536, and a
//	           PRAGMA wal_checkpoint(TRUNCATE) every 5 batches;
//	recall   - Recall@10 = |approx ∩ exact| / 10 averaged over a fixed query
//	           set, with a deterministic tie tolerance so float noise at the
//	           10th/11th boundary can never fail the comparison;
//	latency  - cold P50/P95/P99 (first queries after close + reopen) and hot
//	           P50/P95/P99 (5 discarded warm-ups, then timed samples);
//	memory   - MemStats heap + process RSS at three checkpoints: build peak
//	           (sampled through generation / ground truth / bulk load), the
//	           baseline after explicitly releasing the flat corpus and
//	           running GC, and the query peak.
//
// Every assertion below encodes behavior first observed with scratch probes
// against the pinned library versions (characterization-first). Where the
// observed behavior differs from what the plan assumed, the comment states the
// evidence:
//
//   - vec0's cosine distance equals 1 - dot for unit vectors to float32
//     precision: the scratch probe measured |distance - (1-dot)| <= 1.1e-07
//     over the top-10 rows of a 100k-row table, so the tie tolerance (1e-6
//     relative) sits an order of magnitude above the noise floor and the
//     ground truth is a plain dot product without any sqrt.
//   - A dimension mismatch is a hard error in BOTH directions, never a silent
//     truncation. Observed texts through database/sql:
//     insert: "SQL logic error: Dimension mismatch for inserted vector for
//     the \"embedding\" column. Expected 1024 dimensions but received 1023.
//     (1)" (the same fragment with "received 2048" for an oversized vector);
//     query: "SQL logic error: Dimension mismatch for query vector for the
//     \"embedding\" column. Expected 1024 dimensions but received 1023. (1)";
//     update: "SQL logic error: Dimension mismatch for new updated vector for
//     the \"embedding\" column. Expected 1024 dimensions but received 1023. (1)"
//   - A second INSERT on an existing rowid fails with "SQL logic error:
//     UNIQUE constraint failed on chunk_vectors primary key (1)" — and vec0
//     silently IGNORES the OR REPLACE clause: INSERT OR REPLACE produces the
//     identical UNIQUE error and the original vector is still stored (proved
//     by KNN readback in stage4ProbeErrorPaths). Upsert is therefore not
//     available on vec0; callers must DELETE + INSERT.
//   - UPDATE of a missing rowid is a silent no-op (no error, RowsAffected 0),
//     same for DELETE — callers must check RowsAffected to notice a lost
//     update. UPDATE of an existing rowid with a wrong-dimension vector does
//     error (see above), and UPDATE/DELETE are visible to the very next KNN
//     query (TestStage4VectorUpdateDelete).
//   - gosqlite's own pitfalls note says KNN inside a transaction is not
//     supported. On this pin that is false: a KNN query runs inside DEFERRED,
//     IMMEDIATE and EXCLUSIVE transactions, and inside a write transaction it
//     observes rows inserted but not yet committed by that transaction, which
//     vanish again on rollback (TestStage4VectorKNNInsideTransaction). The
//     measurement pipeline still runs every KNN on the pool outside any
//     transaction, which is the shape a concurrent reader would use.
//   - Bulk-load speed at 100k x 1024 measured 16-18s (about 5,600-6,300 vec/s)
//     across the probe and the full-tier runs, and a KNN query costs roughly
//     190ms P50 at 100k rows (vec0 brute-forces a full scan of the ~400MB
//     float32 store regardless of chunk_size); the smoke tier measures ~4ms
//     per query at 1k rows. Database size: ~403MB at 100k, ~16MB at 1k — vec0
//     preallocates one full chunk file per chunk of 4096 vectors, so the smoke
//     database pays the full 16MB chunk granularity.
//   - Near-ties at the exact 10th/11th boundary are rare with this corpus:
//     0 of 100 probed queries at both 1k and 100k rows landed within the
//     1e-6 tolerance, but the tolerance is still implemented because 1024-dim
//     float32 scores only guarantee distinctness down to ~1e-7.

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite "gosqlite.org"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
)

// Fixed stage 4 fingerprint: seed, corpus shape and query-set size are part of
// the metric set, so a rerun with the same seed reproduces every number.
const (
	// stage4Seed drives the corpus (cluster centers and rows).
	stage4Seed = uint64(20261214)
	// stage4QuerySeed drives the fixed query set from its own PCG stream, so
	// the benchmark can generate the identical queries without also
	// generating the 100k-row corpus that occupies the stream in between.
	// Probed with this exact pair: nearest exact scores land near dot 0.89
	// (intra-cluster) with a ~0 cross-cluster floor, 0/100 near-ties.
	stage4QuerySeed = stage4Seed + 1

	stage4Dim = 1024 // 1024-dim embeddings, the GraphRAG target
	// stage4NoiseSigma scales the per-row noise around the cluster center:
	// row = normalize(center + sigma * randomUnitVector). sigma 0.35 puts
	// intra-cluster cosine similarity at ~1/(1+sigma^2) = 0.89 (probed:
	// nearest-neighbor distances ~0.10-0.14) against a ~0 cross-cluster
	// floor, so the exact top-10 is well separated.
	stage4NoiseSigma = 0.35

	stage4BatchSize       = 2000  // plan-fixed batch per BEGIN IMMEDIATE transaction
	stage4CheckpointEvery = 5     // PRAGMA wal_checkpoint(TRUNCATE) every 5 batches
	stage4CacheKiB        = 65536 // PRAGMA cache_size = -65536 (64 MiB per connection)
	stage4ChunkSize       = 4096  // vec0 chunk_size, fixed and reported in the metrics

	// Synthetic rows live at rowid >= stage4RowidBase so the fixture rows
	// written by harness.LoadFixture (rowid = search_id 1..6) can coexist in
	// the same vec0 table — the plan's integration scenario — without
	// colliding. stage4ProbeRowid is scratch space for the update/delete
	// probe; its rows are removed again so the persisted database stays the
	// exact corpus the G5 benchmark reuses.
	stage4RowidBase  = int64(1_000_000)
	stage4ProbeRowid = int64(2_000_000)

	stage4ColdQueries   = 3 // first queries after close + reopen (plan: 1-3)
	stage4WarmupDiscard = 5 // hot-phase warm-ups discarded before timing

	stage4K = 10 // Recall@10

	// stage4TieRelTol is the deterministic tie tolerance in score space: two
	// exact scores within 1e-6 (relative, floored at 1.0) are the same
	// neighbor for Recall@10 purposes. Probed float32 noise of vec0's
	// distance is <= 1.1e-07, an order of magnitude below.
	stage4TieRelTol = 1e-6
	// stage4DistCheckTol bounds the distance check (vec0 distance vs 1-dot);
	// the probe measured max 1.1e-07 at 100k rows.
	stage4DistCheckTol = 5e-7
)

// Tier scales: smoke 1k rows / 50 queries / 16 clusters by default, full
// 100k rows / 100 queries / 64 clusters under POC_FULL=1 (KTD-7).
func stage4RowCount() int     { return harness.Scale(1000, 100000) }
func stage4QueryCount() int   { return harness.Scale(50, 100) }
func stage4ClusterCount() int { return harness.Scale(16, 64) }

// stage4Options is the connection configuration whose knobs the stage
// measures and reports: synchronous=NORMAL for load throughput (per
// connection through the DSN, probed readback synchronous=1), 64 MiB page
// cache per pooled connection, and a fixed vec0 chunk_size of 4096.
func stage4Options() harness.Options {
	o := harness.DefaultOptions()
	o.Synchronous = sqlite.SynchronousNormal
	o.CacheSizeKiB = stage4CacheKiB
	o.VectorChunkSize = stage4ChunkSize
	return o
}

// ---------------------------------------------------------------- corpus ----

// stage4NoiseInto fills dst with a Gaussian unit vector drawn from rnd. It
// consumes exactly the stream harness.UnitVector consumes, without allocating:
// every row reuses one buffer, so generation leaves no per-row garbage and
// the build-peak memory sample reflects the working set.
func stage4NoiseInto(dst []float32, rnd *rand.Rand) {
	for i := range dst {
		dst[i] = float32(rnd.NormFloat64())
	}
	harness.Normalize(dst)
}

// stage4GenerateCorpus fills a flat rows*1024 buffer with normalized
// clustered synthetic vectors drawn from the PCG stream seeded with seed:
// cluster centers first, then every row as normalize(center + sigma * u)
// where u is a fresh Gaussian unit vector. The draw order is fixed, so the
// same seed yields the identical flat buffer on every run.
func stage4GenerateCorpus(seed uint64, rows, clusters int) []float32 {
	rnd := harness.NewRand(seed)
	centers := make([][]float32, clusters)
	for c := range centers {
		centers[c] = harness.UnitVector(rnd, stage4Dim)
	}
	corpus := make([]float32, rows*stage4Dim)
	noise := make([]float32, stage4Dim)
	for i := 0; i < rows; i++ {
		stage4DrawVector(rnd, centers, noise, corpus[i*stage4Dim:(i+1)*stage4Dim])
	}
	return corpus
}

// stage4GenerateQueries builds the fixed query set from the PCG stream
// seeded with seed, with the same clustered recipe as the corpus.
func stage4GenerateQueries(seed uint64, count, clusters int) [][]float32 {
	rnd := harness.NewRand(seed)
	centers := make([][]float32, clusters)
	for c := range centers {
		centers[c] = harness.UnitVector(rnd, stage4Dim)
	}
	out := make([][]float32, count)
	noise := make([]float32, stage4Dim)
	for i := range out {
		v := make([]float32, stage4Dim)
		stage4DrawVector(rnd, centers, noise, v)
		out[i] = v
	}
	return out
}

// stage4DrawVector draws one clustered vector into dst from rnd's stream:
// cluster pick, Gaussian unit noise, center + sigma*noise, normalized. The
// corpus and the query set share the recipe; the RNG call order (IntN, then
// the noise draw) is part of the fixed-seed contract.
func stage4DrawVector(rnd *rand.Rand, centers [][]float32, noise, dst []float32) {
	c := rnd.IntN(len(centers))
	stage4NoiseInto(noise, rnd)
	for d := range dst {
		dst[d] = centers[c][d] + float32(stage4NoiseSigma)*noise[d]
	}
	harness.Normalize(dst)
}

// stage4Vec returns row i of the flat corpus buffer as a slice view.
func stage4Vec(corpus []float32, i int) []float32 {
	return corpus[i*stage4Dim : (i+1)*stage4Dim]
}

// stage4Dot is the exact cosine similarity of two unit vectors (plain dot
// product, no sqrt — the ground-truth reduction the plan calls for).
// float64 accumulation in a fixed order keeps the ground truth reproducible.
func stage4Dot(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// ----------------------------------------------------------- ground truth ----

// stage4GT is the exact brute-force top-10 of one query.
type stage4GT struct {
	Top10    []int64 // rowids, exact score descending (ties: rowid ascending)
	S10, S11 float64 // exact scores of the 10th and 11th neighbors
	Tied     bool    // S10 and S11 within the tie tolerance
}

func (g stage4GT) equal(o stage4GT) bool {
	return slices.Equal(g.Top10, o.Top10) && g.S10 == o.S10 && g.S11 == o.S11
}

func stage4TieTol(at float64) float64 {
	return stage4TieRelTol * math.Max(1, math.Abs(at))
}

// stage4Candidate is one (rowid, exact score) pair of a ground-truth merge.
type stage4Candidate struct {
	id    int64
	score float64
}

// stage4ExactGroundTruth brute-forces the top-10 of every query against the
// flat corpus in parallel (100 queries x 100k rows x 1024 dims is ~10 GFLOP).
// Each worker scans a contiguous row range and keeps a small per-query
// candidate buffer; the deterministic merge sorts by (score desc, rowid asc),
// so equal scores resolve by rowid and the result is reproducible
// bit-for-bit across runs.
func stage4ExactGroundTruth(queries [][]float32, corpus []float32, rows int) ([]stage4GT, int) {
	const keep = stage4K + 2 // a couple of extra candidates feed the S11 score
	workers := runtime.GOMAXPROCS(0)
	partials := make([][]stage4Candidate, workers)
	for w := range partials {
		// Pre-fill with -inf so a worker with fewer than keep rows (never
		// the case at either tier, but cheap to make safe) cannot win.
		buf := make([]stage4Candidate, len(queries)*keep)
		for i := range buf {
			buf[i].score = math.Inf(-1)
		}
		partials[w] = buf
	}
	perWorker := (rows + workers - 1) / workers
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			start, end := w*perWorker, min(w*perWorker+perWorker, rows)
			if start >= end {
				return
			}
			buf := partials[w]
			for qi, q := range queries {
				base := qi * keep
				// worst indexes the first minimum of the filled prefix; the
				// first-minimum rule keeps replacement deterministic under
				// exact score ties.
				worst, count := 0, 0
				for r := start; r < end; r++ {
					s := stage4Dot(q, stage4Vec(corpus, r))
					if count < keep {
						buf[base+count] = stage4Candidate{stage4RowidBase + int64(r), s}
						if count == 0 || s < buf[base+worst].score {
							worst = count
						}
						count++
					} else if s > buf[base+worst].score {
						buf[base+worst] = stage4Candidate{stage4RowidBase + int64(r), s}
						worst = 0
						for i := 1; i < keep; i++ {
							if buf[base+i].score < buf[base+worst].score {
								worst = i
							}
						}
					}
				}
			}
		}(w)
	}
	wg.Wait()

	out := make([]stage4GT, len(queries))
	merged := make([]stage4Candidate, 0, workers*keep)
	for qi := range queries {
		merged = merged[:0]
		for w := range partials {
			merged = append(merged, partials[w][qi*keep:(qi+1)*keep]...)
		}
		sort.Slice(merged, func(i, j int) bool {
			if merged[i].score != merged[j].score {
				return merged[i].score > merged[j].score
			}
			return merged[i].id < merged[j].id
		})
		gt := stage4GT{Top10: make([]int64, stage4K)}
		for k := 0; k < stage4K; k++ {
			gt.Top10[k] = merged[k].id
		}
		gt.S10, gt.S11 = merged[stage4K-1].score, merged[stage4K].score
		gt.Tied = math.Abs(gt.S10-gt.S11) <= stage4TieTol(gt.S10)
		out[qi] = gt
	}
	return out, workers
}

// stage4RecallOne computes Recall@10 of one approximate result against the
// exact ground truth with the deterministic tie tolerance: a returned rowid
// counts as a hit when it is in the exact top-10 OR its vec0 distance sits
// within the tolerance of the 10th exact score's distance (1 - S10), so a
// float-noise swap of the 10th and 11th candidates never fails the metric.
func stage4RecallOne(gt stage4GT, ids []int64, dists []float64) float64 {
	d10 := 1 - gt.S10
	tol := stage4TieTol(d10)
	hits := 0
	for i, id := range ids {
		if slices.Contains(gt.Top10, id) || (i < len(dists) && dists[i] <= d10+tol) {
			hits++
		}
	}
	return float64(hits) / float64(stage4K)
}

// -------------------------------------------------------------- plumbing ----

// stage4KNN runs one KNN query on the pool (never inside a transaction — the
// plan's convention for vec0) and returns the k rowids and their vec0 cosine
// distances, nearest first.
func stage4KNN(tb testing.TB, ctx context.Context, q harness.DBTX, query []float32, k int) ([]int64, []float64) {
	tb.Helper()
	rows, err := q.QueryContext(ctx,
		"SELECT rowid, distance FROM "+harness.VectorsTable+
			" WHERE "+harness.VectorColumn+" MATCH vec_f32(?) ORDER BY distance LIMIT ?",
		harness.EncodeVector(query), k)
	if err != nil {
		tb.Fatalf("stage4 KNN: %v", err)
	}
	defer rows.Close()
	var ids []int64
	var dists []float64
	for rows.Next() {
		var id int64
		var d float64
		if err := rows.Scan(&id, &d); err != nil {
			tb.Fatalf("stage4 KNN scan: %v", err)
		}
		ids = append(ids, id)
		dists = append(dists, d)
	}
	if err := rows.Err(); err != nil {
		tb.Fatalf("stage4 KNN iterate: %v", err)
	}
	return ids, dists
}

// stage4MemPeak keeps the maximum heap and RSS seen across samples. The
// heap number comes from an in-process ReadMemStats and is safe to sample
// inside timed sections; RSS on darwin shells out to ps, so it is folded at
// natural phase boundaries outside the timed windows.
type stage4MemPeak struct {
	heap, rss uint64
}

// sampleHeap folds the in-process heap number into the peak.
func (p *stage4MemPeak) sampleHeap() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	p.heap = max(p.heap, ms.HeapAlloc)
}

// sampleRSS folds the process RSS into the peak; on darwin it forks ps.
func (p *stage4MemPeak) sampleRSS() {
	p.rss = max(p.rss, harness.SampleMem().RSS)
}

// sample folds both numbers at a phase boundary outside any timed window.
func (p *stage4MemPeak) sample() {
	p.sampleHeap()
	p.sampleRSS()
}

func (p stage4MemPeak) emit(tb testing.TB, checkpoint string) {
	tb.Helper()
	harness.MemSample{HeapAlloc: p.heap, RSS: p.rss, PeakRSS: p.rss}.EmitMem(tb, report.Stage4, checkpoint)
}

// stage4BulkLoad writes rows*1024 floats starting at rowid base in
// stage4BatchSize-row BEGIN IMMEDIATE transactions through one prepared
// statement on a pinned connection, checkpointing the WAL with TRUNCATE
// every stage4CheckpointEvery batches (probed: a plain statement Exec). It
// returns the elapsed write time and the number of checkpoints issued.
func stage4BulkLoad(tb testing.TB, ctx context.Context, db *harness.DB, corpus []float32, rows int, base int64, peak *stage4MemPeak) (time.Duration, int) {
	tb.Helper()
	start := time.Now()
	conn, err := db.Conn(ctx)
	if err != nil {
		tb.Fatalf("stage4 bulk load: pin connection: %v", err)
	}
	defer conn.Close()
	stmt, err := conn.PrepareContext(ctx,
		"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (?, vec_f32(?))")
	if err != nil {
		tb.Fatalf("stage4 bulk load: prepare: %v", err)
	}
	defer stmt.Close()
	scratch := make([]byte, 4*stage4Dim)
	checkpoints := 0
	for i := 0; i < rows; i += stage4BatchSize {
		end := min(i+stage4BatchSize, rows)
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			tb.Fatalf("stage4 bulk load: begin batch at %d: %v", i, err)
		}
		for j := i; j < end; j++ {
			if _, err := stmt.ExecContext(ctx, base+int64(j), harness.EncodeVectorInto(scratch, stage4Vec(corpus, j))); err != nil {
				tb.Fatalf("stage4 bulk load: insert rowid %d: %v", base+int64(j), err)
			}
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			tb.Fatalf("stage4 bulk load: commit batch at %d: %v", i, err)
		}
		if (i/stage4BatchSize)%stage4CheckpointEvery == stage4CheckpointEvery-1 || end == rows {
			if _, err := conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
				tb.Fatalf("stage4 bulk load: wal_checkpoint(TRUNCATE): %v", err)
			}
			checkpoints++
			// RSS comes from ps on darwin: fold it at the checkpoint
			// boundaries, never inside every batch.
			peak.sampleRSS()
		}
		peak.sampleHeap()
	}
	return time.Since(start), checkpoints
}

// stage4DBSizeMB stats the main database file (after the final TRUNCATE
// checkpoint the WAL is empty, so the main file is the persisted size).
func stage4DBSizeMB(tb testing.TB, path string) float64 {
	tb.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		tb.Fatalf("stage4: stat %s: %v", path, err)
	}
	return float64(fi.Size()) / (1 << 20)
}

// ---------------------------------------------------------- error probing ----

// stage4ProbeErrorPaths asserts the vec0 error surface on a scratch database:
// dimension mismatches error in every direction (never silent truncation), a
// duplicate-rowid INSERT fails, INSERT OR REPLACE fails identically because
// vec0 ignores the OR REPLACE clause (proved by KNN readback of the original
// vector), and UPDATE/DELETE of a missing rowid are silent no-ops reporting
// RowsAffected 0. All texts are probed observations, quoted in the file
// header. Returns pass/fail so the heavy run can report error_paths_status.
func stage4ProbeErrorPaths(tb testing.TB, ctx context.Context, db *harness.DB) string {
	tb.Helper()
	status := report.StatusPass
	fail := func(format string, args ...any) {
		tb.Errorf(format, args...)
		status = report.StatusFail
	}
	rnd := harness.NewRand(stage4Seed + 100)
	original, replacement := harness.UnitVector(rnd, stage4Dim), harness.UnitVector(rnd, stage4Dim)

	// baseline row
	if _, err := db.ExecContext(ctx,
		"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (1, vec_f32(?))",
		harness.EncodeVector(original)); err != nil {
		fail("seed insert rowid 1: %v", err)
		return status
	}

	// duplicate rowid, plain INSERT
	_, err := db.ExecContext(ctx,
		"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (1, vec_f32(?))",
		harness.EncodeVector(replacement))
	if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed on "+harness.VectorsTable+" primary key") {
		fail("duplicate-rowid INSERT: err = %v, want UNIQUE constraint on %s primary key", err, harness.VectorsTable)
	} else {
		tb.Logf("duplicate-rowid INSERT error: %v", err)
	}

	// OR REPLACE is ignored by vec0: same UNIQUE error, original vector intact
	_, err = db.ExecContext(ctx,
		"INSERT OR REPLACE INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (1, vec_f32(?))",
		harness.EncodeVector(replacement))
	if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed on "+harness.VectorsTable+" primary key") {
		fail("INSERT OR REPLACE on existing rowid: err = %v, want the same UNIQUE constraint error (vec0 ignores OR REPLACE)", err)
	}
	if ids, dists := stage4KNN(tb, ctx, db, original, 1); len(ids) != 1 || ids[0] != 1 || dists[0] > 1e-4 {
		fail("after failed OR REPLACE, KNN with the original vector = %v %v, want rowid 1 at distance ~0 (original intact)", ids, dists)
	}
	if ids, dists := stage4KNN(tb, ctx, db, replacement, 1); len(ids) != 1 || ids[0] != 1 || dists[0] < 0.5 {
		fail("after failed OR REPLACE, KNN with the replacement vector = %v %v, want rowid 1 far away (replacement was NOT stored)", ids, dists)
	}

	// dimension mismatch on insert, short and long
	for _, size := range []int{stage4Dim - 1, 2 * stage4Dim} {
		_, err := db.ExecContext(ctx,
			"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (9, vec_f32(?))",
			harness.EncodeVector(make([]float32, size)))
		if err == nil || !strings.Contains(err.Error(), "Dimension mismatch for inserted vector") ||
			!strings.Contains(err.Error(), fmt.Sprintf("received %d", size)) {
			fail("insert %d-dim vector: err = %v, want dimension mismatch naming %d received dims", size, err, size)
		} else {
			tb.Logf("insert %d-dim error: %v", size, err)
		}
	}

	// dimension mismatch on update of an existing rowid
	_, err = db.ExecContext(ctx,
		"UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+" = vec_f32(?) WHERE rowid = 1",
		harness.EncodeVector(make([]float32, stage4Dim-1)))
	if err == nil || !strings.Contains(err.Error(), "Dimension mismatch for new updated vector") {
		fail("UPDATE rowid 1 to %d dims: err = %v, want new-updated-vector dimension mismatch", stage4Dim-1, err)
	}

	// dimension mismatch on query
	_, err = db.QueryContext(ctx,
		"SELECT rowid FROM "+harness.VectorsTable+" WHERE "+harness.VectorColumn+
			" MATCH vec_f32(?) ORDER BY distance LIMIT 1",
		harness.EncodeVector(make([]float32, stage4Dim-1)))
	if err == nil || !strings.Contains(err.Error(), "Dimension mismatch for query vector") {
		fail("query with %d-dim vector: err = %v, want query-vector dimension mismatch", stage4Dim-1, err)
	} else {
		tb.Logf("query %d-dim error: %v", stage4Dim-1, err)
	}

	// missing rowid: silent no-ops — the caller must check RowsAffected
	res, err := db.ExecContext(ctx,
		"UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+" = vec_f32(?) WHERE rowid = 987654",
		harness.EncodeVector(original))
	if err != nil {
		fail("UPDATE missing rowid: %v, want silent no-op", err)
	} else if n, _ := res.RowsAffected(); n != 0 {
		fail("UPDATE missing rowid: RowsAffected = %d, want 0", n)
	}
	res, err = db.ExecContext(ctx, "DELETE FROM "+harness.VectorsTable+" WHERE rowid = 987654")
	if err != nil {
		fail("DELETE missing rowid: %v, want silent no-op", err)
	} else if n, _ := res.RowsAffected(); n != 0 {
		fail("DELETE missing rowid: RowsAffected = %d, want 0", n)
	}

	// LIMIT larger than the table just returns the rows that exist
	if ids, _ := stage4KNN(tb, ctx, db, original, 100); len(ids) != 1 {
		fail("KNN k=100 over a 1-row table returned %d rows, want 1", len(ids))
	}
	return status
}

// --------------------------------------------------------- heavy pipeline ----

// stage4Run accumulates everything the heavy test measures, so the stage 4
// metric set is computed from what actually happened and emitted exactly
// once at the end.
type stage4Run struct {
	rows, queries, clusters int

	datasetCorpus  []float32   // released before the query phase
	datasetQueries [][]float32 // kept: the query phase runs them
	gt             []stage4GT
	gtWorkers      int

	gtSeconds    float64
	writeSeconds float64
	checkpoints  int
	dbSizeMB     float64
	distCheckMax float64
	tieQueries   int
	buildPeak    stage4MemPeak
	baseline     harness.MemSample
	queryPeak    stage4MemPeak
	preReopenIDs []int64 // first queries' KNN before the reopen, for the integration comparison
	recallCold   float64
	recallHot    float64
	coldSamples  []time.Duration
	hotSamples   []time.Duration

	repeatability, updateDelete, errorPaths string
	failedCases                             bool
}

func (r *stage4Run) sub(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	if !t.Run(name, fn) {
		r.failedCases = true
	}
}

// TestStage4VectorRecallLatencyMemory is the R8/AE2 stage 4 entry. Running it
// via -run TestStage4VectorRecallLatencyMemory exercises the whole stage
// standalone: it generates its own corpus, computes the exact ground truth,
// bulk-loads one SQLite file, closes and reopens it, measures cold/hot
// Recall@10 and latency, samples memory at the three checkpoints, and emits
// the complete stage 4 metric set exactly once.
func TestStage4VectorRecallLatencyMemory(t *testing.T) {
	ctx := context.Background()
	r := &stage4Run{
		rows:          stage4RowCount(),
		queries:       stage4QueryCount(),
		clusters:      stage4ClusterCount(),
		repeatability: report.StatusPass,
		updateDelete:  report.StatusPass,
		errorPaths:    report.StatusPass,
	}

	// POC_VECTOR_DB (full tier only): build at that path so the G5
	// BenchmarkStage4VectorKNN can reuse the finished database. A stale file
	// (plus WAL sidecars) is removed first so the metrics always reflect a
	// real build; the finished database is left in place, cleanly closed.
	opts := stage4Options()
	var db *harness.DB
	persisted := "none"
	pathTier := "temp"
	if harness.Full() {
		if p := os.Getenv(harness.EnvVectorDB); p != "" {
			for _, suffix := range []string{"", "-wal", "-shm"} {
				_ = os.Remove(p + suffix)
			}
			db = harness.OpenAt(t, ctx, p, opts)
			persisted, pathTier = p, "persisted"
		}
	}
	if db == nil {
		db = harness.Open(t, opts)
	}

	harness.EmitEnv(ctx, t, db)

	// ---- Phase 1: corpus, exact ground truth, same-seed repeatability ------

	r.sub(t, "corpus_ground_truth_repeatability", func(t *testing.T) {
		r.datasetCorpus = stage4GenerateCorpus(stage4Seed, r.rows, r.clusters)
		r.datasetQueries = stage4GenerateQueries(stage4QuerySeed, r.queries, r.clusters)
		r.buildPeak.sample()
		gtStart := time.Now()
		r.gt, r.gtWorkers = stage4ExactGroundTruth(r.datasetQueries, r.datasetCorpus, r.rows)
		r.gtSeconds = time.Since(gtStart).Seconds()
		r.buildPeak.sample()
		for _, g := range r.gt {
			if g.Tied {
				r.tieQueries++
			}
		}
		if len(r.gt) != r.queries {
			t.Fatalf("ground truth covers %d queries, want %d", len(r.gt), r.queries)
		}

		// Same seed => identical corpus and ground truth: regenerate the
		// corpus from stage4Seed and compare the flat buffer and every
		// top-10 list (and their boundary scores) exactly. Peak memory
		// doubles for a moment — the comparison is the evidence.
		corpus2 := stage4GenerateCorpus(stage4Seed, r.rows, r.clusters)
		same := slices.Equal(r.datasetCorpus, corpus2)
		gt2, _ := stage4ExactGroundTruth(r.datasetQueries, corpus2, r.rows)
		for i := range r.gt {
			if !r.gt[i].equal(gt2[i]) {
				same = false
				t.Logf("query %d ground truth differs on regeneration: %v vs %v", i, r.gt[i].Top10, gt2[i].Top10)
				break
			}
		}
		corpus2 = nil // reclaim the second buffer before the bulk load
		runtime.GC()
		if !same {
			r.repeatability = report.StatusFail
			t.Errorf("same-seed regeneration diverged: corpus or ground truth is not deterministic")
		}
	})

	// ---- Phase 2: fixture coexistence + bulk load + distance check ---------

	r.sub(t, "bulk_load", func(t *testing.T) {
		// The integration scenario: nodes/edges/search_mapping/FTS rows (the
		// Document -> Chunk -> Topic fixture, whose 6 chunk search rows own
		// vec0 rowids 1..6) share the file and the vec0 table with the
		// synthetic corpus at rowids >= stage4RowidBase.
		if err := harness.LoadFixture(ctx, db, harness.Fixture()); err != nil {
			t.Fatalf("load fixture alongside the vector corpus: %v", err)
		}
		elapsed, checkpoints := stage4BulkLoad(t, ctx, db, r.datasetCorpus, r.rows, stage4RowidBase, &r.buildPeak)
		r.writeSeconds, r.checkpoints = elapsed.Seconds(), checkpoints

		var rowCount int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.VectorsTable).Scan(&rowCount); err != nil {
			t.Fatalf("count %s rows: %v", harness.VectorsTable, err)
		}
		if want := r.rows + len(harness.Fixture().Chunks()); rowCount != want {
			t.Fatalf("%s holds %d rows after load, want %d (corpus + fixture chunks)", harness.VectorsTable, rowCount, want)
		}

		// The load-time pragmas must actually be in force on pool
		// connections (probed readbacks: synchronous=1, cache_size=-65536).
		var synchronous, cache int
		if err := db.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatalf("read PRAGMA synchronous: %v", err)
		}
		if err := db.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cache); err != nil {
			t.Fatalf("read PRAGMA cache_size: %v", err)
		}
		if synchronous != 1 {
			t.Errorf("PRAGMA synchronous readback = %d, want 1 (NORMAL)", synchronous)
		}
		if cache != -stage4CacheKiB {
			t.Errorf("PRAGMA cache_size readback = %d, want %d", cache, -stage4CacheKiB)
		}

		// Distance check: vec0's cosine distance must equal 1 - dot against
		// the Go-side vector for the top-10 rows of query 0 (probed max
		// delta 1.1e-07); this is what licenses the distance-space tie
		// tolerance after the corpus itself is released.
		ids, dists := stage4KNN(t, ctx, db, r.datasetQueries[0], stage4K)
		for i, id := range ids {
			if id < stage4RowidBase || int(id-stage4RowidBase) >= r.rows {
				t.Fatalf("KNN returned out-of-corpus rowid %d (fixture rows must not outrank the corpus top-10)", id)
			}
			delta := math.Abs(dists[i] - (1 - stage4Dot(r.datasetQueries[0], stage4Vec(r.datasetCorpus, int(id-stage4RowidBase)))))
			r.distCheckMax = max(r.distCheckMax, delta)
		}
		if r.distCheckMax > stage4DistCheckTol {
			t.Errorf("vec0 distance deviates from 1-dot by up to %.3e, want <= %.0e", r.distCheckMax, stage4DistCheckTol)
		}

		// The bulk load ends with a TRUNCATE checkpoint, so the main file is
		// the full persisted size (the WAL is empty).
		r.dbSizeMB = stage4DBSizeMB(t, db.Path)

		// Integration baseline: remember the pre-reopen KNN of the first
		// cold queries; the reopen must reproduce the same neighborhoods.
		for i := 0; i < stage4ColdQueries; i++ {
			ids, _ := stage4KNN(t, ctx, db, r.datasetQueries[i], stage4K)
			r.preReopenIDs = append(r.preReopenIDs, ids...)
		}
	})

	// ---- Phase 3: release the corpus, GC, memory baseline ------------------

	r.sub(t, "release_corpus_baseline", func(t *testing.T) {
		// Explicitly drop the flat corpus (the ~410MB buffer at full scale)
		// now that the ground truth and the write are done, and scavenge the
		// released spans back to the OS so the baseline RSS reflects the
		// drop, not stale pages.
		r.datasetCorpus = nil
		runtime.GC()
		debug.FreeOSMemory()
		r.baseline = harness.SampleMem()
	})

	// ---- Phase 4: close + reopen, cold queries -----------------------------

	r.sub(t, "cold_queries", func(t *testing.T) {
		// Reopen keeps the test that opened the database (Open or OpenAt) as
		// the owner of the new handle, so it stays open through the hot-query
		// and update/delete phases even though it is reopened in this subtest.
		db = db.Reopen(t)
		sum := 0.0
		for i := 0; i < stage4ColdQueries; i++ {
			start := time.Now()
			ids, dists := stage4KNN(t, ctx, db, r.datasetQueries[i], stage4K)
			r.coldSamples = append(r.coldSamples, time.Since(start))
			if len(ids) != stage4K {
				t.Fatalf("cold query %d returned %d rows, want %d", i, len(ids), stage4K)
			}
			// The integration scenario: after the close/reopen the same
			// queries must return the same neighborhoods as before.
			if !slices.Equal(ids, r.preReopenIDs[i*stage4K:(i+1)*stage4K]) {
				t.Errorf("cold query %d after reopen = %v, want the pre-reopen result %v",
					i, ids, r.preReopenIDs[i*stage4K:(i+1)*stage4K])
			}
			sum += stage4RecallOne(r.gt[i], ids, dists)
			r.queryPeak.sample()
		}
		r.recallCold = sum / float64(stage4ColdQueries)
	})

	// ---- Phase 5: warm-up + hot queries ------------------------------------

	r.sub(t, "hot_queries", func(t *testing.T) {
		for i := 0; i < stage4WarmupDiscard; i++ {
			stage4KNN(t, ctx, db, r.datasetQueries[stage4ColdQueries+i], stage4K)
		}
		// The plan fixes 50–100 timed samples after the warm-up. The full tier
		// has 92 queries left; the smoke set is smaller, so it cycles through
		// its queries to reach 50.
		hotCount := max(r.queries-(stage4ColdQueries+stage4WarmupDiscard), 50)
		sum := 0.0
		for i := 0; i < hotCount; i++ {
			qi := (stage4ColdQueries + stage4WarmupDiscard + i) % r.queries
			start := time.Now()
			ids, dists := stage4KNN(t, ctx, db, r.datasetQueries[qi], stage4K)
			r.hotSamples = append(r.hotSamples, time.Since(start))
			if len(ids) != stage4K {
				t.Fatalf("hot sample %d (query %d) returned %d rows, want %d", i, qi, len(ids), stage4K)
			}
			sum += stage4RecallOne(r.gt[qi], ids, dists)
			// RSS sampling shells out to ps; keep it out of the timed
			// section and only every 10th sample.
			if len(r.hotSamples)%10 == 0 {
				r.queryPeak.sample()
			}
		}
		r.recallHot = sum / float64(len(r.hotSamples))
		r.queryPeak.sample()
	})

	// ---- Phase 6: UPDATE/DELETE visible to the next KNN --------------------

	r.sub(t, "update_delete_knn", func(t *testing.T) {
		defer func() {
			if t.Failed() {
				r.updateDelete = report.StatusFail
			}
		}()
		// The probe row is scratch space outside the corpus rowid range and
		// is removed again, so the persisted database keeps exactly the
		// corpus rows the G5 benchmark reuses.
		probe := stage4ProbeRowid
		far := harness.UnitVector(harness.NewRand(stage4Seed+42), stage4Dim)
		if _, err := db.ExecContext(ctx,
			"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (?, vec_f32(?))",
			probe, harness.EncodeVector(far)); err != nil {
			t.Fatalf("insert probe row: %v", err)
		}
		// Baseline: the probe row sits at an ~orthogonal direction (distance
		// ~1 vs the ~0.1 intra-cluster neighbors) — it must not appear and
		// the exact top-10 order must hold.
		ids, _ := stage4KNN(t, ctx, db, r.datasetQueries[0], stage4K)
		if slices.Contains(ids, probe) {
			t.Fatalf("probe row visible before the UPDATE: %v", ids)
		}
		if !slices.Equal(ids, r.gt[0].Top10) {
			t.Fatalf("pre-update KNN = %v, want the exact top-10 %v", ids, r.gt[0].Top10)
		}
		// UPDATE moves the probe row onto the query vector itself: it must
		// become the strict nearest (distance ~0) and push everyone down one.
		if _, err := db.ExecContext(ctx,
			"UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+" = vec_f32(?) WHERE rowid = ?",
			harness.EncodeVector(r.datasetQueries[0]), probe); err != nil {
			t.Fatalf("update probe row: %v", err)
		}
		ids, dists := stage4KNN(t, ctx, db, r.datasetQueries[0], stage4K)
		if len(ids) != stage4K || ids[0] != probe || dists[0] > 1e-4 {
			t.Fatalf("after UPDATE, KNN[0] = (rowid %d, distance %.6f), want the moved probe at distance ~0", ids[0], dists[0])
		}
		if !slices.Equal(ids[1:], r.gt[0].Top10[:stage4K-1]) {
			t.Fatalf("after UPDATE, KNN tail = %v, want the displaced exact neighbors %v", ids[1:], r.gt[0].Top10[:stage4K-1])
		}
		// DELETE removes it: the exact corpus order must re-emerge.
		if _, err := db.ExecContext(ctx, "DELETE FROM "+harness.VectorsTable+" WHERE rowid = ?", probe); err != nil {
			t.Fatalf("delete probe row: %v", err)
		}
		ids, _ = stage4KNN(t, ctx, db, r.datasetQueries[0], stage4K)
		if !slices.Equal(ids, r.gt[0].Top10) {
			t.Fatalf("after DELETE, KNN = %v, want the exact top-10 %v again", ids, r.gt[0].Top10)
		}
		var rowCount int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.VectorsTable).Scan(&rowCount); err != nil {
			t.Fatalf("count rows after probe cleanup: %v", err)
		}
		if want := r.rows + len(harness.Fixture().Chunks()); rowCount != want {
			t.Errorf("%s holds %d rows after the probe, want %d (probe rows must be removed again)", harness.VectorsTable, rowCount, want)
		}
	})

	// ---- Phase 7: error paths on a scratch database ------------------------

	r.sub(t, "error_paths", func(t *testing.T) {
		edb := harness.Open(t, stage4Options())
		r.errorPaths = stage4ProbeErrorPaths(t, ctx, edb)
	})

	// ---- Stage 4 metrics (emitted exactly once) ----------------------------

	status := report.StatusPass
	// pass requires complete recall; a material dip is limited with a named
	// note, a real failure is fail — brute-force vec0 must be exact.
	if r.recallCold < 0.95 || r.recallHot < 0.95 {
		status = report.StatusFail
	} else if r.recallCold < 0.9999 || r.recallHot < 0.9999 {
		status = report.StatusLimited
		harness.EmitValue(t, report.Stage4, "recall_note",
			fmt.Sprintf("recall_at10_cold=%.4f recall_at10_hot=%.4f below 1.0; %d of %d queries have an exact 10th/11th tie within %.0e; "+
				"brute-force vec0 should be exact, treat the gap as a finding",
				r.recallCold, r.recallHot, r.tieQueries, r.queries, stage4TieRelTol))
	}
	if r.failedCases {
		status = report.StatusFail
	}

	harness.EmitValue(t, report.Stage4, report.MMode, harness.Mode())
	harness.Emit(t, report.Stage4, report.S4VectorsTotal, r.rows)
	harness.Emit(t, report.Stage4, report.S4Dim, stage4Dim)
	harness.Emit(t, report.Stage4, report.S4QueryCount, r.queries)
	harness.Emit(t, report.Stage4, report.S4Seed, stage4Seed)
	harness.Emit(t, report.Stage4, report.S4ChunkSize, stage4ChunkSize)
	harness.Emit(t, report.Stage4, report.S4CacheSizeKiB, stage4CacheKiB)
	harness.EmitValue(t, report.Stage4, report.S4Synchronous, string(sqlite.SynchronousNormal))
	harness.EmitValue(t, report.Stage4, report.S4GroundTruthSecs, fmtFloat(r.gtSeconds, 3))
	harness.EmitValue(t, report.Stage4, report.S4WriteSecs, fmtFloat(r.writeSeconds, 3))
	harness.EmitValue(t, report.Stage4, report.S4WriteRatePerSec, fmtFloat(float64(r.rows)/r.writeSeconds, 1))
	harness.EmitValue(t, report.Stage4, report.S4DBSizeMB, fmtFloat(r.dbSizeMB, 1))
	harness.EmitValue(t, report.Stage4, report.S4RecallAt10Cold, fmtFloat(r.recallCold, 4))
	harness.EmitValue(t, report.Stage4, report.S4RecallAt10Hot, fmtFloat(r.recallHot, 4))
	harness.Emit(t, report.Stage4, report.S4SamplesCold, len(r.coldSamples))
	harness.Emit(t, report.Stage4, report.S4SamplesHot, len(r.hotSamples))
	harness.Emit(t, report.Stage4, report.S4WarmupDiscarded, stage4WarmupDiscard)
	harness.EmitValue(t, report.Stage4, report.S4Repeatability, r.repeatability)
	harness.EmitValue(t, report.Stage4, report.S4UpdateDelete, r.updateDelete)
	harness.EmitValue(t, report.Stage4, report.S4ErrorPaths, r.errorPaths)
	harness.EmitValue(t, report.Stage4, report.S4PersistDB, persisted)
	if cold, err := harness.Percentiles(r.coldSamples); err == nil {
		cold.EmitPercentiles(t, report.Stage4, "latency", "_cold")
	}
	if hot, err := harness.Percentiles(r.hotSamples); err == nil {
		hot.EmitPercentiles(t, report.Stage4, "latency", "_hot")
	}
	r.buildPeak.emit(t, "build_peak")
	r.baseline.EmitMem(t, report.Stage4, "baseline")
	r.queryPeak.emit(t, "query_peak")
	// The kernel's high-water mark for the whole process, independent of when
	// the sampler happened to look.
	harness.Emit(t, report.Stage4, "mem_peak_rss_mb", harness.MegaBytes(harness.SampleMem().PeakRSS))

	// Extras: corpus shape, tolerance budget and observed evidence.
	harness.Emit(t, report.Stage4, "corpus_clusters", r.clusters)
	harness.EmitValue(t, report.Stage4, "cluster_noise", fmtFloat(stage4NoiseSigma, 2))
	harness.EmitValue(t, report.Stage4, "tie_tolerance", strconv.FormatFloat(stage4TieRelTol, 'g', 2, 64))
	harness.Emit(t, report.Stage4, "queries_with_ties", r.tieQueries)
	harness.EmitValue(t, report.Stage4, "knn_distance_check", fmtFloat(r.distCheckMax, 9))
	harness.EmitValue(t, report.Stage4, "db_path_tier", pathTier)
	harness.Emit(t, report.Stage4, "write_batches", (r.rows+stage4BatchSize-1)/stage4BatchSize)
	harness.Emit(t, report.Stage4, "wal_checkpoints", r.checkpoints)
	harness.Emit(t, report.Stage4, "gt_workers", r.gtWorkers)
	harness.EmitValue(t, report.Stage4, report.MStatus, status)
}

// TestStage4VectorErrorPaths pins the vec0 error surface standalone: dimension
// mismatches error on insert, update and query (never silent truncation), a
// duplicate-rowid INSERT and INSERT OR REPLACE both fail with the UNIQUE
// constraint on the vec0 primary key (OR REPLACE is ignored — the original
// vector survives, proved by KNN readback), and UPDATE/DELETE of a missing
// rowid are silent no-ops reporting RowsAffected 0.
func TestStage4VectorErrorPaths(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t, stage4Options())
	if status := stage4ProbeErrorPaths(t, ctx, db); status != report.StatusPass {
		t.Fatalf("error-path probes failed (status %s)", status)
	}
}

// TestStage4VectorKNNInsideTransaction pins a behavior that contradicts
// gosqlite's pitfalls note ("KNN inside a transaction is not supported"): on
// this pin a KNN query runs inside DEFERRED, IMMEDIATE and EXCLUSIVE
// transactions, and inside a write transaction it observes a row inserted but
// not yet committed by that same transaction (read-your-writes) which is gone
// again after the rollback. A caller can therefore verify a vector index write
// before committing its transaction.
func TestStage4VectorKNNInsideTransaction(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t, stage4Options())
	rnd := harness.NewRand(stage4Seed + 7)
	committed, pending := harness.UnitVector(rnd, stage4Dim), harness.UnitVector(rnd, stage4Dim)
	if _, err := db.ExecContext(ctx,
		"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (1, vec_f32(?))",
		harness.EncodeVector(committed)); err != nil {
		t.Fatalf("insert committed row: %v", err)
	}
	for _, tc := range []struct{ begin, name string }{
		{"BEGIN DEFERRED", "deferred_read_only"},
		{"BEGIN IMMEDIATE", "immediate_sees_uncommitted_row"},
		{"BEGIN EXCLUSIVE", "exclusive_sees_uncommitted_row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin connection: %v", err)
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, tc.begin); err != nil {
				t.Fatalf("%s: %v", tc.begin, err)
			}
			defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

			// The committed row is visible to a KNN inside every transaction kind.
			// KNN is not a filter: it returns the k nearest rows of the table,
			// so the assertions are on the first row and its distance.
			if ids, dists := stage4KNN(t, ctx, conn, committed, 5); len(ids) != 1 || ids[0] != 1 || dists[0] > 1e-4 {
				t.Fatalf("%s: KNN for the committed row = %v %v, want [1] at distance ~0", tc.begin, ids, dists)
			}
			if tc.begin == "BEGIN DEFERRED" {
				return
			}
			if _, err := conn.ExecContext(ctx,
				"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (2, vec_f32(?))",
				harness.EncodeVector(pending)); err != nil {
				t.Fatalf("%s: insert pending row: %v", tc.begin, err)
			}
			// Read-your-writes: the uncommitted row is already ranked first,
			// ahead of the committed row.
			if ids, dists := stage4KNN(t, ctx, conn, pending, 5); len(ids) != 2 || ids[0] != 2 || dists[0] > 1e-4 {
				t.Fatalf("%s: KNN for the pending row = %v %v, want [2 1] with the pending row at distance ~0", tc.begin, ids, dists)
			}
		})
	}
	// Every rollback discarded its pending row: only the committed one
	// remains, far away from the pending vector.
	if ids, dists := stage4KNN(t, ctx, db, pending, 5); len(ids) != 1 || ids[0] != 1 || dists[0] < 0.5 {
		t.Fatalf("after rollback KNN for the pending row = %v %v, want only the committed row [1] at a large distance", ids, dists)
	}
	var rows int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.VectorsTable).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("vector table holds %d rows after the rollbacks (err %v), want 1", rows, err)
	}
	harness.EmitValue(t, report.Stage4, "knn_in_transaction_status", report.StatusPass)
}

// TestStage4VectorUpdateDelete proves a moved and a deleted vector are
// reflected by the very next KNN query: UPDATE pulls a mid-ranked row to the
// front (it becomes the strict nearest of the probe), DELETE restores the
// exact pre-update order.
func TestStage4VectorUpdateDelete(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t, stage4Options())

	const rows, clusters = 256, 16
	corpus := stage4GenerateCorpus(stage4Seed+7, rows, clusters)
	queries := stage4GenerateQueries(stage4QuerySeed+7, 1, clusters)
	if err := harness.LoadFixture(ctx, db, harness.Fixture()); err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	var peak stage4MemPeak
	if _, checkpoints := stage4BulkLoad(t, ctx, db, corpus, rows, stage4RowidBase, &peak); checkpoints == 0 {
		t.Fatalf("bulk load issued no checkpoints")
	}
	gt, _ := stage4ExactGroundTruth(queries, corpus, rows)

	// Baseline KNN agrees with the exact top-3.
	ids, _ := stage4KNN(t, ctx, db, queries[0], 3)
	if !slices.Equal(ids, gt[0].Top10[:3]) {
		t.Fatalf("baseline KNN top-3 = %v, want the exact top-3 %v", ids, gt[0].Top10[:3])
	}

	// UPDATE: move the rank-3 row onto the probe vector itself. It must jump
	// to distance ~0 and push the former top-2 down one rank.
	moved := gt[0].Top10[2]
	if _, err := db.ExecContext(ctx,
		"UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+" = vec_f32(?) WHERE rowid = ?",
		harness.EncodeVector(queries[0]), moved); err != nil {
		t.Fatalf("update row %d: %v", moved, err)
	}
	ids, dists := stage4KNN(t, ctx, db, queries[0], 3)
	if ids[0] != moved || dists[0] > 1e-4 {
		t.Fatalf("after UPDATE, KNN top-3 = %v (distances %v), want moved row %d first at distance ~0", ids, dists, moved)
	}
	if !slices.Equal(ids[1:], gt[0].Top10[:2]) {
		t.Fatalf("after UPDATE, KNN tail = %v, want the displaced exact top-2 %v", ids[1:], gt[0].Top10[:2])
	}

	// DELETE: the moved row disappears and the exact pre-update order returns.
	if _, err := db.ExecContext(ctx, "DELETE FROM "+harness.VectorsTable+" WHERE rowid = ?", moved); err != nil {
		t.Fatalf("delete row %d: %v", moved, err)
	}
	ids, _ = stage4KNN(t, ctx, db, queries[0], 4)
	want := []int64{gt[0].Top10[0], gt[0].Top10[1], gt[0].Top10[3], gt[0].Top10[4]}
	if !slices.Equal(ids, want) {
		t.Fatalf("after DELETE, KNN top-4 = %v, want the exact survivors %v", ids, want)
	}
}

// BenchmarkStage4VectorKNN is the G5 benchmark surface: it reuses the full
// vector database persisted through POC_VECTOR_DB when that file exists and
// otherwise builds the smoke-sized corpus in a temp database, then times the
// KNN query over the fixed (same-seed) query set b.N times. It emits no
// POCMETRIC lines — plain `go test -bench` output only.
func BenchmarkStage4VectorKNN(b *testing.B) {
	ctx := context.Background()
	opts := stage4Options()
	var db *harness.DB
	if p := os.Getenv(harness.EnvVectorDB); p != "" {
		if _, err := os.Stat(p); err == nil {
			var openErr error
			db, openErr = harness.OpenPath(ctx, p, opts)
			if openErr != nil {
				b.Fatalf("open persisted vector database %s: %v", p, openErr)
			}
			b.Cleanup(func() { _ = db.Close() })
		}
	}
	if db == nil {
		// No persisted corpus: build the smoke-sized one in a temp database.
		db = harness.Open(b, opts)
		corpus := stage4GenerateCorpus(stage4Seed, 1000, stage4ClusterCount())
		var peak stage4MemPeak
		stage4BulkLoad(b, ctx, db, corpus, 1000, stage4RowidBase, &peak)
	}
	queries := stage4GenerateQueries(stage4QuerySeed, stage4QueryCount(), stage4ClusterCount())
	if ids, _ := stage4KNN(b, ctx, db, queries[0], stage4K); len(ids) != stage4K {
		b.Fatalf("sanity KNN returned %d rows, want %d", len(ids), stage4K)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ids, _ := stage4KNN(b, ctx, db, queries[i%len(queries)], stage4K); len(ids) != stage4K {
			b.Fatalf("KNN returned %d rows, want %d", len(ids), stage4K)
		}
	}
}
