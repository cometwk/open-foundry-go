// Package store implements the read side of the PoC retrieval pipeline: the
// end-to-end hybrid recall over the Chinese FTS5 index and the vec0 cosine
// index, reciprocal-rank fusion through gosqlite.org/fusion, the
// search_id -> node_id mapping against search_mapping, and the graph
// hydration of each hit's Document -> Chunk -> Topic context through one
// compiled cypher-sql-go query.
//
// Every step takes a harness.DBTX (pool, pinned connection or transaction),
// so the pipeline runs on the shared pool or inside a caller's transaction.
// The two recall routes run sequentially and every step holds a connection
// only for its own statement, so one Search never occupies more than one
// connection of the caller's pool while stage 7 drives it under concurrent
// readers.
//
// The behaviors relied on below were probed against the pinned libraries
// (gosqlite.org v0.14.0, cypher-sql-go v0.6.0) and are asserted by
// poc/stage5_hybrid_test.go:
//
//   - bm25(chunk_fts) is negative with smaller = better, so route order is
//     ORDER BY bm25(...) ascending; vec0 cosine distance is smaller = better.
//   - A multi-token bareword is an implicit PHRASE in FTS5 while
//     space-separated quoted tokens are an implicit AND, and an empty MATCH
//     expression is a syntax error — hence matchExpr quotes every
//     harness.Tokenize token and a token-less query skips the FTS route.
//   - fusion.RRF sums weight/(k + rank) per 1-indexed rank, sorts by
//     descending score and breaks ties on fmt.Sprint(key) as a string
//     (lexicographic for int64: "10" sorts before "9"). It validates no
//     input, so Fuse checks rank order and duplicate ids itself.
//   - The hydration query uses the shape
//     MATCH (c:Chunk) WHERE c.id IN $chunk_ids OPTIONAL MATCH ... — NOT the
//     plan's literal UNWIND form. Probed EXPLAIN QUERY PLAN evidence: the
//     IN-list shape drives the plan from the nodes primary key over the id
//     list (SEARCH c USING INDEX sqlite_autoindex_nodes_1 (id=?)) with
//     covering-index LEFT JOINs, while the literal UNWIND shape scans the
//     whole Document -> Chunk pattern (SEARCH d USING INDEX idx_nodes_kind)
//     and cross-joins json_each as the innermost loop. The OPTIONAL MATCHes
//     keep a chunk whose Document edge is missing in the result (NULL
//     document columns); an inner-join shape silently drops it.
//   - The $chunk_ids parameter must be bound as a JSON string document; a Go
//     slice fails in database/sql, and an empty JSON list returns zero rows
//     without error.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"gosqlite.org/fusion"

	cyphersql "github.com/vmikhailov/cypher-sql-go"

	"github.com/openfoundry/poc/internal/harness"
)

// Pipeline defaults and limits.
const (
	// DefaultTopK is the per-route depth used when Options.TopK is unset.
	DefaultTopK = 10
	// DefaultRRFK is the Cormack et al. (2009) RRF constant used when
	// Options.RRFK is unset.
	DefaultRRFK = 60.0
	// mapBatchSize bounds one search_mapping IN-list so the SQLite variable
	// limit can never be exceeded regardless of TopK.
	mapBatchSize = 500
)

// hydrationCypher is the compiled-once hydration query. Shape evidence (see
// package comment): the id-list filter on the Chunk primary key keeps the
// plan list-driven over covering-index LEFT JOINs, and OPTIONAL MATCH keeps
// a chunk whose Document edge is missing in the result with NULL document
// columns instead of silently dropping it. collect() returns JSON text
// ("[]" for an empty group, never NULL).
const hydrationCypher = "MATCH (c:Chunk) WHERE c.id IN $chunk_ids " +
	"OPTIONAL MATCH (d:Document)-[:HAS_CHUNK]->(c) " +
	"OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) " +
	"RETURN c.id, d.id, d.title, c.text, c.status, " +
	"collect(t.id) AS topics, collect(t.name) AS topic_names"

// hydrationOnce, hydrationCompiled and hydrationErr hold the hydration
// query compiled exactly once per process (sync.OnceValue cannot carry the
// compile error). The compiler is read-only and pure, so the compiled
// statement is shared and only the parameter binding is per call.
var (
	hydrationOnce     sync.Once
	hydrationCompiled *cyphersql.CompiledQuery
	hydrationErr      error
)

// hydrationQuery returns the compiled hydration query, compiling it on
// first use.
func hydrationQuery() (*cyphersql.CompiledQuery, error) {
	hydrationOnce.Do(func() {
		hydrationCompiled, hydrationErr = cyphersql.CompileWithParams(hydrationCypher, nil)
	})
	return hydrationCompiled, hydrationErr
}

// Candidate is one route hit: a search_id (FTS5 rowid = vec0 rowid =
// search_mapping key) with its route score. Route scores are "smaller is
// better" — bm25() is negative and cosine distance shrinks toward 0 — and a
// candidate slice is always in rank order: ascending score, rank 1 first.
type Candidate struct {
	SearchID int64
	Score    float64
}

// FTSRoute runs the raw FTS5 query: MATCH expr ordered by bm25(chunk_fts),
// at most k rowids. An empty expr returns no candidates without touching
// SQLite (an empty MATCH expression is an FTS5 syntax error, and a query
// without word tokens has nothing to match). k <= 0 behaves the same way.
func FTSRoute(ctx context.Context, q harness.DBTX, matchExpr string, k int) ([]Candidate, error) {
	if strings.TrimSpace(matchExpr) == "" || k <= 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx,
		"SELECT rowid, bm25("+harness.FTSTable+") FROM "+harness.FTSTable+
			" WHERE "+harness.FTSTable+" MATCH ? ORDER BY bm25("+harness.FTSTable+") LIMIT ?", matchExpr, k)
	if err != nil {
		return nil, fmt.Errorf("store: %s MATCH %q: %w", harness.FTSTable, matchExpr, err)
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var id int64
		var score float64
		if err := rows.Scan(&id, &score); err != nil {
			return nil, fmt.Errorf("store: %s scan: %w", harness.FTSTable, err)
		}
		out = append(out, Candidate{SearchID: id, Score: score})
	}
	return out, rows.Err()
}

// VectorRoute runs the raw vec0 cosine KNN query with the distance column,
// nearest first, at most k rowids. A nil or empty query vector returns no
// candidates without touching SQLite. A wrong-dimension vector is rejected
// by vec0 itself (stage 4 pins the error text).
func VectorRoute(ctx context.Context, q harness.DBTX, query []float32, k int) ([]Candidate, error) {
	if len(query) == 0 || k <= 0 {
		return nil, nil
	}
	rows, err := q.QueryContext(ctx,
		"SELECT rowid, distance FROM "+harness.VectorsTable+" WHERE "+harness.VectorColumn+
			" MATCH vec_f32(?) ORDER BY distance LIMIT ?", harness.EncodeVector(query), k)
	if err != nil {
		return nil, fmt.Errorf("store: %s KNN: %w", harness.VectorsTable, err)
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var id int64
		var distance float64
		if err := rows.Scan(&id, &distance); err != nil {
			return nil, fmt.Errorf("store: %s scan: %w", harness.VectorsTable, err)
		}
		out = append(out, Candidate{SearchID: id, Score: distance})
	}
	return out, rows.Err()
}

// Fuse validates the two ranked route outputs and fuses them with
// fusion.RRF. vector is the KNN slice and fts the bm25 slice; vector is
// passed to RRF first and fts second (with equal weights the order does not
// change the math, only which weight would attach to which slice).
//
// Validation is strict because fusion.RRF performs none: each slice must be
// in rank order (scores non-decreasing — equal adjacent scores are valid
// ties) and must not repeat a search_id (RRF would double-count the
// appearance). rrfK must be > 0; Search defaults it to DefaultRRFK. The
// returned candidates carry the fused RRF score in fused order.
func Fuse(vector, fts []Candidate, rrfK float64) ([]Candidate, error) {
	if rrfK <= 0 {
		return nil, fmt.Errorf("store.Fuse: rrfK = %v, want > 0", rrfK)
	}
	if err := validateRoute("vector", vector); err != nil {
		return nil, err
	}
	if err := validateRoute("fts", fts); err != nil {
		return nil, err
	}
	vectorIDs := make([]int64, len(vector))
	for i, c := range vector {
		vectorIDs[i] = c.SearchID
	}
	ftsIDs := make([]int64, len(fts))
	for i, c := range fts {
		ftsIDs[i] = c.SearchID
	}
	results, err := fusion.RRF([][]int64{vectorIDs, ftsIDs}, fusion.WithK(rrfK))
	if err != nil {
		return nil, fmt.Errorf("store.Fuse: %w", err)
	}
	out := make([]Candidate, len(results))
	for i, r := range results {
		out[i] = Candidate{SearchID: r.Key, Score: r.Score}
	}
	return out, nil
}

// validateRoute enforces the rank-order contract of one route slice: scores
// non-decreasing (best rank first) and no duplicate search_id.
func validateRoute(name string, route []Candidate) error {
	seen := make(map[int64]struct{}, len(route))
	for i, c := range route {
		if i > 0 && c.Score < route[i-1].Score {
			return fmt.Errorf("store.Fuse: %s candidates not in rank order at index %d: score %v after %v "+
				"(route scores are smaller-is-better and must be non-decreasing)", name, i, c.Score, route[i-1].Score)
		}
		if _, dup := seen[c.SearchID]; dup {
			return fmt.Errorf("store.Fuse: %s candidates contain duplicate search_id %d at index %d", name, c.SearchID, i)
		}
		seen[c.SearchID] = struct{}{}
	}
	return nil
}

// MapIDs resolves search_ids to node_ids through one batched query per
// mapBatchSize ids. The second return lists the requested ids that have no
// search_mapping row (orphans), sorted ascending — they are reported, never
// silently dropped. An empty request returns empty results without querying.
func MapIDs(ctx context.Context, q harness.DBTX, ids []int64) (map[int64]string, []int64, error) {
	if len(ids) == 0 {
		return map[int64]string{}, nil, nil
	}
	mapping := make(map[int64]string, len(ids))
	for start := 0; start < len(ids); start += mapBatchSize {
		batch := ids[start:min(start+mapBatchSize, len(ids))]
		placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(batch)), ", ")
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}
		rows, err := q.QueryContext(ctx, "SELECT search_id, node_id FROM "+harness.SearchMappingTable+
			" WHERE search_id IN ("+placeholders+")", args...)
		if err != nil {
			return nil, nil, fmt.Errorf("store: %s lookup: %w", harness.SearchMappingTable, err)
		}
		for rows.Next() {
			var id int64
			var nodeID string
			if err := rows.Scan(&id, &nodeID); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("store: %s scan: %w", harness.SearchMappingTable, err)
			}
			mapping[id] = nodeID
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("store: %s iterate: %w", harness.SearchMappingTable, err)
		}
		rows.Close()
	}
	var orphans []int64
	for _, id := range ids {
		if _, ok := mapping[id]; !ok {
			orphans = append(orphans, id)
		}
	}
	slices.Sort(orphans)
	return mapping, orphans, nil
}

// Topic is one hydrated ABOUT neighbor of a chunk.
type Topic struct {
	ID   string
	Name string
}

// Context is the hydrated graph context of one chunk. DocumentID and Title
// are empty when the chunk has no HAS_CHUNK Document edge (the OPTIONAL
// MATCH shape null-extends instead of dropping the row).
type Context struct {
	ChunkID    string
	Text       string
	Status     string
	DocumentID string
	Title      string
	Topics     []Topic
}

// Hydrate loads the Document -> Chunk -> Topic context for nodeIDs through
// the compiled shape-E Cypher query, binding the id list as one JSON string
// document (a Go slice is rejected by database/sql). The SQL rows come back
// in arbitrary order (the compiled query groups through a TEMP B-TREE), so
// the contexts are returned in nodeIDs order. Every requested id that the
// query does not return (it only matches nodes that exist) is reported as an
// error, never silently skipped. An empty request returns nil without
// querying.
func Hydrate(ctx context.Context, q harness.DBTX, nodeIDs []string) ([]Context, error) {
	if len(nodeIDs) == 0 {
		return nil, nil
	}
	compiled, err := hydrationQuery()
	if err != nil {
		return nil, fmt.Errorf("store: compile hydration query: %w", err)
	}
	jsonList, err := json.Marshal(nodeIDs)
	if err != nil {
		return nil, fmt.Errorf("store: marshal hydration id list: %w", err)
	}
	rows, err := q.QueryContext(ctx, compiled.SQL, sql.Named("chunk_ids", string(jsonList)))
	if err != nil {
		return nil, fmt.Errorf("store: hydration query: %w", err)
	}
	defer rows.Close()

	byChunk := make(map[string]Context, len(nodeIDs))
	for rows.Next() {
		var (
			chunkID         sql.NullString
			docID, docTitle sql.NullString
			text, status    sql.NullString
			topicsJSON      sql.NullString
			topicNamesJSON  sql.NullString
		)
		if err := rows.Scan(&chunkID, &docID, &docTitle, &text, &status, &topicsJSON, &topicNamesJSON); err != nil {
			return nil, fmt.Errorf("store: hydration scan: %w", err)
		}
		topics, err := parseTopics(topicsJSON.String, topicNamesJSON.String)
		if err != nil {
			return nil, err
		}
		byChunk[chunkID.String] = Context{
			ChunkID:    chunkID.String,
			Text:       text.String,
			Status:     status.String,
			DocumentID: docID.String,
			Title:      docTitle.String,
			Topics:     topics,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: hydration iterate: %w", err)
	}
	var missing []string
	for _, id := range nodeIDs {
		if _, ok := byChunk[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("store: hydration returned no row for %d of %d requested node ids: %s",
			len(missing), len(nodeIDs), strings.Join(missing, ", "))
	}
	out := make([]Context, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		out = append(out, byChunk[id])
	}
	return out, nil
}

// parseTopics pairs the collect(t.id) and collect(t.name) JSON arrays of one
// hydration row into Topics. Both aggregates filter NULLs on the same join
// rows, so a length mismatch means a topic node without a name property and
// is reported rather than mispaired.
func parseTopics(idsJSON, namesJSON string) ([]Topic, error) {
	var ids, names []string
	if err := json.Unmarshal([]byte(idsJSON), &ids); err != nil {
		return nil, fmt.Errorf("store: parse topics %q: %w", idsJSON, err)
	}
	if err := json.Unmarshal([]byte(namesJSON), &names); err != nil {
		return nil, fmt.Errorf("store: parse topic names %q: %w", namesJSON, err)
	}
	if len(ids) != len(names) {
		return nil, fmt.Errorf("store: hydration row pairs %d topic ids with %d topic names", len(ids), len(names))
	}
	topics := make([]Topic, len(ids))
	for i := range ids {
		topics[i] = Topic{ID: ids[i], Name: names[i]}
	}
	return topics, nil
}

// Request is a hybrid search input. Query feeds the FTS route (tokenized and
// rendered as an implicit AND of quoted tokens); Vector feeds the KNN route
// (nil or empty skips it). Both can be empty together, yielding no hits.
type Request struct {
	Query  string
	Vector []float32
}

// Options tunes Search. Zero values select the defaults (TopK DefaultTopK,
// RRFK DefaultRRFK, Limit unlimited); negative TopK, negative RRFK and
// negative Limit are errors.
type Options struct {
	// TopK is the depth of each route before fusion.
	TopK int
	// RRFK is the reciprocal-rank-fusion constant (Cormack et al. used 60).
	RRFK float64
	// Limit caps the fused result before mapping and hydration; 0 keeps
	// every fused candidate.
	Limit int
}

// Hit is one fused, mapped and hydrated result in fused order.
type Hit struct {
	// Rank is the 1-based position in fused order. Orphaned ids are left out
	// of the hits but keep their positions, so Rank is not always the slice
	// index + 1.
	Rank int
	// Score is the fused RRF score (larger = better).
	Score float64
	// SearchID is the fused search_id and NodeID its mapped chunk node id.
	SearchID int64
	NodeID   string
	// Context carries the hydrated Document -> Chunk -> Topic row.
	Context Context
	// InFTS / InVector report route membership with the 1-based rank inside
	// that route, 0 when the hit came only from the other route.
	InFTS      bool
	InVector   bool
	FTSRank    int
	VectorRank int
}

// Report is the pipeline telemetry of one Search call. Fused counts the
// fused candidates after the Options.Limit cut (the ids that entered
// mapping); MappingTotal equals Fused and MappingResolved the ids that had
// a search_mapping row; Orphans carries the unmapped ids (also reported
// through *OrphanError).
type Report struct {
	FTSHits         int
	VectorHits      int
	Fused           int
	MappingTotal    int
	MappingResolved int
	Orphans         []int64
}

// OrphanError reports fused search_ids without a search_mapping row.
// Search returns it while still returning the resolved hits and the report,
// so callers detect it with errors.As and decide whether the inconsistency
// is fatal; the pipeline itself never drops the orphan silently.
type OrphanError struct {
	Orphans []int64
}

// Error implements error with the orphan ids listed.
func (e *OrphanError) Error() string {
	return fmt.Sprintf("store: %d fused search_id(s) missing from search_mapping: %v", len(e.Orphans), e.Orphans)
}

// Search runs the whole pipeline: derive the FTS MATCH expression from
// req.Query, run the two routes sequentially at opts.TopK, fuse their
// ranked outputs with RRF, apply opts.Limit, map the fused search_ids to
// chunk node ids, hydrate the graph context, and restore the fused order in
// Go (the compiled hydration query returns rows in arbitrary order). The
// returned hits are in fused order, each at its true fused rank; fused ids
// without a search_mapping row are left out of the hits, counted in Report
// and returned as a *OrphanError alongside the resolved hits.
func Search(ctx context.Context, q harness.DBTX, req Request, opts Options) ([]Hit, *Report, error) {
	if opts.TopK < 0 {
		return nil, nil, fmt.Errorf("store.Search: TopK = %d, want >= 0", opts.TopK)
	}
	if opts.RRFK < 0 {
		return nil, nil, fmt.Errorf("store.Search: RRFK = %v, want >= 0", opts.RRFK)
	}
	if opts.Limit < 0 {
		return nil, nil, fmt.Errorf("store.Search: Limit = %d, want >= 0", opts.Limit)
	}
	topK, rrfK := opts.TopK, opts.RRFK
	if topK == 0 {
		topK = DefaultTopK
	}
	if rrfK == 0 {
		rrfK = DefaultRRFK
	}

	// FTS route: a query without word tokens would compile to an empty MATCH
	// expression — an FTS5 syntax error — so the route is skipped instead.
	expr := matchExpr(req.Query)
	fts, err := FTSRoute(ctx, q, expr, topK)
	if err != nil {
		return nil, nil, err
	}
	vector, err := VectorRoute(ctx, q, req.Vector, topK)
	if err != nil {
		return nil, nil, err
	}

	fused, err := Fuse(vector, fts, rrfK)
	if err != nil {
		return nil, nil, err
	}
	if opts.Limit > 0 && len(fused) > opts.Limit {
		fused = fused[:opts.Limit]
	}

	report := &Report{FTSHits: len(fts), VectorHits: len(vector), Fused: len(fused)}
	fusedIDs := make([]int64, len(fused))
	for i, c := range fused {
		fusedIDs[i] = c.SearchID
	}
	mapping, orphans, err := MapIDs(ctx, q, fusedIDs)
	if err != nil {
		return nil, nil, err
	}
	report.MappingTotal = len(fusedIDs)
	report.MappingResolved = len(mapping)
	report.Orphans = orphans

	nodeIDs := make([]string, 0, len(mapping))
	for _, c := range fused {
		if nodeID, ok := mapping[c.SearchID]; ok {
			nodeIDs = append(nodeIDs, nodeID)
		}
	}
	contexts, err := Hydrate(ctx, q, nodeIDs)
	if err != nil {
		return nil, report, err
	}
	byChunk := make(map[string]Context, len(contexts))
	for _, c := range contexts {
		byChunk[c.ChunkID] = c
	}

	// Route membership is read from the route slices themselves so the hits
	// do not depend on fusion internals for the rank fields.
	ftsRank := make(map[int64]int, len(fts))
	for i, c := range fts {
		ftsRank[c.SearchID] = i + 1
	}
	vectorRank := make(map[int64]int, len(vector))
	for i, c := range vector {
		vectorRank[c.SearchID] = i + 1
	}

	hits := make([]Hit, 0, len(fused))
	for i, c := range fused {
		nodeID, ok := mapping[c.SearchID]
		if !ok {
			continue // orphan: counted in Report and returned as *OrphanError
		}
		hit := Hit{
			Rank:       i + 1,
			Score:      c.Score,
			SearchID:   c.SearchID,
			NodeID:     nodeID,
			Context:    byChunk[nodeID],
			InFTS:      ftsRank[c.SearchID] > 0,
			InVector:   vectorRank[c.SearchID] > 0,
			FTSRank:    ftsRank[c.SearchID],
			VectorRank: vectorRank[c.SearchID],
		}
		hits = append(hits, hit)
	}
	if len(orphans) > 0 {
		return hits, report, &OrphanError{Orphans: orphans}
	}
	return hits, report, nil
}

// matchExpr renders the FTS5 MATCH expression for a raw query string: the
// harness.Tokenize tokens, each double-quoted (an embedded quote is escaped
// by doubling), joined by single spaces. Quoted tokens separated by spaces
// form an implicit AND; a bare multi-token string would be an implicit
// PHRASE and silently demand adjacency. An empty return means the query
// carries no word tokens and callers must skip the FTS route.
func matchExpr(query string) string {
	var quoted []string
	for _, tok := range harness.Tokenize(query) {
		quoted = append(quoted, `"`+strings.ReplaceAll(tok.Text, `"`, `""`)+`"`)
	}
	return strings.Join(quoted, " ")
}
