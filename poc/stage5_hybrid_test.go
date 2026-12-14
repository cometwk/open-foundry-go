package poc

// Stage 5 of the PoC validation suite (requirements R2, R3, R9, AE3): the
// end-to-end hybrid recall pipeline of internal/store over one SQLite file —
// Chinese FTS5 bm25 Top-K and vec0 cosine KNN Top-K fused through
// gosqlite.org/fusion.RRF (k=60), the fused search_ids mapped back to chunk
// node ids through search_mapping, and the Document -> Chunk -> Topic graph
// context hydrated through one compiled cypher-sql-go query with the fused
// order restored in Go.
//
// Measured and asserted here:
//
//	hybrid ranking - the chunk hit by both routes fuses to rank 1 with score
//	                 1/(k+fts_rank) + 1/(k+vec_rank); single-route hits follow
//	                 with 1/(k+1) each; every fused score is independently
//	                 recomputed in the test by calling fusion.RRF on route
//	                 outputs obtained through raw SQL, never trusting the
//	                 store's own numbers;
//	mapping        - every fused id resolves through the batched
//	                 search_mapping IN-list; a hand-built orphan id (FTS and
//	                 vector rows without a search_mapping row) is counted and
//	                 reported through *store.OrphanError while the other hits
//	                 keep their true fused ranks;
//	hydration      - the shape-E Cypher query (WHERE c.id IN $chunk_ids +
//	                 OPTIONAL MATCH) returns every requested chunk with its
//	                 Document and Topics, null-extends a chunk whose Document
//	                 is gone, and never drops a row the inner-join shape
//	                 silently loses;
//	edge cases     - FTS zero hits, vector zero hits, both routes empty and
//	                 fully disjoint routes: no crash, correct fused order,
//	                 hydration intact;
//	freshness      - a text + vector + properties update inside one write
//	                 transaction changes the ranking and the hydrated values
//	                 on the very next Search;
//	scale          - 60 (smoke) / 2,000 (full) chunks and 5/20 queries with
//	                 mapping precision aggregated over every mapping step of
//	                 the suite except the deliberate orphan case.
//
// Every assertion below encodes behavior first observed with a scratch probe
// against the pinned libraries (gosqlite.org v0.14.0, cypher-sql-go v0.6.0,
// gse v1.3.3). Facts the assertions rely on:
//
//   - bm25() is negative, smaller = better. On the AE3 corpus below the tf=2
//     document outranks the shorter tf=1 document: probed -1.995227519
//     (fts-only, 18 tokens, 向量 twice) vs -1.550374319 (dual, 20 tokens,
//     each query term once), so the FTS route is [fts-only, dual] at TopK=2.
//   - gse cuts 向量检索 into 向量+检索, so harness.Tokenize yields exactly
//     these two tokens and the store renders them as the quoted,
//     space-joined expression "向量" "检索" — an implicit AND. The raw
//     multi-token bareword would be an implicit PHRASE (adjacency required),
//     and an EMPTY match expression is a syntax error ("fts5: syntax error
//     near \"\""), which is why a token-less query skips the FTS route.
//   - fusion.RRF sums weight/(k + rank) over 1-indexed ranks, sorts by
//     descending score and breaks exact ties on fmt.Sprint(key) compared as
//     a STRING: the AE3 tie between fts-only (search_id 2) and vec-only (3)
//     at 1/61 each resolves 2 before 3 — lexicographic, not numeric ("10"
//     would sort before "9"). RRF validates no input, so store.Fuse rejects
//     a shuffled slice (route scores must be non-decreasing) and a duplicate
//     id itself; equal adjacent scores are valid ties.
//   - The hydration shape is WHERE c.id IN $chunk_ids, NOT the plan's
//     literal UNWIND form. Probed EXPLAIN QUERY PLAN on the AE3 corpus:
//     shape E = "SEARCH c USING INDEX sqlite_autoindex_nodes_1 (id=?) || LIST
//     SUBQUERY 1 || SCAN json_each VIRTUAL TABLE INDEX 1: || SEARCH _r1 USING
//     COVERING INDEX idx_edges_to_kind_from (to_id=? AND kind=?) LEFT-JOIN ||
//     SEARCH d USING INDEX sqlite_autoindex_nodes_1 (id=?) LEFT-JOIN || ... ||
//     USE TEMP B-TREE FOR GROUP BY" — list-driven, primary-key lookups and
//     covering-index LEFT JOINs. The literal UNWIND shape instead starts at
//     "SEARCH d USING INDEX idx_nodes_kind (kind=?)" and ends with
//     "SCAN cid VIRTUAL TABLE INDEX 1:" as the INNERMOST loop: the whole
//     Document->Chunk pattern is scanned and cross-joined with the id list.
//     Both shapes return the same rows on the fixture list. OPTIONAL MATCH
//     keeps a chunk whose Document node was retyped with NULL document
//     columns, while the inner-join shape (MATCH (d:Document)-[:HAS_CHUNK]->
//     (c) ... WHERE c.id IN ...) silently drops it — the silent drop is JOIN
//     semantics, not plan order (on this corpus shape F's plan also happened
//     to start from the id list). A node id absent from nodes is absent from
//     shape E's rows, which is why store.Hydrate reports requested-but-
//     unreturned ids as an error.
//   - The $chunk_ids parameter must be bound as a JSON string document
//     (string(jsonBytes)); binding a Go slice fails loudly with
//     "sql: converting argument with name \"chunk_ids\" type: unsupported
//     type []string, a slice of string". An empty JSON list returns zero
//     rows without error. The compiler is read-only and pure, so the store
//     compiles the query once per process and only binds per call.
//   - collect(t.id)/collect(t.name) return JSON text — "[]" for an empty
//     group, never NULL — and both aggregates filter NULLs over the same
//     join rows, so one row per chunk always parses into paired arrays.
//   - KNN over an emptied chunk_vectors table returns no rows without error,
//     so the vector-zero-hit edge case exercises the real route; a row with
//     no vector is simply absent from KNN results.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gosqlite.org/fusion"

	cyphersql "github.com/vmikhailov/cypher-sql-go"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
	"github.com/openfoundry/poc/internal/store"
)

// Fixed stage 5 fingerprint: seeds, the AE3 query, route depth and RRF
// constant are part of the metric set, so a rerun reproduces every number.
const (
	// stage5Seed drives the filler vectors of the AE3 corpus and the scale
	// corpus vectors.
	stage5Seed = uint64(20261215)
	// stage5QuerySeed drives the scale query vectors from their own PCG
	// stream, independent of the corpus stream.
	stage5QuerySeed = stage5Seed + 1

	// stage5Query is the AE3 query that hits both routes: gse cuts it into
	// 向量+检索 and both terms exist in the dual and fts-only chunks.
	stage5Query = "向量检索"
	// stage5FTSExpr is the MATCH expression the store derives from
	// stage5Query — quoted tokens joined by spaces (implicit AND).
	stage5FTSExpr = `"向量" "检索"`
	// stage5RRFK is the pinned reciprocal-rank-fusion constant.
	stage5RRFK = 60.0
	// stage5AE3TopK is the per-route depth of the AE3 happy path: with k=2
	// the routes are exactly [fts-only, dual] and [vec-only, dual], so the
	// dual chunk fuses to rank 1 and both single-route chunks follow.
	stage5AE3TopK = 2
	// stage5OrphanRowid is the rowid of the hand-built orphan index row —
	// FTS and vector rows with NO search_mapping row, outside the corpus
	// search_id range 1..8.
	stage5OrphanRowid = int64(5000)

	// Case areas: each case feeds one or more status metrics, mirroring the
	// stage 3 area split.
	stage5AreaHydration = "hydration"
	stage5AreaEdges     = "edges"
	stage5AreaFusion    = "fusion"
	stage5AreaOrphan    = "orphan"
	stage5AreaUpdate    = "update"
	stage5AreaScale     = "scale"
)

// stage5ScaleTerms are the rare corpus terms of the scale case. Each cuts to
// a single gse token (probed), none of them appears outside its own term
// class of the scale corpus, and 1/9 of the corpus carries each term, so
// every scale query has real FTS hits well below the idf-clamping majority.
var stage5ScaleTerms = []string{"甲烷", "候鸟", "珊瑚", "陨石", "冰川", "甲骨文", "青铜器", "极光", "潮汐"}

// The three hydration shapes of the evidence case, compiled by the test
// itself so the store's choice is judged against independently compiled SQL.
const (
	// stage5ShapeE is the list-driven shape the store must use.
	stage5ShapeE = "MATCH (c:Chunk) WHERE c.id IN $chunk_ids " +
		"OPTIONAL MATCH (d:Document)-[:HAS_CHUNK]->(c) " +
		"OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) " +
		"RETURN c.id, d.id, d.title, c.text, c.status, " +
		"collect(t.id) AS topics, collect(t.name) AS topic_names"
	// stage5ShapeF is the inner-join variant whose JOIN semantics silently
	// drop a chunk whose Document pattern does not match.
	stage5ShapeF = "MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk) WHERE c.id IN $chunk_ids " +
		"OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) " +
		"RETURN c.id, d.id, d.title, c.text, c.status, " +
		"collect(t.id) AS topics, collect(t.name) AS topic_names"
	// stage5ShapeUnwind is the plan's literal UNWIND hydration shape, which
	// compiles but scans the whole Document->Chunk pattern with json_each as
	// the innermost loop.
	stage5ShapeUnwind = "MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk) " +
		"OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) " +
		"UNWIND $chunk_ids AS cid WHERE c.id = cid " +
		"RETURN c.id, d.id, d.title, c.text, c.status, " +
		"collect(t.id) AS topics, collect(t.name) AS topic_names"
)

// ---------------------------------------------------------------- corpus ----

// stage5ChunkRow is one corpus row: a chunk node with its parent document
// and its topic, plus the explicit vector that fixes its route membership.
type stage5ChunkRow struct {
	nodeID, docID, docTitle, topicID, topicName, text, status string
	vector                                                    []float32
}

// stage5Unit returns the dim-dimensional unit vector along axis idx.
func stage5Unit(dim, idx int) []float32 {
	v := make([]float32, dim)
	v[idx] = 1
	return v
}

// stage5AE3Corpus is the hand-built AE3 corpus: three special chunks whose
// route memberships hold by construction plus five filler chunks that keep
// the query terms a corpus minority (unclamped idf) and the routes' Top-K
// meaningful. Route membership by construction, with query = e0 and TopK=2:
//
//	dual     vector = normalize(e0 + 0.1*e1)  -> vector rank 2 (distance
//	             ~0.00496), text carries 向量+检索 once each -> FTS rank 2;
//	fts-only vector = e1 (distance 1.0, outside the vector Top-2), text
//	             carries 向量 twice and 检索 once -> FTS rank 1 (probed bm25
//	             -1.995 vs the dual chunk's -1.550: tf=2 beats the shorter
//	             tf=1 document);
//	vec-only vector = e0 (distance exactly 0 -> vector rank 1), text carries
//	             neither query token -> no FTS hit.
//
// Insertion order fixes the search_ids 1..8 (dual, fts-only, vec-only,
// fillers), which the tie-break assertions lean on.
func stage5AE3Corpus(dim int) []stage5ChunkRow {
	e0 := stage5Unit(dim, 0)
	e1 := stage5Unit(dim, 1)
	dual := slices.Clone(e0)
	dual[1] = 0.1
	harness.Normalize(dual)
	rnd := harness.NewRand(stage5Seed)
	rows := []stage5ChunkRow{
		{
			nodeID: "chunk:dual", docID: "doc:hybrid", docTitle: "混合检索指南",
			topicID: "topic:hybrid", topicName: "混合检索",
			text:   "向量检索把关键词召回与语义召回融合成一路混合排序，同时兼顾精准匹配与语义泛化。",
			status: "active", vector: dual,
		},
		{
			nodeID: "chunk:fts-only", docID: "doc:keyword", docTitle: "关键词召回手册",
			topicID: "topic:keyword", topicName: "关键词召回",
			text:   "向量检索通过嵌入模型把文本转换成向量，再用余弦相似度找最近的邻居。",
			status: "active", vector: e1,
		},
		{
			nodeID: "chunk:vec-only", docID: "doc:semantic", docTitle: "语义召回手册",
			topicID: "topic:semantic", topicName: "语义召回",
			text:   "事务把多次写入合并为一个原子操作，失败时整体回滚。",
			status: "active", vector: e0,
		},
	}
	for i, text := range []string{
		"知识图谱用节点和边表示实体之间的关系。",
		"实体关系抽取是从文本中构建知识图谱的关键步骤。",
		"全文索引和倒排索引必须与主表共享同一个事务边界。",
		"图数据库支持图查询语言和事务一致性。",
		"知识服务依赖图谱数据，图谱支撑知识应用。",
	} {
		rows = append(rows, stage5ChunkRow{
			nodeID: fmt.Sprintf("chunk:filler-%d", i+1), docID: fmt.Sprintf("doc:filler-%d", i+1),
			docTitle: fmt.Sprintf("填充文档%d", i+1), topicID: fmt.Sprintf("topic:filler-%d", i+1),
			topicName: fmt.Sprintf("填充主题%d", i+1), text: text, status: "active",
			vector: harness.UnitVector(rnd, dim),
		})
	}
	return rows
}

// stage5LoadCorpus writes rows as full Document -> Chunk -> Topic subgraphs
// with their search rows (FTS5 rowid = vec0 rowid = search_mapping.search_id,
// explicit vector) in ONE BEGIN IMMEDIATE transaction, and returns the
// node-id -> search_id map. Insertion order fixes the search_ids.
func stage5LoadCorpus(t *testing.T, ctx context.Context, db *harness.DB, rows []stage5ChunkRow) map[string]int64 {
	t.Helper()
	ids := make(map[string]int64, len(rows))
	if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
		for _, r := range rows {
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: r.topicID, Kind: harness.KindTopic, Props: map[string]any{harness.PropName: r.topicName}}); err != nil {
				return err
			}
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: r.docID, Kind: harness.KindDocument, Props: map[string]any{harness.PropTitle: r.docTitle}}); err != nil {
				return err
			}
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: r.nodeID, Kind: harness.KindChunk, Props: map[string]any{harness.PropText: r.text, harness.PropStatus: r.status}}); err != nil {
				return err
			}
			if err := harness.InsertEdge(ctx, q, harness.Edge{From: r.docID, To: r.nodeID, Kind: harness.RelHasChunk}); err != nil {
				return err
			}
			if err := harness.InsertEdge(ctx, q, harness.Edge{From: r.nodeID, To: r.topicID, Kind: harness.RelAbout}); err != nil {
				return err
			}
			id, err := harness.InsertSearchRow(ctx, q, r.nodeID, r.text, r.vector)
			if err != nil {
				return err
			}
			ids[r.nodeID] = id
		}
		return nil
	}); err != nil {
		t.Fatalf("stage5: load corpus: %v", err)
	}
	return ids
}

// stage5OpenAE3 opens a fresh temp database and loads the AE3 corpus into it.
// Every subtest opens its own database: mutating cases (orphan row, vector
// deletions, retyped document, update) must not leak into their siblings.
func stage5OpenAE3(t *testing.T, ctx context.Context) (*harness.DB, map[string]int64) {
	t.Helper()
	db := harness.Open(t) // MaxOpenConns 4 is the harness default
	rows := stage5AE3Corpus(db.Opts.VectorDim)
	return db, stage5LoadCorpus(t, ctx, db, rows)
}

// ------------------------------------------------------------- utilities ----

// stage5FlattenPlan runs EXPLAIN QUERY PLAN for query and returns the plan
// details flattened to one line (" || "-joined) for the plan metrics.
func stage5FlattenPlan(t *testing.T, ctx context.Context, q harness.DBTX, query string, args ...any) string {
	t.Helper()
	rows, err := q.QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("stage5: explain query plan: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent int64
		var notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("stage5: scan plan row: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("stage5: iterate plan: %v", err)
	}
	return strings.Join(details, " || ")
}

// stage5HydrationRow is one hydration row flattened for set comparison;
// NULL document columns render as "<null>".
type stage5HydrationRow struct{ chunkID, docID, title, text, status, topics, names string }

// stage5ScanHydrationRows scans the fixed 7-column RETURN list of the
// hydration shapes.
func stage5ScanHydrationRows(t *testing.T, ctx context.Context, q harness.DBTX, query string, args ...any) []stage5HydrationRow {
	t.Helper()
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatalf("stage5: hydration shape query: %v", err)
	}
	defer rows.Close()
	var out []stage5HydrationRow
	for rows.Next() {
		var chunkID, text, status, topics, names string
		var docID, title sql.NullString
		if err := rows.Scan(&chunkID, &docID, &title, &text, &status, &topics, &names); err != nil {
			t.Fatalf("stage5: scan hydration row: %v", err)
		}
		out = append(out, stage5HydrationRow{chunkID, stage5OrNull(docID), stage5OrNull(title), text, status, topics, names})
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("stage5: iterate hydration rows: %v", err)
	}
	return out
}

// stage5OrNull renders a nullable column for row comparison.
func stage5OrNull(v sql.NullString) string {
	if !v.Valid {
		return "<null>"
	}
	return v.String
}

// stage5RowKeys renders rows as sorted "field|field|..." keys so two shapes'
// results compare as sets (the compiled hydration query carries no ORDER BY).
func stage5RowKeys(t *testing.T, rows []stage5HydrationRow) []string {
	t.Helper()
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, strings.Join([]string{r.chunkID, r.docID, r.title, r.text, r.status, r.topics, r.names}, "|"))
	}
	slices.Sort(keys)
	return keys
}

// stage5TopicIDs renders hydrated topics as a sorted id list for set
// comparison.
func stage5TopicIDs(topics []store.Topic) []string {
	ids := make([]string, 0, len(topics))
	for _, tp := range topics {
		ids = append(ids, tp.ID)
	}
	slices.Sort(ids)
	return ids
}

// stage5NodeOrder extracts the hit node ids in order.
func stage5NodeOrder(hits []store.Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.NodeID)
	}
	return out
}

// ----------------------------------------------------------------- suite ----

// stage5Suite accumulates the per-case verdicts and the mapping-step totals
// feeding the stage 5 metric set, so status is computed from what actually
// happened and emitted exactly once (mirrors the stage 2/3 suites).
type stage5Suite struct {
	total, passed int
	edgeTotal     int
	edgePassed    int
	areasFailed   map[string]bool
	// mapping aggregation across every Search/MapIDs step of the suite
	// EXCEPT the deliberate orphan case (whose precision dip is the point).
	mapTotal, mapResolved int
}

func stage5NewSuite() *stage5Suite {
	return &stage5Suite{areasFailed: map[string]bool{}}
}

// runCase wraps one asserted case in a subtest and counts it whatever its
// outcome; areas lists the status metrics the case feeds.
func (s *stage5Suite) runCase(t *testing.T, areas []string, name string, fn func(t *testing.T)) {
	t.Helper()
	s.total++
	if slices.Contains(areas, stage5AreaEdges) {
		s.edgeTotal++
	}
	if ok := t.Run(name, fn); ok {
		s.passed++
		if slices.Contains(areas, stage5AreaEdges) {
			s.edgePassed++
		}
		return
	}
	for _, area := range areas {
		s.areasFailed[area] = true
	}
}

// addMapping folds one mapping step into the suite-wide precision aggregate.
func (s *stage5Suite) addMapping(total, resolved int) {
	s.mapTotal += total
	s.mapResolved += resolved
}

// areaStatus renders pass|fail for one status-metric area.
func (s *stage5Suite) areaStatus(area string) string {
	if s.areasFailed[area] {
		return report.StatusFail
	}
	return report.StatusPass
}

// ------------------------------------------------------------------ test ----

// TestStage5HybridSearch is the R2/R3/R9/AE3 stage 5 entry. Running it via
// -run TestStage5HybridSearch exercises the whole stage standalone: every
// subtest opens its own database, loads its own corpus and the stage emits
// its complete metric set exactly once.
func TestStage5HybridSearch(t *testing.T) {
	s := stage5NewSuite()

	// ---- 1. AE3 happy path: dual-hit ranks first, hydration exact ----------
	s.runCase(t, []string{stage5AreaHydration}, "happy_path_ae3", func(t *testing.T) {
		ctx := context.Background()
		db, ids := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)

		hits, rep, err := store.Search(ctx, db, store.Request{Query: stage5Query, Vector: e0},
			store.Options{TopK: stage5AE3TopK, RRFK: stage5RRFK})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if rep == nil {
			t.Fatal("report is nil")
		}

		// Fused order: the dual chunk jumps to rank 1; the two single-route
		// chunks follow in the lexicographic tie order of their search_ids
		// (fts-only = 2 before vec-only = 3).
		wantNodes := []string{"chunk:dual", "chunk:fts-only", "chunk:vec-only"}
		if got := stage5NodeOrder(hits); !slices.Equal(got, wantNodes) {
			t.Errorf("fused node order = %v, want %v", got, wantNodes)
		}
		for i, h := range hits {
			if h.Rank != i+1 {
				t.Errorf("hit %d (%s) Rank = %d, want %d", i, h.NodeID, h.Rank, i+1)
			}
		}

		// RRF formula: dual = 1/(60+2) + 1/(60+2); the single-route hits tie
		// at 1/(60+1) each.
		dualScore := 1.0/(stage5RRFK+2.0) + 1.0/(stage5RRFK+2.0)
		singleScore := 1.0 / (stage5RRFK + 1.0)
		if len(hits) != 3 {
			t.Fatalf("hits = %d, want 3", len(hits))
		}
		if math.Abs(hits[0].Score-dualScore) > 1e-9 {
			t.Errorf("dual fused score = %.18f, want %.18f within 1e-9", hits[0].Score, dualScore)
		}
		if math.Abs(hits[1].Score-singleScore) > 1e-9 || math.Abs(hits[2].Score-singleScore) > 1e-9 {
			t.Errorf("single-route fused scores = %.18f / %.18f, want %.18f each", hits[1].Score, hits[2].Score, singleScore)
		}
		if hits[1].Score != hits[2].Score {
			t.Errorf("tie scores differ bitwise: %.18f vs %.18f", hits[1].Score, hits[2].Score)
		}
		rrfFormulaOK := true

		// Independent recomputation: obtain the route outputs through raw
		// SQL and run fusion.RRF in the test; the store's hits must match
		// its order and scores exactly.
		ftsIDs, err := harness.FTSSearch(ctx, db, stage5FTSExpr, stage5AE3TopK)
		if err != nil {
			t.Fatalf("raw FTS route: %v", err)
		}
		vecIDs, err := harness.VectorKNN(ctx, db, e0, stage5AE3TopK)
		if err != nil {
			t.Fatalf("raw vector route: %v", err)
		}
		if want := []int64{ids["chunk:fts-only"], ids["chunk:dual"]}; !slices.Equal(ftsIDs, want) {
			t.Errorf("raw FTS route = %v, want %v (bm25 order drifted)", ftsIDs, want)
		}
		if want := []int64{ids["chunk:vec-only"], ids["chunk:dual"]}; !slices.Equal(vecIDs, want) {
			t.Errorf("raw vector route = %v, want %v (KNN order drifted)", vecIDs, want)
		}
		ref, err := fusion.RRF([][]int64{vecIDs, ftsIDs}, fusion.WithK(stage5RRFK))
		if err != nil {
			t.Fatalf("test-side fusion.RRF: %v", err)
		}
		if len(ref) != len(hits) {
			t.Fatalf("reference fusion returned %d ids, want %d", len(ref), len(hits))
		}
		for i := range ref {
			if ref[i].Key != hits[i].SearchID || ref[i].Score != hits[i].Score {
				rrfFormulaOK = false
				t.Errorf("fused position %d: store = (id %d, %.18f), reference = (id %d, %.18f)",
					i, hits[i].SearchID, hits[i].Score, ref[i].Key, ref[i].Score)
			}
		}

		// Route metadata carried on the hits.
		for _, tc := range []struct {
			hit        store.Hit
			inFTS      bool
			ftsRank    int
			inVector   bool
			vectorRank int
		}{
			{hits[0], true, 2, true, 2},  // dual: FTS rank 2, vector rank 2
			{hits[1], true, 1, false, 0}, // fts-only: FTS rank 1 only
			{hits[2], false, 0, true, 1}, // vec-only: vector rank 1 only
		} {
			if tc.hit.InFTS != tc.inFTS || tc.hit.FTSRank != tc.ftsRank ||
				tc.hit.InVector != tc.inVector || tc.hit.VectorRank != tc.vectorRank {
				t.Errorf("hit %s route metadata = (InFTS %v/%d, InVector %v/%d), want (%v/%d, %v/%d)",
					tc.hit.NodeID, tc.hit.InFTS, tc.hit.FTSRank, tc.hit.InVector, tc.hit.VectorRank,
					tc.inFTS, tc.ftsRank, tc.inVector, tc.vectorRank)
			}
		}

		// Hydration: every fused id resolves to exactly its chunk, document
		// and topic set (ids, titles, topics as sets).
		corpus := stage5AE3Corpus(db.Opts.VectorDim)
		byNode := map[string]stage5ChunkRow{}
		for _, r := range corpus {
			byNode[r.nodeID] = r
		}
		for _, h := range hits {
			want := byNode[h.NodeID]
			c := h.Context
			if c.ChunkID != h.NodeID {
				t.Errorf("hit %s hydrated chunk id %q", h.NodeID, c.ChunkID)
			}
			if c.Text != want.text || c.Status != want.status {
				t.Errorf("hit %s hydrated text/status = %q/%q, want %q/%q", h.NodeID, c.Text, c.Status, want.text, want.status)
			}
			if c.DocumentID != want.docID || c.Title != want.docTitle {
				t.Errorf("hit %s hydrated document = %s/%q, want %s/%q", h.NodeID, c.DocumentID, c.Title, want.docID, want.docTitle)
			}
			if got := stage5TopicIDs(c.Topics); !slices.Equal(got, []string{want.topicID}) {
				t.Errorf("hit %s hydrated topic ids = %v, want [%s]", h.NodeID, got, want.topicID)
			}
			if len(c.Topics) > 0 && c.Topics[0].Name != want.topicName {
				t.Errorf("hit %s hydrated topic name = %q, want %q", h.NodeID, c.Topics[0].Name, want.topicName)
			}
		}

		// Report: 2 route hits each, 3 fused, mapping exact.
		if rep.FTSHits != 2 || rep.VectorHits != 2 || rep.Fused != 3 {
			t.Errorf("report routes/fused = %d/%d/%d, want 2/2/3", rep.FTSHits, rep.VectorHits, rep.Fused)
		}
		if rep.MappingTotal != 3 || rep.MappingResolved != 3 || len(rep.Orphans) != 0 {
			t.Errorf("report mapping = total %d resolved %d orphans %v, want 3/3/none", rep.MappingTotal, rep.MappingResolved, rep.Orphans)
		}
		s.addMapping(rep.MappingTotal, rep.MappingResolved)

		harness.Emit(t, report.Stage5, report.S5RRFK, int(stage5RRFK))
		harness.Emit(t, report.Stage5, report.S5TopKPerRoute, stage5AE3TopK)
		harness.Emit(t, report.Stage5, report.S5DualHitRank, hits[0].Rank)
		harness.EmitValue(t, report.Stage5, report.S5DualHitScore, strconv.FormatFloat(hits[0].Score, 'f', 6, 64))
		harness.Emit(t, report.Stage5, "dual_hit_fts_rank", hits[0].FTSRank)
		harness.Emit(t, report.Stage5, "dual_hit_vec_rank", hits[0].VectorRank)
		harness.Emit(t, report.Stage5, "fts_only_fused_rank", hits[1].Rank)
		harness.Emit(t, report.Stage5, "vec_only_fused_rank", hits[2].Rank)
		if !rrfFormulaOK {
			harness.EmitValue(t, report.Stage5, "rrf_formula_check", "fail: store scores diverge from the test-side fusion.RRF recomputation")
		} else {
			harness.EmitValue(t, report.Stage5, "rrf_formula_check", "pass")
		}
	})

	// ---- 2. Fuse input validation ------------------------------------------
	s.runCase(t, []string{stage5AreaFusion}, "input_order_validation", func(t *testing.T) {
		status := report.StatusPass
		defer func() {
			harness.EmitValue(t, report.Stage5, "input_order_validation_status", status)
		}()

		// A shuffled route slice (scores descending = ranks inverted) must be
		// rejected: RRF performs no validation and would silently mis-rank.
		shuffled := []store.Candidate{{SearchID: 3, Score: 0.5}, {SearchID: 1, Score: 0.1}}
		_, err := store.Fuse(shuffled, nil, stage5RRFK)
		if err == nil || !strings.Contains(err.Error(), "not in rank order") {
			t.Errorf("shuffled vector slice: err = %v, want a rank-order rejection", err)
		} else {
			t.Logf("shuffled rejection: %v", err)
		}

		// A duplicate search_id inside one slice must be rejected (RRF would
		// double-count the appearance).
		dup := []store.Candidate{{SearchID: 7, Score: 0.1}, {SearchID: 7, Score: 0.2}}
		_, err = store.Fuse(nil, dup, stage5RRFK)
		if err == nil || !strings.Contains(err.Error(), "duplicate search_id") {
			t.Errorf("duplicate-id fts slice: err = %v, want a duplicate rejection", err)
		} else {
			t.Logf("duplicate rejection: %v", err)
		}

		// Equal adjacent scores are valid rank order (a tie) and must NOT
		// trip the validation. RRF still ranks the tied input by position,
		// so the fused scores come out distinct: 1/(60+1) for position 1 and
		// 1/(60+2) for position 2, descending.
		tied := []store.Candidate{{SearchID: 1, Score: 0.5}, {SearchID: 2, Score: 0.5}}
		fused, err := store.Fuse(tied, nil, stage5RRFK)
		if err != nil {
			t.Fatalf("tied slice rejected: %v", err)
		}
		if len(fused) != 2 || fused[0].SearchID != 1 || fused[1].SearchID != 2 {
			t.Errorf("tied fusion = %v, want [1 2] in fused-score order", fused)
		}
		if math.Abs(fused[0].Score-1.0/(stage5RRFK+1.0)) > 1e-15 {
			t.Errorf("tied fused score at rank 1 = %.18f, want %.18f", fused[0].Score, 1.0/(stage5RRFK+1.0))
		}
		if math.Abs(fused[1].Score-1.0/(stage5RRFK+2.0)) > 1e-15 {
			t.Errorf("tied fused score at rank 2 = %.18f, want %.18f", fused[1].Score, 1.0/(stage5RRFK+2.0))
		}

		// A non-positive RRF constant is a Fuse-level error (fusion.WithK
		// would silently clamp it to 60).
		if _, err := store.Fuse(tied, nil, 0); err == nil {
			t.Errorf("rrfK = 0 accepted, want an error (fusion.WithK clamps silently)")
		}
	})

	// ---- 3. Hydration shape evidence ---------------------------------------
	s.runCase(t, []string{stage5AreaHydration}, "hydration_shape_evidence", func(t *testing.T) {
		ctx := context.Background()
		db, _ := stage5OpenAE3(t, ctx)
		list := []string{"chunk:dual", "chunk:fts-only", "chunk:vec-only", "chunk:missing-node"}
		jsonList, err := json.Marshal(list)
		if err != nil {
			t.Fatalf("marshal id list: %v", err)
		}
		arg := sql.Named("chunk_ids", string(jsonList))

		qE, err := cyphersql.CompileWithParams(stage5ShapeE, nil)
		if err != nil {
			t.Fatalf("compile shape E: %v", err)
		}
		qF, err := cyphersql.CompileWithParams(stage5ShapeF, nil)
		if err != nil {
			t.Fatalf("compile shape F: %v", err)
		}
		qU, err := cyphersql.CompileWithParams(stage5ShapeUnwind, nil)
		if err != nil {
			t.Fatalf("compile shape U: %v", err)
		}

		// Shape E is list-driven: the plan starts from the nodes primary key
		// over the id list. Probed line order below.
		planE := stage5FlattenPlan(t, ctx, db, qE.SQL, arg)
		const wantFirstE = "SEARCH c USING INDEX sqlite_autoindex_nodes_1 (id=?)"
		if first, _, _ := strings.Cut(planE, " || "); first != wantFirstE {
			t.Errorf("shape E plan starts with %q, want %q", first, wantFirstE)
		}
		if !strings.Contains(planE, "USE TEMP B-TREE FOR GROUP BY") {
			t.Errorf("shape E plan %q lacks the GROUP BY temp b-tree (row order is arbitrary)", planE)
		}

		// The plan's literal UNWIND shape scans the whole Document->Chunk
		// pattern from the kind index and cross-joins json_each as the
		// innermost loop — not list-driven.
		planU := stage5FlattenPlan(t, ctx, db, qU.SQL, arg)
		const wantFirstU = "SEARCH d USING INDEX idx_nodes_kind (kind=?)"
		const wantInnermost = "SCAN cid VIRTUAL TABLE INDEX 1:"
		segments := strings.Split(planU, " || ")
		if first, _, _ := strings.Cut(planU, " || "); first != wantFirstU {
			t.Errorf("unwind plan starts with %q, want %q", first, wantFirstU)
		}
		// json_each (cid) is the INNERMOST loop: the last scanned relation
		// before the GROUP BY b-tree.
		if len(segments) < 3 || segments[len(segments)-1] != "USE TEMP B-TREE FOR GROUP BY" || segments[len(segments)-2] != wantInnermost {
			t.Errorf("unwind plan tail = %v, want %q as the innermost loop before GROUP BY", segments[max(len(segments)-2, 0):], wantInnermost)
		}

		// Both shapes return the same rows for the fixture list; the
		// requested-but-missing node id is absent from both (which is why
		// store.Hydrate must report unreturned ids itself).
		rowsE := stage5ScanHydrationRows(t, ctx, db, qE.SQL, arg)
		rowsU := stage5ScanHydrationRows(t, ctx, db, qU.SQL, arg)
		if !slices.Equal(stage5RowKeys(t, rowsE), stage5RowKeys(t, rowsU)) {
			t.Errorf("shape E and UNWIND rows diverge:\n E: %v\n U: %v", stage5RowKeys(t, rowsE), stage5RowKeys(t, rowsU))
		}
		if len(rowsE) != 3 {
			t.Errorf("shape E returned %d rows for a 4-id list, want 3 (chunk:missing-node must be absent)", len(rowsE))
		}

		// The silent-drop hazard: retyping the vec-only chunk's document
		// node removes it from the (d:Document) pattern. Shape E still
		// returns the chunk with an empty document; shape F silently drops
		// it. Same compiled SQL, different JOIN semantics.
		if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
			_, err := q.ExecContext(ctx, "UPDATE "+harness.NodesTable+" SET kind = 'Note' WHERE id = 'doc:semantic'")
			return err
		}); err != nil {
			t.Fatalf("retype doc:semantic: %v", err)
		}
		rowsE2 := stage5ScanHydrationRows(t, ctx, db, qE.SQL, arg)
		rowsF2 := stage5ScanHydrationRows(t, ctx, db, qF.SQL, arg)
		var keptE, keptF []string
		for _, r := range rowsE2 {
			keptE = append(keptE, r.chunkID)
		}
		for _, r := range rowsF2 {
			keptF = append(keptF, r.chunkID)
		}
		if !slices.Contains(keptE, "chunk:vec-only") {
			t.Errorf("shape E dropped the retyped-document chunk: %v", keptE)
		}
		for _, r := range rowsE2 {
			if r.chunkID == "chunk:vec-only" && (r.docID != "<null>" || r.title != "<null>") {
				t.Errorf("shape E row for the retyped-document chunk = doc %q title %q, want <null>", r.docID, r.title)
			}
		}
		if slices.Contains(keptF, "chunk:vec-only") {
			t.Errorf("shape F kept the retyped-document chunk %v, want the silent drop reproduced", keptF)
		}
		// The store's hydration shows shape-E semantics: the chunk comes
		// back with an empty Document through store.Hydrate as well.
		contexts, err := store.Hydrate(ctx, db, []string{"chunk:vec-only"})
		if err != nil {
			t.Fatalf("store.Hydrate after retype: %v", err)
		}
		if len(contexts) != 1 || contexts[0].ChunkID != "chunk:vec-only" || contexts[0].DocumentID != "" || contexts[0].Title != "" {
			t.Errorf("store.Hydrate after retype = %+v, want the chunk with an empty Document", contexts)
		}

		harness.EmitValue(t, report.Stage5, "hydration_shape", "in_list")
		harness.EmitValue(t, report.Stage5, "hydration_cypher", strings.Join(strings.Fields(stage5ShapeE), " "))
		harness.EmitValue(t, report.Stage5, "hydration_plan_used", planE)
		harness.EmitValue(t, report.Stage5, "hydration_plan_unwind", planU)
		harness.EmitValue(t, report.Stage5, "hydration_shape_note",
			"WHERE c.id IN $chunk_ids drives the plan from the nodes PK over the id list with covering-index LEFT JOINs; "+
				"the plan's literal UNWIND form scans the whole Document->Chunk pattern (SEARCH d USING INDEX idx_nodes_kind) "+
				"and cross-joins json_each as the innermost loop; both return identical rows on the fixture list, "+
				"but only shape E's OPTIONAL MATCH keeps a Document-less chunk (NULL document columns) — "+
				"the inner-join shape silently drops it")
	})

	// ---- 4. Edge cases ------------------------------------------------------
	s.runCase(t, []string{stage5AreaEdges, stage5AreaHydration}, "edge_fts_zero_hits", func(t *testing.T) {
		ctx := context.Background()
		db, _ := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)

		// Neither 甲烷 nor 候鸟 appears anywhere in the corpus, so the FTS
		// route runs and returns zero hits; recall is vector-only.
		hits, rep, err := store.Search(ctx, db, store.Request{Query: "甲烷候鸟", Vector: e0},
			store.Options{TopK: stage5AE3TopK, RRFK: stage5RRFK})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if rep.FTSHits != 0 || rep.VectorHits != 2 || rep.Fused != 2 {
			t.Errorf("report routes/fused = %d/%d/%d, want 0/2/2", rep.FTSHits, rep.VectorHits, rep.Fused)
		}
		wantNodes := []string{"chunk:vec-only", "chunk:dual"} // vector ranks 1, 2
		if got := stage5NodeOrder(hits); !slices.Equal(got, wantNodes) {
			t.Errorf("fused node order = %v, want %v", got, wantNodes)
		}
		for i, h := range hits {
			if h.InFTS || h.FTSRank != 0 {
				t.Errorf("hit %s unexpectedly hit FTS (rank %d)", h.NodeID, h.FTSRank)
			}
			if !h.InVector || h.VectorRank != i+1 {
				t.Errorf("hit %s vector metadata = (%v, %d), want (true, %d)", h.NodeID, h.InVector, h.VectorRank, i+1)
			}
			if h.Context.ChunkID != h.NodeID || h.Context.DocumentID == "" {
				t.Errorf("hit %s hydration incomplete: %+v", h.NodeID, h.Context)
			}
		}
		if rep.MappingTotal != 2 || rep.MappingResolved != 2 || len(rep.Orphans) != 0 {
			t.Errorf("report mapping = %d/%d orphans %v, want 2/2 none", rep.MappingTotal, rep.MappingResolved, rep.Orphans)
		}
		s.addMapping(rep.MappingTotal, rep.MappingResolved)
	})

	s.runCase(t, []string{stage5AreaEdges, stage5AreaHydration}, "edge_vector_zero_hits", func(t *testing.T) {
		ctx := context.Background()
		db, _ := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)

		// Remove every vector row inside one write transaction; KNN over the
		// emptied vec0 table returns no rows without error (probed), so the
		// vector route is truly zero and recall is FTS-only.
		if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
			_, err := q.ExecContext(ctx, "DELETE FROM "+harness.VectorsTable)
			return err
		}); err != nil {
			t.Fatalf("delete vector rows: %v", err)
		}
		if ids, err := harness.VectorKNN(ctx, db, e0, 5); err != nil || len(ids) != 0 {
			t.Fatalf("KNN over emptied table = %v (err %v), want no rows without error", ids, err)
		}
		hits, rep, err := store.Search(ctx, db, store.Request{Query: stage5Query, Vector: e0},
			store.Options{TopK: stage5AE3TopK, RRFK: stage5RRFK})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if rep.FTSHits != 2 || rep.VectorHits != 0 || rep.Fused != 2 {
			t.Errorf("report routes/fused = %d/%d/%d, want 2/0/2", rep.FTSHits, rep.VectorHits, rep.Fused)
		}
		wantNodes := []string{"chunk:fts-only", "chunk:dual"} // bm25 ranks 1, 2
		if got := stage5NodeOrder(hits); !slices.Equal(got, wantNodes) {
			t.Errorf("fused node order = %v, want %v", got, wantNodes)
		}
		for i, h := range hits {
			if h.InVector || h.VectorRank != 0 {
				t.Errorf("hit %s unexpectedly hit the vector route (rank %d)", h.NodeID, h.VectorRank)
			}
			if !h.InFTS || h.FTSRank != i+1 {
				t.Errorf("hit %s fts metadata = (%v, %d), want (true, %d)", h.NodeID, h.InFTS, h.FTSRank, i+1)
			}
			if h.Context.ChunkID != h.NodeID || h.Context.DocumentID == "" {
				t.Errorf("hit %s hydration incomplete: %+v", h.NodeID, h.Context)
			}
		}
		s.addMapping(rep.MappingTotal, rep.MappingResolved)
	})

	s.runCase(t, []string{stage5AreaEdges, stage5AreaHydration}, "edge_both_routes_empty", func(t *testing.T) {
		ctx := context.Background()
		db, _ := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)

		// Both routes run for real and return zero rows: the query terms are
		// absent from the corpus and the vec0 table is empty. No hits, no
		// error, and no id left to map or hydrate.
		if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
			_, err := q.ExecContext(ctx, "DELETE FROM "+harness.VectorsTable)
			return err
		}); err != nil {
			t.Fatalf("delete vector rows: %v", err)
		}
		hits, rep, err := store.Search(ctx, db, store.Request{Query: "甲烷候鸟", Vector: e0},
			store.Options{TopK: stage5AE3TopK, RRFK: stage5RRFK})
		if err != nil {
			t.Fatalf("both-empty search: %v", err)
		}
		if len(hits) != 0 || rep.FTSHits != 0 || rep.VectorHits != 0 || rep.Fused != 0 ||
			rep.MappingTotal != 0 || rep.MappingResolved != 0 || len(rep.Orphans) != 0 {
			t.Errorf("both-empty search = hits %d report %+v, want all zeros", len(hits), rep)
		}

		// Degenerate inputs reach the same end state without a statement: a
		// punctuation-only query tokenizes to no word tokens (the FTS route
		// must be skipped: an empty MATCH expression is a syntax error) and a
		// nil vector skips the KNN route.
		if toks := harness.Tokenize("。，！"); len(toks) != 0 {
			t.Fatalf("Tokenize punctuation-only = %d tokens, want 0", len(toks))
		}
		hits, rep, err = store.Search(ctx, db, store.Request{Query: "。，！"}, store.Options{TopK: stage5AE3TopK, RRFK: stage5RRFK})
		if err != nil {
			t.Fatalf("degenerate-input search: %v", err)
		}
		if len(hits) != 0 || rep.FTSHits != 0 || rep.VectorHits != 0 || rep.Fused != 0 ||
			rep.MappingTotal != 0 || rep.MappingResolved != 0 || len(rep.Orphans) != 0 {
			t.Errorf("degenerate-input search = hits %d report %+v, want all zeros", len(hits), rep)
		}
		// The route primitives and hydration share the nothing-to-do guard.
		if cands, err := store.FTSRoute(ctx, db, "", 10); cands != nil || err != nil {
			t.Errorf("FTSRoute with empty expr = %v (err %v), want nil, nil", cands, err)
		}
		if cands, err := store.VectorRoute(ctx, db, nil, 10); cands != nil || err != nil {
			t.Errorf("VectorRoute with nil vector = %v (err %v), want nil, nil", cands, err)
		}
		if contexts, err := store.Hydrate(ctx, db, nil); contexts != nil || err != nil {
			t.Errorf("Hydrate with no ids = %v (err %v), want nil, nil", contexts, err)
		}
		s.addMapping(rep.MappingTotal, rep.MappingResolved)
	})

	s.runCase(t, []string{stage5AreaEdges, stage5AreaHydration}, "edge_disjoint_no_overlap", func(t *testing.T) {
		ctx := context.Background()
		db, ids := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)

		// TopK=1 makes the routes fully disjoint: FTS rank 1 is fts-only,
		// vector rank 1 is vec-only. Both fuse at exactly 1/(60+1) and the
		// exact tie resolves on the lexicographic key rule (id 2 before 3).
		hits, rep, err := store.Search(ctx, db, store.Request{Query: stage5Query, Vector: e0},
			store.Options{TopK: 1, RRFK: stage5RRFK})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if rep.FTSHits != 1 || rep.VectorHits != 1 || rep.Fused != 2 {
			t.Errorf("report routes/fused = %d/%d/%d, want 1/1/2", rep.FTSHits, rep.VectorHits, rep.Fused)
		}
		if len(hits) != 2 {
			t.Fatalf("hits = %d, want 2", len(hits))
		}
		got := stage5NodeOrder(hits)
		slices.Sort(got)
		if want := []string{"chunk:fts-only", "chunk:vec-only"}; !slices.Equal(got, want) {
			t.Errorf("fused node set = %v, want %v", got, want)
		}
		if hits[0].NodeID != "chunk:fts-only" || hits[1].NodeID != "chunk:vec-only" {
			t.Errorf("tie order = [%s %s], want [chunk:fts-only chunk:vec-only] "+
				"(search_ids %d < %d compare lexicographically as RRF tie keys)",
				hits[0].NodeID, hits[1].NodeID, ids["chunk:fts-only"], ids["chunk:vec-only"])
		}
		if math.Abs(hits[0].Score-1.0/(stage5RRFK+1.0)) > 1e-15 || hits[0].Score != hits[1].Score {
			t.Errorf("disjoint fused scores = %.18f / %.18f, want exactly %.18f twice", hits[0].Score, hits[1].Score, 1.0/(stage5RRFK+1.0))
		}
		if !hits[0].InFTS || hits[0].InVector || hits[1].InFTS || !hits[1].InVector {
			t.Errorf("route membership flags = [%v/%d %v/%d], want fts-only on the FTS route and vec-only on the vector route",
				hits[0].InFTS, hits[0].FTSRank, hits[1].InVector, hits[1].VectorRank)
		}
		if hits[0].Context.DocumentID != "doc:keyword" || hits[1].Context.DocumentID != "doc:semantic" {
			t.Errorf("hydration after disjoint fusion = %q / %q, want doc:keyword / doc:semantic",
				hits[0].Context.DocumentID, hits[1].Context.DocumentID)
		}
		s.addMapping(rep.MappingTotal, rep.MappingResolved)
	})

	// ---- 5. Orphan search_id ------------------------------------------------
	s.runCase(t, []string{stage5AreaOrphan}, "orphan_search_id", func(t *testing.T) {
		ctx := context.Background()
		db, _ := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)

		// Hand-build an index row with NO search_mapping row: rank 1 in FTS
		// (both query terms twice, 8 tokens) and rank 2 in the vector route
		// (normalize(e0 + 0.05*e2), probed distance ~0.00125).
		orphanVec := make([]float32, db.Opts.VectorDim)
		orphanVec[0] = 1
		orphanVec[2] = 0.05
		harness.Normalize(orphanVec)
		if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
			if _, err := q.ExecContext(ctx,
				"INSERT INTO "+harness.FTSTable+"(rowid, "+harness.FTSColumn+") VALUES (?, ?)",
				stage5OrphanRowid, "向量检索孤儿记录向量检索探针。"); err != nil {
				return err
			}
			_, err := q.ExecContext(ctx,
				"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (?, vec_f32(?))",
				stage5OrphanRowid, harness.EncodeVector(orphanVec))
			return err
		}); err != nil {
			t.Fatalf("insert orphan index rows: %v", err)
		}

		hits, rep, err := store.Search(ctx, db, store.Request{Query: stage5Query, Vector: e0},
			store.Options{TopK: 3, RRFK: stage5RRFK})
		if err == nil {
			t.Fatal("search with an orphan fused id returned nil error, want *store.OrphanError")
		}
		if rep == nil {
			t.Fatal("report is nil alongside the orphan error")
		}
		var orphanErr *store.OrphanError
		if !errors.As(err, &orphanErr) {
			t.Fatalf("err = %T (%v), want *store.OrphanError via errors.As", err, err)
		}
		if !slices.Equal(orphanErr.Orphans, []int64{stage5OrphanRowid}) {
			t.Errorf("OrphanError.Orphans = %v, want [%d]", orphanErr.Orphans, stage5OrphanRowid)
		}
		if !slices.Equal(rep.Orphans, []int64{stage5OrphanRowid}) {
			t.Errorf("Report.Orphans = %v, want [%d]", rep.Orphans, stage5OrphanRowid)
		}
		// The orphan counted into the totals but was NOT resolved.
		if rep.FTSHits != 3 || rep.VectorHits != 3 || rep.Fused != 4 {
			t.Errorf("report routes/fused = %d/%d/%d, want 3/3/4", rep.FTSHits, rep.VectorHits, rep.Fused)
		}
		if rep.MappingTotal != rep.Fused || rep.MappingTotal != 4 || rep.MappingResolved != 3 {
			t.Errorf("report mapping = total %d resolved %d, want total %d == fused 4 and resolved 3",
				rep.MappingTotal, rep.MappingResolved, rep.Fused)
		}

		// Independent recomputation of the fused order from raw route
		// outputs; the resolved hits must be the fused list minus the orphan,
		// same order, same scores — no gaps, no misalignment.
		ftsIDs, err := harness.FTSSearch(ctx, db, stage5FTSExpr, 3)
		if err != nil {
			t.Fatalf("raw FTS route: %v", err)
		}
		vecIDs, err := harness.VectorKNN(ctx, db, e0, 3)
		if err != nil {
			t.Fatalf("raw vector route: %v", err)
		}
		if !slices.Contains(ftsIDs, stage5OrphanRowid) || !slices.Contains(vecIDs, stage5OrphanRowid) {
			t.Fatalf("orphan row did not hit both routes: fts %v vec %v", ftsIDs, vecIDs)
		}
		ref, err := fusion.RRF([][]int64{vecIDs, ftsIDs}, fusion.WithK(stage5RRFK))
		if err != nil {
			t.Fatalf("test-side fusion.RRF: %v", err)
		}
		if len(ref) != 4 || ref[0].Key != stage5OrphanRowid {
			t.Fatalf("reference fusion = %v, want the orphan fused first", ref)
		}
		if len(hits) != 3 {
			t.Fatalf("resolved hits = %d, want the 3 non-orphan fused ids", len(hits))
		}
		for i, h := range hits {
			want := ref[i+1] // the orphan sits at reference position 0
			if h.SearchID != want.Key || h.Score != want.Score {
				t.Errorf("resolved hit %d = (id %d, %.18f), want the fused list minus the orphan: (id %d, %.18f)",
					i, h.SearchID, h.Score, want.Key, want.Score)
			}
			if h.Rank != i+2 {
				t.Errorf("resolved hit %d Rank = %d, want %d: the orphan keeps fused rank 1 and the other hits keep their true ranks",
					i, h.Rank, i+2)
			}
			if h.SearchID == stage5OrphanRowid {
				t.Errorf("orphan search_id %d leaked into the hits", stage5OrphanRowid)
			}
		}
		if got := stage5NodeOrder(hits); !slices.Equal(got, []string{"chunk:dual", "chunk:vec-only", "chunk:fts-only"}) {
			t.Errorf("resolved node order = %v, want [chunk:dual chunk:vec-only chunk:fts-only]", got)
		}
		// Nothing else was lost: every resolved hit hydrates completely.
		for _, h := range hits {
			if h.Context.ChunkID != h.NodeID || h.Context.DocumentID == "" || len(h.Context.Topics) != 1 {
				t.Errorf("resolved hit %s hydration incomplete: %+v", h.NodeID, h.Context)
			}
		}

		harness.Emit(t, report.Stage5, report.S5OrphansInjected, 1)
		harness.Emit(t, report.Stage5, report.S5OrphansDetected, len(orphanErr.Orphans))
		if orphanErr == nil || !slices.Equal(orphanErr.Orphans, rep.Orphans) {
			harness.EmitValue(t, report.Stage5, "orphan_error_reported", "fail: error and report disagree")
		} else {
			harness.EmitValue(t, report.Stage5, "orphan_error_reported", "pass")
		}
		// Deliberately NOT folded into the suite mapping aggregate: the
		// orphan case is the one place where precision < 1 by construction.
	})

	// ---- 6. Update reindex --------------------------------------------------
	s.runCase(t, []string{stage5AreaUpdate, stage5AreaHydration}, "update_reindex", func(t *testing.T) {
		ctx := context.Background()
		db, ids := stage5OpenAE3(t, ctx)
		e0 := stage5Unit(db.Opts.VectorDim, 0)
		req := store.Request{Query: stage5Query, Vector: e0}
		opts := store.Options{TopK: stage5AE3TopK, RRFK: stage5RRFK}

		// Baseline (identical corpus to the happy path): fts-only is FTS
		// rank 1 but OUTSIDE the vector Top-2 (orthogonal e1, distance 1.0).
		base, repBase, err := store.Search(ctx, db, req, opts)
		if err != nil {
			t.Fatalf("baseline search: %v", err)
		}
		if got := stage5NodeOrder(base); !slices.Equal(got, []string{"chunk:dual", "chunk:fts-only", "chunk:vec-only"}) {
			t.Fatalf("baseline order = %v, want the happy-path order", got)
		}
		if base[1].InVector || base[1].VectorRank != 0 {
			t.Errorf("baseline fts-only hit claims vector membership (%v/%d), want none", base[1].InVector, base[1].VectorRank)
		}
		s.addMapping(repBase.MappingTotal, repBase.MappingResolved)

		// Update the same chunk inside ONE write transaction: new text (the
		// query terms once each in a 12-token document), new vector just off
		// e0 (distance ~5e-5, inside the vector Top-2), new node properties.
		newText := "混合检索把向量召回与关键词召回统一成一路排序。"
		newVec := make([]float32, db.Opts.VectorDim)
		newVec[0] = 1
		newVec[2] = 0.01
		harness.Normalize(newVec)
		props, err := json.Marshal(map[string]any{harness.PropText: newText, harness.PropStatus: "published"})
		if err != nil {
			t.Fatalf("marshal properties: %v", err)
		}
		if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
			if _, err := q.ExecContext(ctx,
				"UPDATE "+harness.NodesTable+" SET properties = ? WHERE id = ?", string(props), "chunk:fts-only"); err != nil {
				return err
			}
			_, err := harness.UpdateSearchRow(ctx, q, ids["chunk:fts-only"], newText, newVec)
			return err
		}); err != nil {
			t.Fatalf("update chunk:fts-only: %v", err)
		}

		// Re-run: fts-only is now a BOTH-route hit and fuses to rank 1; the
		// hydrated text/status are the NEW values (a stale index or a stale
		// node row would fail here).
		hits, rep, err := store.Search(ctx, db, req, opts)
		if err != nil {
			t.Fatalf("post-update search: %v", err)
		}
		if got := stage5NodeOrder(hits); !slices.Equal(got, []string{"chunk:fts-only", "chunk:vec-only", "chunk:dual"}) {
			t.Fatalf("post-update order = %v, want [chunk:fts-only chunk:vec-only chunk:dual]", got)
		}
		top := hits[0]
		if !top.InFTS || top.FTSRank != 1 || !top.InVector || top.VectorRank != 2 {
			t.Errorf("post-update top hit route metadata = (InFTS %v/%d, InVector %v/%d), want (true/1, true/2)",
				top.InFTS, top.FTSRank, top.InVector, top.VectorRank)
		}
		if math.Abs(top.Score-(1.0/(stage5RRFK+1.0)+1.0/(stage5RRFK+2.0))) > 1e-9 {
			t.Errorf("post-update top fused score = %.18f, want 1/61 + 1/62 = %.18f", top.Score, 1.0/(stage5RRFK+1.0)+1.0/(stage5RRFK+2.0))
		}
		if top.Context.Text != newText || top.Context.Status != "published" {
			t.Errorf("post-update hydration = %q/%q, want the NEW values %q/published", top.Context.Text, top.Context.Status, newText)
		}
		if top.Context.DocumentID != "doc:keyword" || top.Context.Title != "关键词召回手册" {
			t.Errorf("post-update document = %s/%q, want the unchanged doc:keyword/关键词召回手册", top.Context.DocumentID, top.Context.Title)
		}
		// The displaced dual chunk dropped out of the vector Top-2.
		if hits[2].InVector || hits[2].VectorRank != 0 {
			t.Errorf("displaced dual hit still claims vector membership (%v/%d)", hits[2].InVector, hits[2].VectorRank)
		}
		s.addMapping(rep.MappingTotal, rep.MappingResolved)
	})

	// ---- 7. Scale mapping precision ----------------------------------------
	s.runCase(t, []string{stage5AreaScale, stage5AreaHydration}, "scale_mapping_precision", func(t *testing.T) {
		ctx := context.Background()
		db := harness.Open(t)
		dim := db.Opts.VectorDim
		chunks := harness.Scale(60, 2000)
		queries := harness.Scale(5, 20)

		// Deterministic corpus: every chunk carries exactly one rare term
		// (twice, so tf=2), its own document and topic, and its own random
		// unit vector from the fixed PCG stream.
		rows := make([]stage5ChunkRow, 0, chunks)
		rnd := harness.NewRand(stage5Seed)
		for i := 0; i < chunks; i++ {
			term := stage5ScaleTerms[i%len(stage5ScaleTerms)]
			rows = append(rows, stage5ChunkRow{
				nodeID: fmt.Sprintf("chunk:scale-%04d", i), docID: fmt.Sprintf("doc:scale-%04d", i),
				docTitle: fmt.Sprintf("规模文档%d", i), topicID: fmt.Sprintf("topic:scale-%04d", i),
				topicName: fmt.Sprintf("规模主题%d", i),
				text:      fmt.Sprintf("%s样本记录第%d条，%s观测数据已归档。", term, i, term),
				status:    "active",
				vector:    harness.UnitVector(rnd, dim),
			})
		}
		ids := stage5LoadCorpus(t, ctx, db, rows)

		// Every scale query: one rare term (real FTS hits) plus a random unit
		// vector (real KNN hits), full pipeline, mapping must be exact.
		precisionOK := true
		for qi := 0; qi < queries; qi++ {
			term := stage5ScaleTerms[qi%len(stage5ScaleTerms)]
			qvec := harness.UnitVector(harness.NewRand(stage5QuerySeed+uint64(qi)), dim)
			hits, rep, err := store.Search(ctx, db, store.Request{Query: term, Vector: qvec},
				store.Options{TopK: 10, RRFK: stage5RRFK})
			if err != nil {
				t.Fatalf("scale query %d: %v", qi, err)
			}
			if rep.FTSHits == 0 || rep.VectorHits == 0 {
				t.Errorf("scale query %d routes = %d/%d, want both routes non-empty", qi, rep.FTSHits, rep.VectorHits)
			}
			if rep.MappingTotal != rep.MappingResolved || len(rep.Orphans) != 0 {
				precisionOK = false
				t.Errorf("scale query %d mapping = %d/%d orphans %v, want exact resolution", qi, rep.MappingTotal, rep.MappingResolved, rep.Orphans)
			}
			if len(hits) != rep.Fused {
				t.Errorf("scale query %d returned %d hits for %d fused ids", qi, len(hits), rep.Fused)
			}
			for i, h := range hits {
				if h.Rank != i+1 {
					t.Errorf("scale query %d hit %d Rank = %d", qi, i, h.Rank)
				}
				if want, ok := ids[h.NodeID]; !ok || want != h.SearchID {
					precisionOK = false
					t.Errorf("scale query %d hit %s resolved to search_id %d, want %d", qi, h.NodeID, h.SearchID, want)
				}
				if h.Context.ChunkID != h.NodeID || h.Context.Text == "" || h.Context.DocumentID == "" || len(h.Context.Topics) != 1 {
					precisionOK = false
					t.Errorf("scale query %d hit %s hydration incomplete: %+v", qi, h.NodeID, h.Context)
				}
			}
			s.addMapping(rep.MappingTotal, rep.MappingResolved)
		}
		if !precisionOK {
			t.Errorf("scale mapping precision is not 1.0")
		}

		harness.Emit(t, report.Stage5, "scale_chunks", chunks)
		harness.Emit(t, report.Stage5, "scale_queries", queries)
	})

	// ---- Stage 5 metrics (emitted exactly once) -----------------------------

	// Every case must pass for status=pass; the status is computed from the
	// case results, never hard-coded.
	status := report.StatusPass
	if s.total != s.passed {
		status = report.StatusFail
	}

	precision := 1.0
	if s.mapTotal > 0 {
		precision = float64(s.mapResolved) / float64(s.mapTotal)
	}

	harness.EmitValue(t, report.Stage5, report.MMode, harness.Mode())
	harness.Emit(t, report.Stage5, report.S5MappingTotal, s.mapTotal)
	harness.Emit(t, report.Stage5, report.S5MappingResolved, s.mapResolved)
	harness.EmitValue(t, report.Stage5, report.S5MappingPrecision, strconv.FormatFloat(precision, 'f', 4, 64))
	harness.EmitValue(t, report.Stage5, report.S5HydrationStatus, s.areaStatus(stage5AreaHydration))
	harness.Emit(t, report.Stage5, report.S5EdgeCasesTotal, s.edgeTotal)
	harness.Emit(t, report.Stage5, report.S5EdgeCasesPassed, s.edgePassed)
	harness.EmitValue(t, report.Stage5, report.S5UpdateReindex, s.areaStatus(stage5AreaUpdate))

	// Documentation extras: the fixed knobs and observed mechanisms the
	// assertions above rely on.
	harness.EmitValue(t, report.Stage5, "fts_query_mode", "quoted_tokens_implicit_and")
	harness.EmitValue(t, report.Stage5, "fts_query_note",
		"the store derives the FTS5 MATCH expression from harness.Tokenize as double-quoted, space-joined tokens "+
			"("+stage5FTSExpr+" for 向量检索): quoted tokens form an implicit AND, while the raw multi-token bareword "+
			"would be an implicit PHRASE demanding adjacency; a query without word tokens skips the FTS route "+
			"(an empty expression is an fts5 syntax error)")
	harness.EmitValue(t, report.Stage5, "tie_break_note",
		"fusion.RRF breaks exact score ties on fmt.Sprint(key) compared as a string: the AE3 single-route tie at 1/61 "+
			"resolves search_id 2 (fts-only) before 3 (vec-only), and in general 10 sorts before 9 — the suite asserts the observed order")
	harness.Emit(t, report.Stage5, "corpus_chunks", len(stage5AE3Corpus(1024)))
	harness.Emit(t, report.Stage5, "cases_total", s.total)
	harness.Emit(t, report.Stage5, "cases_passed", s.passed)
	harness.EmitValue(t, report.Stage5, report.MStatus, status)
}
