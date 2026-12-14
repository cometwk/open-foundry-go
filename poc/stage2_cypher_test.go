package poc

// Stage 2 of the PoC validation suite (requirements R3 + R5): a measured
// coverage matrix for the eight OpenCypher feature classes on cypher-sql-go
// v0.6.0 + gosqlite.org v0.14.0 under CGO_ENABLED=0, plus explicit probes of
// the compiler's known hard limits (*0.. rejection, unanchored var-length
// rejection, MaxPathTraversals truncation behavior).
//
// Every assertion below encodes behavior first observed with scratch probes
// against the pinned library versions (characterization-first). Where the
// observed behavior differs from vanilla OpenCypher semantics or from what
// the plan assumed, the comment states the observed evidence, and the feature
// class is classified limited/unsupported accordingly:
//
//   - Var-length anchoring: a match-level `WHERE a.id = ...` does NOT count as
//     an anchor (the anchor scorer only reads inline {id: ...} properties and
//     the query-level WHERE, which the parser almost never fills). The working
//     anchor form is an inline property map.
//   - UNWIND: the canonical `UNWIND $ids AS x MATCH (n) WHERE n.id = x` form
//     fails at execution with "no such column: x" — the compiler registers
//     unwind aliases only after MATCH clauses are compiled. Filters must live
//     in a top-level WHERE (after UNWIND) or a WITH clause.
//   - WITH: a second WITH stage filtering on an aggregate alias compiles the
//     aggregate into WHERE and SQLite rejects it ("misuse of aggregate").
//   - OPTIONAL MATCH: compiles to LEFT JOIN with the filter inside the ON
//     clause, so a filtered no-match null-extends once per pre-filter row.
//   - RETURN of a path variable (var-length or shortestPath) fails at
//     execution ("no such column: _r1"); only length(p) style expressions work.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	cyphersql "github.com/vmikhailov/cypher-sql-go"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
)

// stage2Queryer is the query surface shared by the pool (*harness.DB) and a
// pinned connection; stage 2 only reads through the pool.
type stage2Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// stage2Suite accumulates the per-case counters feeding cases_total /
// cases_passed and tracks which feature class failed, so the coverage status
// metric can be computed honestly: a failing case means the encoded behavior
// drifted and that class's measurement can no longer be trusted.
type stage2Suite struct {
	total  int
	passed int
	failed map[string]bool
}

func stage2NewSuite() *stage2Suite {
	return &stage2Suite{failed: map[string]bool{}}
}

// runCase wraps one asserted case (executed query or asserted error path) in a
// subtest and counts it whatever its outcome.
func (s *stage2Suite) runCase(t *testing.T, class, name string, fn func(t *testing.T)) {
	t.Helper()
	s.total++
	if ok := t.Run(name, fn); ok {
		s.passed++
	} else {
		s.failed[class] = true
	}
}

// stage2RowKey flattens one scanned row into a comparable key; NULL columns
// become "<null>" so optional-match rows compare against explicit values.
func stage2RowKey(row []any) string {
	parts := make([]string, len(row))
	for i, v := range row {
		if v == nil {
			parts[i] = "<null>"
		} else {
			parts[i] = fmt.Sprint(v)
		}
	}
	return strings.Join(parts, "|")
}

// stage2QueryRows executes a compiled-SQL query and returns raw scanned rows.
// Any execution error fails loudly: silence is what stage 2 must rule out.
func stage2QueryRows(t *testing.T, q stage2Queryer, query string, args ...any) [][]any {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("execute %q: %v", query, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns %q: %v", query, err)
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		out = append(out, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return out
}

// stage2QueryKeys returns the first column of each row as its comparable key.
func stage2QueryKeys(t *testing.T, q stage2Queryer, query string, args ...any) []string {
	t.Helper()
	rows := stage2QueryRows(t, q, query, args...)
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		keys = append(keys, stage2RowKey(r[:1]))
	}
	return keys
}

// stage2SameSet asserts got == want ignoring row order (duplicates are
// significant: path multiplicity is exactly what the diamond and cycle cases
// must observe). The compiled SQL carries no ORDER BY, so row order is
// plan-dependent.
func stage2SameSet(t *testing.T, what string, got, want []string) {
	t.Helper()
	gotSorted := slices.Clone(got)
	wantSorted := slices.Clone(want)
	slices.Sort(gotSorted)
	slices.Sort(wantSorted)
	if !slices.Equal(gotSorted, wantSorted) {
		t.Errorf("%s = %v, want %v", what, gotSorted, wantSorted)
	}
}

// stage2JSONArray unmarshals the JSON text collect()/pattern comprehensions
// return into a string slice. The array order follows the join plan, so
// callers must compare through stage2SameSet, not positionally.
func stage2JSONArray(t *testing.T, s string) []string {
	t.Helper()
	var arr []string
	if err := json.Unmarshal([]byte(s), &arr); err != nil {
		t.Fatalf("parse JSON array %q: %v", s, err)
	}
	return arr
}

// stage2HydrationKeys normalizes hydration rows (chunk id, collect(topics) JSON
// text) into "chunk|sorted,topics" keys so two query shapes compare as sets.
func stage2HydrationKeys(t *testing.T, rows [][]any) []string {
	t.Helper()
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		topics := stage2JSONArray(t, fmt.Sprint(r[1]))
		slices.Sort(topics)
		keys = append(keys, fmt.Sprint(r[0])+"|"+strings.Join(topics, ","))
	}
	return keys
}

func stage2MustCompile(t *testing.T, cypher string) *cyphersql.CompiledQuery {
	t.Helper()
	q, err := cyphersql.Compile(cypher)
	if err != nil {
		t.Fatalf("compile %q: %v", cypher, err)
	}
	return q
}

func stage2MustCompileParams(t *testing.T, cypher string, params map[string]any) *cyphersql.CompiledQuery {
	t.Helper()
	q, err := cyphersql.CompileWithParams(cypher, params)
	if err != nil {
		t.Fatalf("compile %q with params: %v", cypher, err)
	}
	return q
}

func stage2MustCompileSchema(t *testing.T, cypher string, cfg cyphersql.SchemaConfig) *cyphersql.CompiledQuery {
	t.Helper()
	q, err := cyphersql.CompileWithSchema(cypher, cfg)
	if err != nil {
		t.Fatalf("compile %q with schema: %v", cypher, err)
	}
	return q
}

// stage2CompileErr asserts that cypher is rejected at compile time with an
// error containing wantSub, and returns the observed error text for metrics.
func stage2CompileErr(t *testing.T, cypher, wantSub string) string {
	t.Helper()
	_, err := cyphersql.Compile(cypher)
	if err == nil {
		t.Fatalf("compile %q succeeded, want rejection containing %q", cypher, wantSub)
	}
	if !strings.Contains(err.Error(), wantSub) {
		t.Fatalf("compile %q error = %v, want it to contain %q", cypher, err, wantSub)
	}
	return err.Error()
}

// stage2ExecErr asserts that a compiled query fails at execution on gosqlite
// with an error containing wantSub, and returns the observed error text.
func stage2ExecErr(t *testing.T, q stage2Queryer, query, wantSub string, args ...any) string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), query, args...)
	if err == nil {
		rows.Close()
		t.Fatalf("execute %q succeeded, want failure containing %q", query, wantSub)
	}
	if !strings.Contains(err.Error(), wantSub) {
		t.Fatalf("execute %q error = %v, want it to contain %q", query, err, wantSub)
	}
	return err.Error()
}

// stage2WithCap copies base with a different MaxPathTraversals value
// (negative disables the cap entirely).
func stage2WithCap(base cyphersql.SchemaConfig, maxPathTraversals int) cyphersql.SchemaConfig {
	cfg := base
	cfg.MaxPathTraversals = maxPathTraversals
	return cfg
}

// stage2FeatureStatus is one measured row of the coverage matrix. The Status
// values below were measured with the probes behind the assertions in this
// file; a case failing means the observed behavior drifted and the whole
// measurement degrades to status=fail via the suite tracking.
type stage2FeatureStatus struct {
	Feature string
	Status  string
	Note    string
}

// stage2Matrix is the measured classification of the eight feature classes.
// supported = the class's standard valid queries compile and return exact
// hand-computed results; limited = works but with a material restriction a
// GraphRAG query author must know (named in the note); unsupported = the
// standard query fails to compile or returns wrong results.
var stage2Matrix = []stage2FeatureStatus{
	{
		Feature: report.S2FeatureMatch,
		Status:  report.CoverSupported,
		Note: "multi-type [:A|B], undirected -, incoming <- and diamond 2-hop compile to JOIN SQL and return exact hand-computed sets; " +
			"middle nodes of a diamond keep row multiplicity (kg->db via graphdb and via vec returns 2 rows)",
	},
	{
		Feature: report.S2FeatureOptionalMatch,
		Status:  report.CoverLimited,
		Note: "compiles to LEFT JOIN with the optional WHERE folded into the ON clause; no-match yields NULL-extended rows and count()=0, " +
			"but a filtered OPTIONAL MATCH null-extends once per pre-filter row (doc:kg, 3 chunks, 0 archived -> 3 NULL rows), " +
			"unlike Neo4j's single NULL row per outer row",
	},
	{
		Feature: report.S2FeatureWith,
		Status:  report.CoverLimited,
		Note: "single WITH aggregation + WHERE compiles to GROUP BY/HAVING and WITH project+filter+MATCH works, " +
			"but filtering an aggregate alias in a second WITH stage compiles the aggregate into WHERE and SQLite rejects it: " +
			"misuse of aggregate: COUNT()",
	},
	{
		Feature: report.S2FeatureUnwind,
		Status:  report.CoverLimited,
		Note: "UNWIND compiles to CROSS JOIN json_each; bare UNWIND and filters in a top-level WHERE or WITH clause work (alias.value), " +
			"but the canonical UNWIND alias referenced from a MATCH WHERE or inline {id: alias} compiles to a bare alias column and fails: " +
			"no such column: cid (the compiler registers unwind aliases only after MATCH clauses are processed)",
	},
	{
		Feature: report.S2FeatureVarLenPath,
		Status:  report.CoverLimited,
		Note: "fixed ranges, one-sided ranges, incoming, undirected and unbounded * execute with exact edge-simple path semantics and cycles " +
			"terminate via the trail check; but unbounded * silently stops at depth 10, only inline {id:...} properties anchor " +
			"(a match-level WHERE is ignored for anchoring), and RETURN of the path variable fails: no such column: _r1",
	},
	{
		Feature: report.S2FeatureAggregation,
		Status:  report.CoverSupported,
		Note: "count, collect, sum, avg, min, max and count(DISTINCT) return exact values; collect over an empty group returns [] JSON text; " +
			"avg comes back REAL, count/sum/min/max INTEGER",
	},
	{
		Feature: report.S2FeatureExists,
		Status:  report.CoverSupported,
		Note:    "EXISTS((a)-[:R]->(b)), bare path predicates and NOT EXISTS compile to correlated EXISTS subqueries with exact results",
	},
	{
		Feature: report.S2FeaturePatternCompr,
		Status:  report.CoverSupported,
		Note: "[(a)-[:R]->(b) | expr] compiles to a correlated json_group_array scalar subquery returning JSON text; zero matches return [] " +
			"(not NULL); the caller must unmarshal the JSON text",
	},
}

// TestStage2CypherCoverageMatrix is the R3 stage 2 entry: running it via
// `-run TestStage2CypherCoverageMatrix` exercises the whole stage standalone,
// with its own database, fixture and extension graphs, emitting the complete
// coverage matrix exactly once.
func TestStage2CypherCoverageMatrix(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)
	fx := harness.Fixture()
	if err := harness.LoadFixture(ctx, db, fx); err != nil {
		t.Fatalf("LoadFixture: %v", err)
	}

	// Extension graphs the feature cases need beyond the canonical fixture
	// (which already carries the RELATED_TO diamond kg->graphdb->db /
	// kg->vec->db and the 4-cycle kg->graphdb->db->tx->kg):
	//   - a 13-edge chain (unbounded * must stop at depth 10, explicit *1..13
	//     must reach the end),
	//   - a controlled fan-out tree with 84 variable-length paths (depths
	//     1..3) for the MaxPathTraversals truncation probe,
	//   - numeric probe nodes for sum/avg/min/max,
	//   - a document without chunks (clean OPTIONAL MATCH no-match),
	//   - a chunk without an ABOUT edge (NULL-hydration branch).
	// All writes go through plain SQL (Cypher is used read-only only).
	if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
		if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
			ID: "stage2:empty-doc", Kind: harness.KindDocument,
			Props: map[string]any{harness.PropTitle: "Stage 2 empty document"},
		}); err != nil {
			return err
		}
		if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
			ID: "chunk:stage2-orphan", Kind: harness.KindChunk,
			Props: map[string]any{harness.PropText: "阶段2孤立分块：没有任何 ABOUT 关系。", harness.PropStatus: "active"},
		}); err != nil {
			return err
		}
		if err := harness.InsertEdge(ctx, q, harness.Edge{
			From: "doc:kg", To: "chunk:stage2-orphan", Kind: harness.RelHasChunk,
		}); err != nil {
			return err
		}
		for i := 0; i <= 13; i++ {
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID: fmt.Sprintf("stage2:chain-%d", i), Kind: "Stage2Chain", Props: map[string]any{},
			}); err != nil {
				return err
			}
			if i > 0 {
				if err := harness.InsertEdge(ctx, q, harness.Edge{
					From: fmt.Sprintf("stage2:chain-%d", i-1), To: fmt.Sprintf("stage2:chain-%d", i), Kind: "CHAIN",
				}); err != nil {
					return err
				}
			}
		}
		if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
			ID: "stage2:fan-root", Kind: "Stage2Fan", Props: map[string]any{},
		}); err != nil {
			return err
		}
		for i := 1; i <= 4; i++ {
			c := fmt.Sprintf("stage2:fan-c%d", i)
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: c, Kind: "Stage2Fan", Props: map[string]any{}}); err != nil {
				return err
			}
			if err := harness.InsertEdge(ctx, q, harness.Edge{From: "stage2:fan-root", To: c, Kind: "FAN"}); err != nil {
				return err
			}
			for j := 1; j <= 4; j++ {
				d := fmt.Sprintf("stage2:fan-d%d%d", i, j)
				if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: d, Kind: "Stage2Fan", Props: map[string]any{}}); err != nil {
					return err
				}
				if err := harness.InsertEdge(ctx, q, harness.Edge{From: c, To: d, Kind: "FAN"}); err != nil {
					return err
				}
				for k := 1; k <= 4; k++ {
					e := fmt.Sprintf("stage2:fan-e%d%d%d", i, j, k)
					if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: e, Kind: "Stage2Fan", Props: map[string]any{}}); err != nil {
						return err
					}
					if err := harness.InsertEdge(ctx, q, harness.Edge{From: d, To: e, Kind: "FAN"}); err != nil {
						return err
					}
				}
			}
		}
		for i := 1; i <= 5; i++ {
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID:    fmt.Sprintf("stage2:num-%d", i),
				Kind:  "Stage2NumProbe",
				Props: map[string]any{"i": i},
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("write stage 2 extension graphs: %v", err)
	}

	harness.EmitEnv(ctx, t, db)

	s := stage2NewSuite()

	// Observed outcomes captured during the subtests and emitted as metrics at
	// the end, whatever the subtest verdicts were.
	var (
		starZeroOutcome   = "rejected"
		starZeroErr       string
		unanchoredOutcome = "rejected"
		unanchoredErr     string
		maxPathTruncation = "silent"
		maxPathNoteExtra  string
		unboundedMaxDepth = "10"
		shortestPathNote  string
	)

	// ---- Feature class 1: MATCH --------------------------------------------
	// Multi-type, undirected and incoming 1-hop patterns plus the diamond:
	// each compiles to plain JOIN SQL and must return the hand-computed set.

	multiTypeQ := stage2MustCompile(t,
		"MATCH (t:Topic)-[:RELATED_TO|HAS_CHUNK]->(m) WHERE t.id = $tid RETURN m.id")
	harness.EmitValue(t, report.Stage2, "generated_sql_match_multi_type", multiTypeQ.SQL)
	s.runCase(t, report.S2FeatureMatch, "match_multi_type_from_topic", func(t *testing.T) {
		got := stage2QueryKeys(t, db, multiTypeQ.SQL, sql.Named("tid", "topic:kg"))
		// topic:kg has two RELATED_TO edges and no HAS_CHUNK edges (only
		// documents own chunks), so exactly the two topic neighbors return.
		stage2SameSet(t, "multi-type neighbors of topic:kg", got,
			[]string{"topic:graphdb", "topic:vec"})
	})

	s.runCase(t, report.S2FeatureMatch, "match_undirected_one_hop", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (t:Topic)-[:RELATED_TO]-(m) WHERE t.id = 'topic:kg' RETURN m.id")
		got := stage2QueryKeys(t, db, q.SQL)
		// Undirected adds the incoming tx->kg edge: graphdb, vec and tx.
		stage2SameSet(t, "undirected neighbors of topic:kg", got,
			[]string{"topic:graphdb", "topic:vec", "topic:tx"})
	})

	s.runCase(t, report.S2FeatureMatch, "match_incoming_about", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (t:Topic)<-[:ABOUT]-(c:Chunk) WHERE t.id = $tid RETURN c.id")
		got := stage2QueryKeys(t, db, q.SQL, sql.Named("tid", "topic:kg"))
		stage2SameSet(t, "chunks about topic:kg", got,
			[]string{"chunk:kg-1", "chunk:kg-2"})
	})

	// Diamond multiplicity (traverse-nodes-edges-batch-hydration semantics: a
	// terminal reachable via two parallel paths appears twice — rows keep raw
	// row semantics, no dedup).
	s.runCase(t, report.S2FeatureMatch, "match_diamond_keeps_row_multiplicity", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO]->(m:Topic)-[:RELATED_TO]->(d {id:'topic:db'}) RETURN m.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "diamond middle nodes kg->db", got,
			[]string{"topic:graphdb", "topic:vec"})
	})

	s.runCase(t, report.S2FeatureMatch, "match_unknown_id_zero_rows", func(t *testing.T) {
		got := stage2QueryKeys(t, db, multiTypeQ.SQL, sql.Named("tid", "topic:missing"))
		if len(got) != 0 {
			t.Errorf("unknown topic id returned %v, want zero rows", got)
		}
	})

	// ---- Feature class 2: OPTIONAL MATCH ------------------------------------
	// Observed compile shape: LEFT JOIN with the optional WHERE folded into
	// the ON clause of the node join.

	optionalHitQ := stage2MustCompile(t,
		"MATCH (d:Document) WHERE d.id = $doc_id "+
			"OPTIONAL MATCH (d)-[:HAS_CHUNK]->(c:Chunk) "+
			"RETURN d.id, c.id")
	harness.EmitValue(t, report.Stage2, "generated_sql_optional_match", optionalHitQ.SQL)

	s.runCase(t, report.S2FeatureOptionalMatch, "optional_match_hit_returns_rows", func(t *testing.T) {
		got := stage2QueryRows(t, db, optionalHitQ.SQL, sql.Named("doc_id", "doc:kg"))
		keys := make([]string, 0, len(got))
		for _, r := range got {
			keys = append(keys, stage2RowKey(r))
		}
		// doc:kg owns chunk:kg-1, chunk:kg-2 and the stage 2 orphan chunk.
		stage2SameSet(t, "chunks of doc:kg", keys, []string{
			"doc:kg|chunk:kg-1", "doc:kg|chunk:kg-2", "doc:kg|chunk:stage2-orphan",
		})
	})

	s.runCase(t, report.S2FeatureOptionalMatch, "optional_match_no_match_single_null_row", func(t *testing.T) {
		// A document with no HAS_CHUNK edges at all: the LEFT JOIN misses and
		// exactly one NULL-extended row comes back — matching Cypher.
		got := stage2QueryRows(t, db, optionalHitQ.SQL, sql.Named("doc_id", "stage2:empty-doc"))
		if len(got) != 1 {
			t.Fatalf("empty doc OPTIONAL MATCH returned %d rows, want 1", len(got))
		}
		if key := stage2RowKey(got[0]); key != "stage2:empty-doc|<null>" {
			t.Errorf("row = %q, want stage2:empty-doc|<null>", key)
		}
	})

	s.runCase(t, report.S2FeatureOptionalMatch, "optional_match_no_match_count_zero", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (d:Document) WHERE d.id = 'stage2:empty-doc' "+
				"OPTIONAL MATCH (d)-[:HAS_CHUNK]->(c:Chunk) "+
				"RETURN d.id, count(c) AS n")
		rows := stage2QueryRows(t, db, q.SQL)
		if len(rows) != 1 {
			t.Fatalf("count query returned %d rows, want 1", len(rows))
		}
		if key := stage2RowKey(rows[0]); key != "stage2:empty-doc|0" {
			t.Errorf("count row = %q, want stage2:empty-doc|0 (count over NULL = 0)", key)
		}
	})

	s.runCase(t, report.S2FeatureOptionalMatch, "optional_match_filtered_no_match_null_multiplicity", func(t *testing.T) {
		// Observed divergence from Neo4j: the optional WHERE lands in the LEFT
		// JOIN ON clause of the *node* join, after the edge join already
		// produced one row per chunk. doc:kg has three chunks and none is
		// archived, so three NULL rows come back (Neo4j would return one).
		q := stage2MustCompile(t,
			"MATCH (d:Document) WHERE d.id = 'doc:kg' "+
				"OPTIONAL MATCH (d)-[:HAS_CHUNK]->(c:Chunk) WHERE c.status = 'archived' "+
				"RETURN d.id, c.id")
		got := stage2QueryRows(t, db, q.SQL)
		keys := make([]string, 0, len(got))
		for _, r := range got {
			keys = append(keys, stage2RowKey(r))
		}
		stage2SameSet(t, "filtered OPTIONAL MATCH no-match rows", keys, []string{
			"doc:kg|<null>", "doc:kg|<null>", "doc:kg|<null>",
		})
	})

	// ---- Feature class 3: WITH ----------------------------------------------

	s.runCase(t, report.S2FeatureWith, "with_aggregate_and_filter_becomes_having", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk) "+
				"WITH d, count(c) AS cnt WHERE cnt > 1 RETURN d.id, cnt")
		rows := stage2QueryRows(t, db, q.SQL)
		keys := make([]string, 0, len(rows))
		for _, r := range rows {
			keys = append(keys, stage2RowKey(r))
		}
		// doc:kg owns three chunks (kg-1, kg-2, orphan), the others two each.
		stage2SameSet(t, "documents with more than one chunk", keys, []string{
			"doc:kg|3", "doc:tx|2", "doc:vec|2",
		})
	})

	s.runCase(t, report.S2FeatureWith, "with_project_filter_and_rematch", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk) "+
				"WITH c WHERE c.status = 'active' "+
				"MATCH (c)-[:ABOUT]->(t:Topic) "+
				"RETURN c.id, t.id")
		rows := stage2QueryRows(t, db, q.SQL)
		got := make([]string, 0, len(rows))
		for _, r := range rows {
			got = append(got, stage2RowKey(r))
		}
		// The orphan chunk is active too but has no ABOUT edges, and the
		// trailing MATCH is an inner join, so it contributes no row.
		stage2SameSet(t, "active chunks rematched to topics", got, []string{
			"chunk:kg-1|topic:kg", "chunk:kg-1|topic:graphdb",
			"chunk:vec-1|topic:vec", "chunk:vec-2|topic:vec", "chunk:vec-2|topic:db",
			"chunk:tx-1|topic:tx", "chunk:tx-1|topic:db",
		})
	})

	s.runCase(t, report.S2FeatureWith, "with_order_by_aggregate", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (c:Chunk)-[:ABOUT]->(t:Topic) "+
				"WITH t, count(c) AS cs ORDER BY cs DESC RETURN t.id, cs")
		rows := stage2QueryRows(t, db, q.SQL)
		// Ordered comparison: all five topics appear, four tied at 2 chunks and
		// topic:graphdb last with 1 (tie order inside the run is plan-dependent).
		if len(rows) != 5 {
			t.Fatalf("WITH ORDER BY returned %d rows, want 5", len(rows))
		}
		counts := make([]string, 0, len(rows))
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			counts = append(counts, fmt.Sprint(r[1]))
			ids = append(ids, fmt.Sprint(r[0]))
		}
		wantCounts := []string{"2", "2", "2", "2", "1"}
		if !slices.Equal(counts, wantCounts) {
			t.Errorf("ordered counts = %v, want %v", counts, wantCounts)
		}
		stage2SameSet(t, "topics in WITH ORDER BY output", ids, []string{
			"topic:kg", "topic:graphdb", "topic:vec", "topic:db", "topic:tx",
		})
	})

	s.runCase(t, report.S2FeatureWith, "with_two_stage_aggregate_filter_fails", func(t *testing.T) {
		// Observed: the second WITH stage's filter on the aggregate alias
		// compiles into WHERE (not HAVING), and SQLite rejects aggregates in
		// WHERE. The single-stage form (case above) uses HAVING and works, so
		// the class is limited, not unsupported.
		q := stage2MustCompile(t,
			"MATCH (c:Chunk)-[:ABOUT]->(t:Topic) "+
				"WITH t, count(c) AS cs "+
				"WITH t, cs WHERE cs >= 2 "+
				"RETURN t.id, cs")
		stage2ExecErr(t, db, q.SQL, "misuse of aggregate: COUNT()")
	})

	// ---- Feature class 4: UNWIND --------------------------------------------
	// The compiler registers unwind aliases only after MATCH clauses are
	// compiled, so the alias is only usable in clauses compiled later:
	// RETURN items, a query-level WHERE (placed after UNWIND), and WITH clauses.

	unwindIDs := `["chunk:kg-1","chunk:stage2-orphan"]`

	s.runCase(t, report.S2FeatureUnwind, "unwind_bare_param_list", func(t *testing.T) {
		q := stage2MustCompile(t, "UNWIND $ids AS cid RETURN cid")
		got := stage2QueryKeys(t, db, q.SQL, sql.Named("ids", unwindIDs))
		stage2SameSet(t, "unwound ids", got, []string{"chunk:kg-1", "chunk:stage2-orphan"})
	})

	s.runCase(t, report.S2FeatureUnwind, "unwind_literal_list", func(t *testing.T) {
		q := stage2MustCompile(t, "UNWIND ['chunk:kg-1','chunk:stage2-orphan'] AS cid RETURN cid")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "unwound literal ids", got, []string{"chunk:kg-1", "chunk:stage2-orphan"})
	})

	// Working filter form: MATCH ... UNWIND ... <query-level WHERE>. The WHERE
	// after UNWIND parses as the query-level WHERE, which is compiled after
	// processUnwinds registered the alias, so it emits cid.value.
	unwindWhereQ := stage2MustCompile(t,
		"MATCH (c:Chunk) UNWIND $ids AS cid WHERE c.id = cid RETURN c.id")
	harness.EmitValue(t, report.Stage2, "generated_sql_unwind_where", unwindWhereQ.SQL)
	s.runCase(t, report.S2FeatureUnwind, "unwind_filter_via_query_level_where", func(t *testing.T) {
		got := stage2QueryKeys(t, db, unwindWhereQ.SQL, sql.Named("ids", unwindIDs))
		stage2SameSet(t, "chunks matched by unwound ids", got,
			[]string{"chunk:kg-1", "chunk:stage2-orphan"})
	})

	s.runCase(t, report.S2FeatureUnwind, "unwind_filter_via_with_clause", func(t *testing.T) {
		// UNWIND -> MATCH -> WITH (carrying the filter) also compiles after the
		// alias registration and works.
		q := stage2MustCompile(t,
			"UNWIND $ids AS cid MATCH (c:Chunk) WITH c, cid WHERE c.id = cid RETURN c.id")
		got := stage2QueryKeys(t, db, q.SQL, sql.Named("ids", unwindIDs))
		stage2SameSet(t, "chunks matched via WITH-carried unwind filter", got,
			[]string{"chunk:kg-1", "chunk:stage2-orphan"})
	})

	s.runCase(t, report.S2FeatureUnwind, "unwind_canonical_match_where_form_fails", func(t *testing.T) {
		// The form the plan's integration scenario assumed
		// (UNWIND $ids AS cid MATCH (c) WHERE c.id = cid) compiles but fails at
		// execution: the match-level WHERE is visited before the alias is
		// registered and emits a bare `cid` column reference.
		q := stage2MustCompile(t,
			"UNWIND $ids AS cid MATCH (c:Chunk) WHERE c.id = cid RETURN c.id")
		stage2ExecErr(t, db, q.SQL, "no such column: cid", sql.Named("ids", unwindIDs))
	})

	s.runCase(t, report.S2FeatureUnwind, "unwind_inline_property_form_fails", func(t *testing.T) {
		q := stage2MustCompile(t,
			"UNWIND $ids AS cid MATCH (c:Chunk {id: cid}) RETURN c.id")
		stage2ExecErr(t, db, q.SQL, "no such column: cid", sql.Named("ids", unwindIDs))
	})

	s.runCase(t, report.S2FeatureUnwind, "unwind_go_slice_bind_fails_loudly", func(t *testing.T) {
		// Same binding contract stage 1 measured for IN $ids: the list must be
		// a JSON text document. A Go slice fails in database/sql, loudly.
		q := stage2MustCompileParams(t,
			"UNWIND $ids AS cid MATCH (c:Chunk) WHERE c.id = cid RETURN c.id",
			map[string]any{"ids": []string{"chunk:kg-1"}})
		_, err := db.QueryContext(ctx, q.SQL, q.NamedArgs()...)
		if err == nil || !strings.Contains(err.Error(), "unsupported type []string") {
			t.Fatalf("slice bind error = %v, want it to mention unsupported type []string", err)
		}
	})

	// ---- Integration: UNWIND + OPTIONAL MATCH batch hydration ----------------
	// The stage 5 mixed-recall hydration shape: bind a batch of chunk ids and
	// hydrate each chunk's topics in one compiled query. Because the canonical
	// UNWIND->MATCH->WHERE form is broken (see above), the working shape puts
	// the OPTIONAL MATCH first and filters through the query-level WHERE.
	// Verified alternative: UNWIND -> MATCH -> WITH c, cid WHERE -> OPTIONAL MATCH
	// produces the identical rows.

	s.runCase(t, "integration", "integration_unwind_optional_match_hydration", func(t *testing.T) {
		q := stage2MustCompileParams(t,
			"MATCH (c:Chunk) "+
				"OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) "+
				"UNWIND $chunk_ids AS cid WHERE c.id = cid "+
				"RETURN c.id, collect(t.id) AS topics",
			map[string]any{"chunk_ids": unwindIDs})
		harness.EmitValue(t, report.Stage2, "generated_sql_unwind_hydration", q.SQL)
		rows := stage2QueryRows(t, db, q.SQL, q.NamedArgs()...)
		if len(rows) != 2 {
			t.Fatalf("hydration returned %d rows, want 2", len(rows))
		}
		byID := map[string]string{}
		for _, r := range rows {
			byID[fmt.Sprint(r[0])] = fmt.Sprint(r[1])
		}
		topicsKG1 := stage2JSONArray(t, byID["chunk:kg-1"])
		stage2SameSet(t, "topics of chunk:kg-1", topicsKG1,
			[]string{"topic:kg", "topic:graphdb"})
		// Observed: collect over an empty group returns the empty JSON array
		// "[]" (not SQL NULL), so the hydration caller can treat it uniformly.
		if got := byID["chunk:stage2-orphan"]; got != "[]" {
			t.Errorf("topics of orphan chunk = %q, want []", got)
		}

		// The WITH-carried variant must produce the identical result set.
		q2 := stage2MustCompileParams(t,
			"UNWIND $chunk_ids AS cid MATCH (c:Chunk) WITH c, cid WHERE c.id = cid "+
				"OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) "+
				"RETURN c.id, collect(t.id) AS topics",
			map[string]any{"chunk_ids": unwindIDs})
		rows2 := stage2QueryRows(t, db, q2.SQL, q2.NamedArgs()...)
		stage2SameSet(t, "WITH-carried hydration rows", stage2HydrationKeys(t, rows2), stage2HydrationKeys(t, rows))
	})

	// ---- Feature class 5: variable-length paths ------------------------------
	// Hand-computed over the fixture's RELATED_TO edges
	//   E1 kg->graphdb, E2 kg->vec, E3 graphdb->db, E4 vec->db, E5 db->tx, E6 tx->kg
	// The CTE walks edge-simple paths (the trail check forbids reusing one
	// directed edge inside a path) and preserves path multiplicity.

	varlenDiamondQ := stage2MustCompile(t,
		"MATCH (a {id:'topic:kg'})-[:RELATED_TO*1..2]->(b) RETURN b.id")
	harness.EmitValue(t, report.Stage2, "generated_sql_varlen_diamond", varlenDiamondQ.SQL)

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_fixed_1_2_diamond_multiplicity", func(t *testing.T) {
		got := stage2QueryKeys(t, db, varlenDiamondQ.SQL)
		// depth1: graphdb, vec; depth2: db via graphdb AND db via vec.
		stage2SameSet(t, "*1..2 endpoints from topic:kg", got,
			[]string{"topic:graphdb", "topic:vec", "topic:db", "topic:db"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_exact_2_2", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO*2..2]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "*2..2 endpoints", got, []string{"topic:db", "topic:db"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_upper_bound_only", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO*..3]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		// min defaults to 1: depths 1..3 -> graphdb, vec, db, db, tx, tx.
		stage2SameSet(t, "*..3 endpoints", got,
			[]string{"topic:graphdb", "topic:vec", "topic:db", "topic:db", "topic:tx", "topic:tx"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_lower_bound_only", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO*2..]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		// max defaults to 10; from depth 2 the walk also crosses the cycle and
		// returns to kg (depth 4), continues to vec/graphdb (depth 5) and db
		// (depth 6), where every outgoing edge is already in the trail.
		stage2SameSet(t, "*2.. endpoints", got, []string{
			"topic:db", "topic:db", "topic:tx", "topic:tx",
			"topic:kg", "topic:kg", "topic:vec", "topic:graphdb",
			"topic:db", "topic:db",
		})
	})

	// Unbounded * on the diamond+cycle graph: the trail check terminates the
	// recursion (no infinite loop) while preserving path multiplicity — the
	// walk even passes through the cycle back to kg and onward.
	s.runCase(t, report.S2FeatureVarLenPath, "varlen_unbounded_cycle_terminates", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO*]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "unbounded * endpoints from topic:kg", got, []string{
			"topic:graphdb", "topic:vec",
			"topic:db", "topic:db",
			"topic:tx", "topic:tx",
			"topic:kg", "topic:kg",
			"topic:vec", "topic:graphdb",
			"topic:db", "topic:db",
		})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_cycle_member_terminates", func(t *testing.T) {
		// Starting inside the 4-cycle: tx -> kg -> {graphdb, vec} -> db -> tx,
		// and the walk stops when the only outgoing edge (E6/E5) is already in
		// the trail. Seven paths, no hang (the -timeout would catch one).
		// *1..10 is what an unbounded * resolves to (see the chain case below).
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:tx'})-[:RELATED_TO*1..10]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "*1..10 endpoints from topic:tx", got, []string{
			"topic:kg", "topic:graphdb", "topic:vec",
			"topic:db", "topic:db", "topic:tx", "topic:tx",
		})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_target_filter_keeps_multiplicity", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO*1..10]->(b) WHERE b.id = 'topic:db' RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		// db is reachable at depth 2 via both diamond arms and at depth 6 via
		// both full-cycle walks: four rows.
		stage2SameSet(t, "paths ending at topic:db", got,
			[]string{"topic:db", "topic:db", "topic:db", "topic:db"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_incoming_direction", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:db'})<-[:RELATED_TO*1..2]-(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		// Walking upstream from db: graphdb and vec at depth 1, kg twice at depth 2.
		stage2SameSet(t, "upstream endpoints", got,
			[]string{"topic:graphdb", "topic:vec", "topic:kg", "topic:kg"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_target_anchored_backward_seed", func(t *testing.T) {
		// Anchor on the TARGET node: the compiler seeds the recursion from db
		// and walks upstream. Same endpoint multiset as the incoming form.
		q := stage2MustCompile(t,
			"MATCH (a)-[:RELATED_TO*1..2]->(b {id:'topic:db'}) RETURN a.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "backward-seeded start nodes", got,
			[]string{"topic:graphdb", "topic:vec", "topic:kg", "topic:kg"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_undirected", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'topic:kg'})-[:RELATED_TO*1..2]-(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		// The undirected CTE expands the edge table with reversed copies, so
		// the walk can also traverse an edge backwards: depth 1 = graphdb, vec,
		// tx (via reversed tx->kg); depth 2 = db three times (via E3, E4 and
		// the reversed E5 db->tx). Edge reuse inside one path stays forbidden.
		stage2SameSet(t, "undirected *1..2 endpoints", got,
			[]string{"topic:graphdb", "topic:vec", "topic:tx", "topic:db", "topic:db", "topic:db"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_param_anchored_inline_property", func(t *testing.T) {
		// Anchoring works with a bound parameter in the inline property map:
		// the id property is what the anchor scorer needs, not a literal.
		q := stage2MustCompileParams(t,
			"MATCH (a {id:$start})-[:RELATED_TO*1..2]->(b) RETURN b.id",
			map[string]any{"start": "topic:kg"})
		got := stage2QueryKeys(t, db, q.SQL, q.NamedArgs()...)
		stage2SameSet(t, "param-anchored *1..2 endpoints", got,
			[]string{"topic:graphdb", "topic:vec", "topic:db", "topic:db"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_length_p_reports_hop_depth", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH p=(a {id:'topic:kg'})-[:RELATED_TO*1..2]->(b) RETURN b.id, length(p) AS hops")
		rows := stage2QueryRows(t, db, q.SQL)
		keys := make([]string, 0, len(rows))
		for _, r := range rows {
			keys = append(keys, stage2RowKey(r))
		}
		stage2SameSet(t, "length(p) per path", keys, []string{
			"topic:graphdb|1", "topic:vec|1", "topic:db|2", "topic:db|2",
		})
	})

	// Unbounded * stops at the library's default 10-hop maximum: nodes beyond
	// depth 10 on the 13-edge chain are silently missing from the result.
	var chainUnreachable []string
	for i := 11; i <= 13; i++ {
		chainUnreachable = append(chainUnreachable, fmt.Sprintf("stage2:chain-%d", i))
	}
	chainCapped := []string{
		"stage2:chain-1", "stage2:chain-2", "stage2:chain-3", "stage2:chain-4", "stage2:chain-5",
		"stage2:chain-6", "stage2:chain-7", "stage2:chain-8", "stage2:chain-9", "stage2:chain-10",
	}
	s.runCase(t, report.S2FeatureVarLenPath, "varlen_unbounded_stops_at_default_depth_10", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'stage2:chain-0'})-[:CHAIN*]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "unbounded * on a 13-edge chain", got, chainCapped)
		for _, missing := range chainUnreachable {
			if slices.Contains(got, missing) {
				t.Errorf("unbounded * returned %s beyond the depth-10 default", missing)
			}
		}
	})

	s.runCase(t, report.S2FeatureVarLenPath, "varlen_explicit_range_reaches_full_chain", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (a {id:'stage2:chain-0'})-[:CHAIN*1..13]->(b) RETURN b.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "*1..13 endpoints", got, []string{
			"stage2:chain-1", "stage2:chain-2", "stage2:chain-3", "stage2:chain-4",
			"stage2:chain-5", "stage2:chain-6", "stage2:chain-7", "stage2:chain-8",
			"stage2:chain-9", "stage2:chain-10", "stage2:chain-11", "stage2:chain-12",
			"stage2:chain-13",
		})
	})

	// shortestPath: compiles to a min-depth recursive CTE. length(p) works and
	// returns one row per minimum-depth path; the path object itself is not
	// projectable.
	s.runCase(t, report.S2FeatureVarLenPath, "shortestpath_returns_one_row_per_min_depth_path", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH p = shortestPath((a {id:'topic:kg'})-[:RELATED_TO*1..6]->(b {id:'topic:db'})) RETURN length(p) AS l")
		got := stage2QueryKeys(t, db, q.SQL)
		// The plan hint expected NULL-ish behavior without relationship
		// filters; observed instead: typed shortestPath works via inline
		// anchors and returns BOTH diamond routes (length 2, no dedupe).
		stage2SameSet(t, "shortestPath lengths kg->db", got, []string{"2", "2"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "shortestpath_without_rel_types", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH p = shortestPath((a {id:'topic:kg'})-[*]->(b {id:'topic:db'})) RETURN length(p) AS l")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "shortestPath without relationship types", got, []string{"2", "2"})
	})

	s.runCase(t, report.S2FeatureVarLenPath, "shortestpath_unreachable_zero_rows", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH p = shortestPath((a {id:'topic:kg'})-[:RELATED_TO*1..6]->(b {id:'topic:nowhere'})) RETURN length(p) AS l")
		got := stage2QueryKeys(t, db, q.SQL)
		// Observed: zero rows (not one row with NULL length).
		if len(got) != 0 {
			t.Errorf("unreachable shortestPath returned %v, want zero rows", got)
		}
	})

	s.runCase(t, report.S2FeatureVarLenPath, "shortestpath_and_varlen_path_projection_fails", func(t *testing.T) {
		// Observed: RETURN p compiles the path variable to a bare CTE alias
		// reference and fails at execution for plain var-length and
		// shortestPath alike. Callers must use length(p)-style expressions.
		q := stage2MustCompile(t,
			"MATCH p=(a {id:'topic:kg'})-[:RELATED_TO*1..2]->(b) RETURN b.id, p")
		stage2ExecErr(t, db, q.SQL, "no such column: _r1")
	})
	shortestPathNote = "shortestPath compiles to a min-depth recursive CTE; length(p) returns one row per minimum-depth path " +
		"(diamond kg->db: two rows of length 2, no dedupe); an unreachable target returns zero rows; " +
		"projecting the path object itself (RETURN p) fails at execution: no such column: _r1"

	// ---- Hard limit 1: *0.. zero-hop lower bound -----------------------------

	s.runCase(t, report.S2FeatureVarLenPath, "hard_limit_star_zero_lower_bound_rejected", func(t *testing.T) {
		errText := stage2CompileErr(t,
			"MATCH (a:Topic)-[:RELATED_TO*0..2]->(b) WHERE a.id = 'topic:kg' RETURN b.id",
			"0-hop variable-length relationships (*0..) are not yet supported")
		starZeroErr = errText
		starZeroOutcome = "rejected"
	})

	// ---- Hard limit 2: unanchored var-length traversal -----------------------

	s.runCase(t, report.S2FeatureVarLenPath, "hard_limit_unanchored_varlen_rejected", func(t *testing.T) {
		errText := stage2CompileErr(t,
			"MATCH (a:Topic)-[:RELATED_TO*1..3]->(b:Topic) RETURN b.id LIMIT 5",
			"variable-length traversal requires an anchored start or target node")
		unanchoredErr = errText
		unanchoredOutcome = "rejected"
	})

	s.runCase(t, report.S2FeatureVarLenPath, "hard_limit_match_where_is_not_an_anchor", func(t *testing.T) {
		// Characterization surprise: the plan assumed `WHERE a.id = $id`
		// anchors a var-length traversal. Observed: the parser attaches WHERE
		// to the MATCH clause, but the anchor scorer only reads the query-level
		// WHERE and inline {id: ...} property maps, so this compiles to the
		// same rejection even though the WHERE would filter one node.
		errText := stage2CompileErr(t,
			"MATCH (a:Topic)-[:RELATED_TO*1..3]->(b) WHERE a.id = 'topic:kg' RETURN b.id",
			"variable-length traversal requires an anchored start or target node")
		unanchoredErr = errText
	})

	// ---- Hard limit 3: MaxPathTraversals truncation probe --------------------
	// The cap is applied as (SELECT * FROM _vlN LIMIT cap) around the recursive
	// CTE, before the join, so it silently drops CTE rows (SQLite processes
	// recursive CTEs as a FIFO queue: the capped result is a breadth-first
	// prefix). Overflow probe per the traverse/hydration pattern: ask one row
	// beyond the cap and compare against an uncapped run; a result sitting
	// exactly at the cap is the truncation signal.

	fanCypher := "MATCH (a {id:'stage2:fan-root'})-[:FAN*1..3]->(x) RETURN x.id"
	var depthLE2 []string // 4 + 16 = 20 paths of depth 1..2
	for i := 1; i <= 4; i++ {
		depthLE2 = append(depthLE2, fmt.Sprintf("stage2:fan-c%d", i))
		for j := 1; j <= 4; j++ {
			depthLE2 = append(depthLE2, fmt.Sprintf("stage2:fan-d%d%d", i, j))
		}
	}
	var fanFull []string // 4 + 16 + 64 = 84 paths of depth 1..3
	fanFull = append(fanFull, depthLE2...)
	for i := 1; i <= 4; i++ {
		for j := 1; j <= 4; j++ {
			for k := 1; k <= 4; k++ {
				fanFull = append(fanFull, fmt.Sprintf("stage2:fan-e%d%d%d", i, j, k))
			}
		}
	}

	schema := db.Opts.Schema()

	s.runCase(t, report.S2FeatureVarLenPath, "max_path_traversals_cap_20_truncates_to_bfs_prefix", func(t *testing.T) {
		q := stage2MustCompileSchema(t, fanCypher, stage2WithCap(schema, 20))
		harness.EmitValue(t, report.Stage2, "generated_sql_varlen_cap_probe", q.SQL)
		got := stage2QueryKeys(t, db, q.SQL)
		if len(got) != 20 {
			t.Fatalf("capped result has %d rows, want exactly the cap 20", len(got))
		}
		// Observed: the capped result is exactly the depth<=2 prefix of the
		// full 84-path result; no error, no marker, deep rows silently gone.
		stage2SameSet(t, "capped fan-out result", got, depthLE2)
		if maxPathTruncation == "silent" {
			maxPathTruncation = "detected"
		}
	})

	s.runCase(t, report.S2FeatureVarLenPath, "max_path_traversals_cap_21_admits_one_deep_path", func(t *testing.T) {
		q := stage2MustCompileSchema(t, fanCypher, stage2WithCap(schema, 21))
		got := stage2QueryKeys(t, db, q.SQL)
		if len(got) != 21 {
			t.Fatalf("cap-21 result has %d rows, want exactly 21", len(got))
		}
		// One more row of budget admits exactly one depth-3 path — the count
		// tracks the cap, not the graph.
		if !slices.Contains(got, "stage2:fan-e111") {
			t.Errorf("cap-21 result should already contain the first depth-3 path, got %v", got)
		}
	})

	s.runCase(t, report.S2FeatureVarLenPath, "max_path_traversals_uncapped_full_result", func(t *testing.T) {
		// cap 1000 and cap -1 (disabled) both return the complete 84-path set;
		// this comparison is what makes the cap-20 truncation detectable.
		for _, cap := range []int{1000, -1} {
			q := stage2MustCompileSchema(t, fanCypher, stage2WithCap(schema, cap))
			got := stage2QueryKeys(t, db, q.SQL)
			stage2SameSet(t, fmt.Sprintf("fan-out result with cap %d", cap), got, fanFull)
		}
	})

	s.runCase(t, report.S2FeatureVarLenPath, "max_path_traversals_default_not_reached_at_fixture_scale", func(t *testing.T) {
		// Plain Compile uses the default cap of 50000: every fixture-scale
		// var-length query in this stage stays far below it, so the cap is a
		// large-graph guardrail, not a fixture-visible limit.
		q := stage2MustCompile(t, fanCypher)
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "fan-out result with default cap", got, fanFull)
	})
	maxPathNoteExtra = fmt.Sprintf(
		"fan-out probe: %d full paths, cap 20 -> exactly 20 rows (BFS prefix, deep rows silently dropped, no error or marker); "+
			"detection requires re-running with a larger or disabled cap and comparing", len(fanFull))

	// ---- Feature class 6: aggregations ---------------------------------------

	s.runCase(t, report.S2FeatureAggregation, "aggregation_grouped_count_and_collect", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (c:Chunk)-[:ABOUT]->(t:Topic) "+
				"RETURN t.id, count(c) AS cs, collect(c.id) AS ids")
		rows := stage2QueryRows(t, db, q.SQL)
		if len(rows) != 5 {
			t.Fatalf("grouped aggregation returned %d rows, want 5", len(rows))
		}
		type group struct {
			count string
			ids   []string
		}
		want := map[string]group{
			"topic:kg":      {"2", []string{"chunk:kg-1", "chunk:kg-2"}},
			"topic:graphdb": {"1", []string{"chunk:kg-1"}},
			"topic:vec":     {"2", []string{"chunk:vec-1", "chunk:vec-2"}},
			"topic:db":      {"2", []string{"chunk:vec-2", "chunk:tx-1"}},
			"topic:tx":      {"2", []string{"chunk:tx-1", "chunk:tx-2"}},
		}
		got := map[string]group{}
		for _, r := range rows {
			got[fmt.Sprint(r[0])] = group{count: fmt.Sprint(r[1]), ids: stage2JSONArray(t, fmt.Sprint(r[2]))}
		}
		for id, w := range want {
			g, ok := got[id]
			if !ok {
				t.Errorf("missing group %s in %v", id, got)
				continue
			}
			if g.count != w.count {
				t.Errorf("group %s count = %s, want %s", id, g.count, w.count)
			}
			stage2SameSet(t, "collect for "+id, g.ids, w.ids)
		}
	})

	s.runCase(t, report.S2FeatureAggregation, "aggregation_global_count_and_collect", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (n:Chunk) RETURN count(n) AS n, collect(n.id) AS ids")
		rows := stage2QueryRows(t, db, q.SQL)
		if len(rows) != 1 {
			t.Fatalf("global aggregation returned %d rows, want 1", len(rows))
		}
		if count := fmt.Sprint(rows[0][0]); count != "7" {
			t.Errorf("chunk count = %s, want 7 (6 fixture chunks + stage 2 orphan)", count)
		}
		ids := stage2JSONArray(t, fmt.Sprint(rows[0][1]))
		stage2SameSet(t, "collected chunk ids", ids, []string{
			"chunk:kg-1", "chunk:kg-2", "chunk:vec-1", "chunk:vec-2",
			"chunk:tx-1", "chunk:tx-2", "chunk:stage2-orphan",
		})
	})

	s.runCase(t, report.S2FeatureAggregation, "aggregation_numeric_sum_avg_min_max", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (n:Stage2NumProbe) RETURN count(n) AS n, sum(n.i) AS s, avg(n.i) AS a, min(n.i) AS mn, max(n.i) AS mx")
		var n, sum, mn, mx int64
		var avg float64
		if err := db.QueryRowContext(ctx, q.SQL).Scan(&n, &sum, &avg, &mn, &mx); err != nil {
			t.Fatalf("scan numeric aggregation: %v", err)
		}
		// Observed scan types: count/sum/min/max INTEGER (int64), avg REAL
		// (float64); JSON-extracted numbers compare numerically.
		if n != 5 || sum != 15 || avg != 3 || mn != 1 || mx != 5 {
			t.Errorf("numeric aggregation = n=%d sum=%d avg=%v min=%d max=%d, want 5/15/3/1/5", n, sum, avg, mn, mx)
		}
	})

	s.runCase(t, report.S2FeatureAggregation, "aggregation_count_distinct", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (:Chunk)-[:ABOUT]->(t:Topic) RETURN count(DISTINCT t.id) AS n")
		rows := stage2QueryRows(t, db, q.SQL)
		if len(rows) != 1 || fmt.Sprint(rows[0][0]) != "5" {
			t.Errorf("count(DISTINCT t.id) = %v, want [5]", rows)
		}
	})

	s.runCase(t, report.S2FeatureAggregation, "aggregation_sum_of_boolean_expression", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (c:Chunk) RETURN c.status, count(c) AS n, sum(c.status = 'active') AS active")
		rows := stage2QueryRows(t, db, q.SQL)
		got := map[string]string{}
		for _, r := range rows {
			got[fmt.Sprint(r[0])] = fmt.Sprint(r[1]) + "|" + fmt.Sprint(r[2])
		}
		// Observed: sum() over a boolean expression yields 1/0 integers.
		if got["active"] != "5|5" || got["draft"] != "2|0" {
			t.Errorf("status groups = %v, want map[active:5|5 draft:2|0]", got)
		}
	})

	// ---- Feature class 7: EXISTS ---------------------------------------------

	existsQ := stage2MustCompile(t,
		"MATCH (d:Document) WHERE EXISTS((d)-[:HAS_CHUNK]->(:Chunk)) RETURN d.id")
	harness.EmitValue(t, report.Stage2, "generated_sql_exists", existsQ.SQL)
	s.runCase(t, report.S2FeatureExists, "exists_pattern_filters_documents", func(t *testing.T) {
		got := stage2QueryKeys(t, db, existsQ.SQL)
		// The stage 2 empty document has no HAS_CHUNK edges and must drop out.
		stage2SameSet(t, "documents with chunks", got, []string{"doc:kg", "doc:tx", "doc:vec"})
	})

	s.runCase(t, report.S2FeatureExists, "exists_bare_path_predicate", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (d:Document) WHERE (d)-[:HAS_CHUNK]->(:Chunk) RETURN d.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "bare path predicate", got, []string{"doc:kg", "doc:tx", "doc:vec"})
	})

	s.runCase(t, report.S2FeatureExists, "exists_negated_finds_orphan_chunk", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (c:Chunk) WHERE NOT EXISTS((c)-[:ABOUT]->(:Topic)) RETURN c.id")
		got := stage2QueryKeys(t, db, q.SQL)
		stage2SameSet(t, "chunks without topics", got, []string{"chunk:stage2-orphan"})
	})

	// ---- Feature class 8: pattern comprehension -------------------------------

	patCompQ := stage2MustCompile(t,
		"MATCH (d:Document) WHERE d.id = 'doc:kg' RETURN [(d)-[:HAS_CHUNK]->(c:Chunk) | c.id] AS ids")
	harness.EmitValue(t, report.Stage2, "generated_sql_pattern_comprehension", patCompQ.SQL)
	s.runCase(t, report.S2FeaturePatternCompr, "pattern_comprehension_returns_json_array_text", func(t *testing.T) {
		got := stage2QueryKeys(t, db, patCompQ.SQL)
		if len(got) != 1 {
			t.Fatalf("pattern comprehension returned %d rows, want 1", len(got))
		}
		ids := stage2JSONArray(t, got[0])
		// Array order follows the join plan; compare as a set.
		stage2SameSet(t, "comprehended chunk ids of doc:kg", ids,
			[]string{"chunk:kg-1", "chunk:kg-2", "chunk:stage2-orphan"})
	})

	s.runCase(t, report.S2FeaturePatternCompr, "pattern_comprehension_with_filter", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (d:Document) WHERE d.id = 'doc:kg' "+
				"RETURN [(d)-[:HAS_CHUNK]->(c:Chunk) WHERE c.status = 'draft' | c.id] AS ids")
		got := stage2QueryKeys(t, db, q.SQL)
		ids := stage2JSONArray(t, got[0])
		stage2SameSet(t, "draft chunks of doc:kg", ids, []string{"chunk:kg-2"})
	})

	s.runCase(t, report.S2FeaturePatternCompr, "pattern_comprehension_empty_returns_empty_array", func(t *testing.T) {
		q := stage2MustCompile(t,
			"MATCH (d:Document) WHERE d.id = 'doc:kg' "+
				"RETURN [(d)-[:HAS_CHUNK]->(c:Chunk) WHERE c.status = 'archived' | c.id] AS ids")
		got := stage2QueryKeys(t, db, q.SQL)
		// Observed: json_group_array over zero surviving rows returns the JSON
		// text "[]", not SQL NULL — callers can unmarshal unconditionally.
		if len(got) != 1 || got[0] != "[]" {
			t.Errorf("empty comprehension = %v, want [[]]", got)
		}
	})

	// ---- Stage 2 metrics ------------------------------------------------------
	// The matrix below is a measured outcome, not a test verdict: the test
	// fails only where observed behavior contradicts the encoded behavior
	// (tracked per class by the suite). status is pass when all eight classes
	// are supported, limited when the matrix was fully measured but at least
	// one class is limited/unsupported, fail only when a class could not be
	// determined because its cases failed.

	var supported, limited, unsupported int
	for _, f := range stage2Matrix {
		harness.EmitValue(t, report.Stage2, f.Feature, f.Status)
		harness.EmitValue(t, report.Stage2, f.Feature+report.S2FeatureNoteSuffix, f.Note)
		switch f.Status {
		case report.CoverSupported:
			supported++
		case report.CoverLimited:
			limited++
		case report.CoverUnsupported:
			unsupported++
		}
	}
	if supported+limited+unsupported != len(report.S2Features) {
		t.Fatalf("stage 2 matrix covers %d classes, want %d", supported+limited+unsupported, len(report.S2Features))
	}

	// Observed behavior of the compiler's known hard limits. The rejections
	// were asserted by the hard-limit cases above; the outcomes emitted here
	// are what those cases measured.
	harness.EmitValue(t, report.Stage2, report.S2LimitStarZeroLowerBound, starZeroOutcome)
	harness.EmitValue(t, report.Stage2, "limit_star_zero_lower_bound_error", starZeroErr)
	harness.EmitValue(t, report.Stage2, report.S2LimitUnanchoredVarLen, unanchoredOutcome)
	harness.EmitValue(t, report.Stage2, "limit_unanchored_varlen_error", unanchoredErr)
	harness.EmitValue(t, report.Stage2, report.S2MaxPathTruncation, maxPathTruncation)
	harness.EmitValue(t, report.Stage2, "max_path_traversals_note",
		"cap applied as (SELECT * FROM _vlN LIMIT cap) around the recursive CTE before the join; "+maxPathNoteExtra+
			"; a caller holding only the capped result cannot tell it apart from a complete one")
	harness.EmitValue(t, report.Stage2, "varlen_default_max_depth", unboundedMaxDepth)
	harness.EmitValue(t, report.Stage2, "shortestpath_note", shortestPathNote)

	status := report.StatusPass
	if len(s.failed) > 0 {
		// At least one class's observed behavior contradicted the encoded
		// behavior: the matrix is no longer trustworthy for this run.
		status = report.StatusFail
	} else if limited > 0 || unsupported > 0 {
		status = report.StatusLimited
	}

	harness.EmitValue(t, report.Stage2, report.MMode, harness.Mode())
	harness.Emit(t, report.Stage2, report.S2FeaturesSupported, supported)
	harness.Emit(t, report.Stage2, report.S2FeaturesLimited, limited)
	harness.Emit(t, report.Stage2, report.S2FeaturesUnsupported, unsupported)
	harness.Emit(t, report.Stage2, report.S2CasesTotal, s.total)
	harness.Emit(t, report.Stage2, report.S2CasesPassed, s.passed)
	harness.EmitValue(t, report.Stage2, report.MStatus, status)
}
