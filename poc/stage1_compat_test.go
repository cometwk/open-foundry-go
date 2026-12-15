package poc

// Stage 1 of the PoC validation suite (requirements R3 + R4): the SQL that
// cypher-sql-go v0.6.0 compiles must execute directly, with bound parameters,
// on the very database gosqlite.org v0.14.0 initialized, and the fixture graph
// written through SQL must come back through compiled Cypher queries.
//
// Every assertion below encodes behavior that was first observed with a
// scratch probe against the pinned library versions; comments cite the
// observed evidence where it differs from what one might assume from the
// plan or from vanilla Cypher semantics.

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	cyphersql "github.com/vmikhailov/cypher-sql-go"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
)

// TestStage1CompatAndParamBinding is the R3 stage 1 entry: running it via
// `-run TestStage1CompatAndParamBinding` exercises the whole stage standalone,
// with its own database and fixture.

// Scenario categories: compat covers "compile + execute on the shared DB",
// binding covers "parameter kinds and bind styles". They map onto the two
// stage 1 status metrics.
const (
	stage1CatCompat  = "compat"
	stage1CatBinding = "binding"
)

// stage1Suite accumulates the per-execution counters that feed the
// queries_total / queries_passed metrics and tracks which category failed so
// the status metrics can be computed honestly at the end of the run.
type stage1Suite struct {
	total       int
	passed      int
	compatFail  bool
	bindingFail bool
}

// runCase wraps one compiled-and-executed query case in a subtest and counts
// it, whatever its outcome: expected-error cases (a bind that must fail
// loudly) count as executed query cases too, because their outcome is
// asserted.
func (s *stage1Suite) runCase(t *testing.T, category, name string, fn func(t *testing.T)) {
	t.Helper()
	s.total++
	if ok := t.Run(name, fn); ok {
		s.passed++
	} else if category == stage1CatCompat {
		s.compatFail = true
	} else {
		s.bindingFail = true
	}
}

// runCheck wraps a compile-only check (never executed against SQLite). The
// queries_total metric counts "compiled-and-executed" cases, so compile-time
// error checks must not inflate it — but a failure still marks the category.
func (s *stage1Suite) runCheck(t *testing.T, category, name string, fn func(t *testing.T)) {
	t.Helper()
	if ok := t.Run(name, fn); !ok {
		if category == stage1CatCompat {
			s.compatFail = true
		} else {
			s.bindingFail = true
		}
	}
}

// stage1MustCompile compiles cypher under the default schema.
func stage1MustCompile(t *testing.T, cypher string) *cyphersql.CompiledQuery {
	return mustCompileAction(t, "compile", cypher, nil, cyphersql.DefaultSchemaConfig())
}

// stage1MustCompileParams compiles cypher with initial parameters.
func stage1MustCompileParams(t *testing.T, cypher string, params map[string]any) *cyphersql.CompiledQuery {
	return mustCompileAction(t, "compile with params", cypher, params, cyphersql.DefaultSchemaConfig())
}

// stage1QueryFlatten runs query through q and flattens every row to one
// string via scan. q may be the pool (*harness.DB) or a pinned physical
// connection (*sql.Conn): the cross-connection visibility case must read
// through a connection that is provably not the one the write transaction
// used. Any execution error fails the case loudly — silence is exactly what
// stage 1 must rule out.
func stage1QueryFlatten(t *testing.T, q harness.DBTX, query string, scan func(*sql.Rows) (string, error), args ...any) []string {
	t.Helper()
	rows, err := q.QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatalf("execute %q: %v", query, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %q: %v", query, err)
	}
	return out
}

// stage1QueryStrings executes a compiled-SQL query returning one text column.
func stage1QueryStrings(t *testing.T, q harness.DBTX, query string, args ...any) []string {
	t.Helper()
	return stage1QueryFlatten(t, q, query, func(rows *sql.Rows) (string, error) {
		var v string
		return v, rows.Scan(&v)
	}, args...)
}

// stage1QueryTriples executes a query returning the (d.id, c.id, t.id) triple
// and flattens each row to "d|c|t" so sets of rows compare as sets.
func stage1QueryTriples(t *testing.T, q harness.DBTX, query string, args ...any) []string {
	t.Helper()
	return stage1QueryFlatten(t, q, query, func(rows *sql.Rows) (string, error) {
		var d, c, tp string
		if err := rows.Scan(&d, &c, &tp); err != nil {
			return "", err
		}
		return d + "|" + c + "|" + tp, nil
	}, args...)
}

// stage1SameSet asserts got == want ignoring row order: the compiled SQL
// carries no ORDER BY, so SQLite's row order is plan-dependent (observed:
// the IN-list probe returned rows in a different order than the input list).
func stage1SameSet(t *testing.T, what string, got, want []string) {
	t.Helper()
	gotSorted := slices.Clone(got)
	wantSorted := slices.Clone(want)
	slices.Sort(gotSorted)
	slices.Sort(wantSorted)
	if !slices.Equal(gotSorted, wantSorted) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

// stage1ExpectedTriples derives the expected (doc, chunk, topic) rows of one
// document straight from the fixture, so the assertion cannot drift from the
// canonical graph.
func stage1ExpectedTriples(fx harness.FixtureData, docID string) []string {
	for _, d := range fx.Documents {
		if d.ID != docID {
			continue
		}
		var out []string
		for _, c := range d.Chunks {
			for _, tp := range c.Topics {
				out = append(out, d.ID+"|"+c.ID+"|"+tp)
			}
		}
		return out
	}
	return nil
}

func TestStage1CompatAndParamBinding(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)
	fx := harness.Fixture()
	if err := harness.LoadFixture(ctx, db, fx); err != nil {
		t.Fatalf("LoadFixture: %v", err)
	}

	// Two typed probe nodes give the numeric / boolean / null parameter kinds
	// real data to match against — the canonical fixture's JSON properties are
	// all strings. b=true and b=false both exist so a false bind is
	// distinguishable from a silent zero-hit.
	// All writes go through plain SQL (Cypher is used read-only only).
	err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
		if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
			ID:   "stage1:props",
			Kind: "Stage1Probe",
			Props: map[string]any{
				"i": 42, "f": 1.5, "b": true, "z": nil,
			},
		}); err != nil {
			return err
		}
		if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
			ID:   "stage1:props-alt",
			Kind: "Stage1Probe",
			Props: map[string]any{
				"i": 7, "f": 2.25, "b": false, "z": nil,
			},
		}); err != nil {
			return err
		}
		// id == title on purpose: the parameter-reuse case needs a value that
		// satisfies both a column comparison and a json_extract comparison at
		// the same time, which proves one bound value reached both occurrences.
		return harness.InsertNode(ctx, q, db.Opts, harness.Node{
			ID:   "doc:reuse-probe",
			Kind: harness.KindDocument,
			Props: map[string]any{
				harness.PropTitle: "doc:reuse-probe",
			},
		})
	})
	if err != nil {
		t.Fatalf("write probe nodes: %v", err)
	}

	harness.EmitEnv(ctx, t, db)

	var suite stage1Suite

	// ---- Happy path: Document -> Chunk -> Topic with $doc_id ---------------

	// Observed compile shape (probe): $doc_id becomes the SQLite named
	// placeholder @doc_id; a bare Compile records no values, so Params and
	// NamedArgs() are empty and the caller must bind sql.Named itself.
	tripleQuery := "MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk)-[:ABOUT]->(t:Topic) " +
		"WHERE d.id = $doc_id RETURN d.id, c.id, t.id"
	tripleQ := stage1MustCompile(t, tripleQuery)
	suite.runCheck(t, stage1CatCompat, "compiled_sql_shape_triples", func(t *testing.T) {
		if !strings.Contains(tripleQ.SQL, "@doc_id") || strings.Contains(tripleQ.SQL, "$doc_id") {
			t.Errorf("compiled SQL should use @doc_id, got: %s", tripleQ.SQL)
		}
		for _, fragment := range []string{"JOIN edges", "'HAS_CHUNK'", "'ABOUT'", "'Topic'", "d.kind = 'Document'"} {
			if !strings.Contains(tripleQ.SQL, fragment) {
				t.Errorf("compiled SQL missing %q: %s", fragment, tripleQ.SQL)
			}
		}
		if len(tripleQ.NamedArgs()) != 0 {
			t.Errorf("bare Compile left %d NamedArgs, want 0 (params must be bound by the caller)", len(tripleQ.NamedArgs()))
		}
		if len(tripleQ.ParamOrder) != 1 || tripleQ.ParamOrder[0] != "doc_id" {
			t.Errorf("ParamOrder = %v, want [doc_id]", tripleQ.ParamOrder)
		}
	})
	harness.EmitValue(t, report.Stage1, "generated_sql_triples", tripleQ.SQL)

	for _, docID := range []string{"doc:kg", "doc:vec", "doc:tx"} {
		want := stage1ExpectedTriples(fx, docID)
		suite.runCase(t, stage1CatCompat, "happy_path_manual_bind_"+strings.ReplaceAll(docID, ":", "_"),
			func(t *testing.T) {
				got := stage1QueryTriples(t, db, tripleQ.SQL, sql.Named("doc_id", docID))
				stage1SameSet(t, "triples for "+docID, got, want)
			})
	}

	// Same query compiled with CompileWithParams: the value travels inside
	// NamedArgs() and binds without any caller-side sql.Named.
	suite.runCase(t, stage1CatCompat, "happy_path_namedargs_doc_kg", func(t *testing.T) {
		qp := stage1MustCompileParams(t, tripleQuery, map[string]any{"doc_id": "doc:kg"})
		args := qp.NamedArgs()
		if len(args) != 1 {
			t.Fatalf("NamedArgs = %d entries, want 1", len(args))
		}
		got := stage1QueryTriples(t, db, qp.SQL, args...)
		stage1SameSet(t, "triples for doc:kg (NamedArgs)", got, stage1ExpectedTriples(fx, "doc:kg"))
	})

	// Empty result set: an id that exists nowhere must return zero rows
	// without any error — a miss is data, not a failure.
	suite.runCase(t, stage1CatCompat, "empty_result_set_unknown_doc", func(t *testing.T) {
		got := stage1QueryTriples(t, db, tripleQ.SQL, sql.Named("doc_id", "doc:missing"))
		if len(got) != 0 {
			t.Errorf("unknown doc id returned %v, want zero rows", got)
		}
	})

	// ---- Parameter reuse: one $param in several WHERE conditions -----------

	// Reuse probe: $v appears twice — once against the id column, once against
	// the json_extract-ed title. Only doc:reuse-probe (id == title) satisfies
	// both, so a non-empty result proves the single bind value reached both
	// occurrences with no positional shift. This is the guard motivated by
	// docs/solutions/design-patterns/mysql-fulltext-search-and-eq-only-filter.md:
	// a mis-aligned repeated binding silently zeroes out results.
	reuseQuery := "MATCH (d:Document) WHERE d.id = $v AND d.title = $v RETURN d.id"
	reuseQ := stage1MustCompile(t, reuseQuery)
	suite.runCheck(t, stage1CatCompat, "compiled_sql_shape_param_reuse", func(t *testing.T) {
		if got := strings.Count(reuseQ.SQL, "@v"); got != 2 {
			t.Errorf("reuse query SQL contains @v %d times, want 2: %s", got, reuseQ.SQL)
		}
	})
	harness.EmitValue(t, report.Stage1, "generated_sql_param_reuse", reuseQ.SQL)

	suite.runCase(t, stage1CatCompat, "param_reuse_same_value_matches", func(t *testing.T) {
		got := stage1QueryStrings(t, db, reuseQ.SQL, sql.Named("v", "doc:reuse-probe"))
		stage1SameSet(t, "reused param matches both occurrences", got, []string{"doc:reuse-probe"})
	})
	suite.runCase(t, stage1CatCompat, "param_reuse_value_matching_only_one_side_misses", func(t *testing.T) {
		// 知识图谱入门 is doc:kg's title but no node id, so if both occurrences
		// really received the same value the result must be empty.
		got := stage1QueryStrings(t, db, reuseQ.SQL, sql.Named("v", "知识图谱入门"))
		if len(got) != 0 {
			t.Errorf("title-only value returned %v, want zero rows", got)
		}
	})

	// Two distinct params in one WHERE: correct rows with the intended
	// binding, and — recorded as a finding — a silently empty result when the
	// call site swaps the two named values. Named binding by key makes the
	// swap impossible through NamedArgs(), but a hand-written bind call can
	// still do it, and SQLite answers with zero rows instead of an error.
	twoParamQuery := "MATCH (t:Topic) WHERE t.id = $tid AND t.name = $name RETURN t.id"
	twoParamQ := stage1MustCompile(t, twoParamQuery)
	suite.runCheck(t, stage1CatCompat, "compiled_sql_shape_two_params", func(t *testing.T) {
		if !strings.Contains(twoParamQ.SQL, "json_extract(t.properties, '$.name')") {
			t.Errorf("name should compile to json_extract: %s", twoParamQ.SQL)
		}
	})
	harness.EmitValue(t, report.Stage1, "generated_sql_two_params", twoParamQ.SQL)

	suite.runCase(t, stage1CatCompat, "two_params_bind_exactly", func(t *testing.T) {
		got := stage1QueryStrings(t, db, twoParamQ.SQL,
			sql.Named("tid", "topic:kg"), sql.Named("name", "知识图谱"))
		stage1SameSet(t, "two distinct params", got, []string{"topic:kg"})
	})
	suite.runCase(t, stage1CatCompat, "two_params_swapped_bind_silently_zeroes", func(t *testing.T) {
		got := stage1QueryStrings(t, db, twoParamQ.SQL,
			sql.Named("tid", "知识图谱"), sql.Named("name", "topic:kg"))
		if len(got) != 0 {
			t.Errorf("swapped bind values returned %v, want zero rows", got)
		}
		harness.EmitValue(t, report.Stage1, "param_binding_swap_note",
			"swapped named values at the call site return zero rows silently; no driver or compiler error")
	})

	// ---- Chinese UTF-8 string parameter ------------------------------------

	utf8Query := "MATCH (t:Topic) WHERE t.name = $name RETURN t.id"
	utf8Q := stage1MustCompile(t, utf8Query)
	harness.EmitValue(t, report.Stage1, "generated_sql_utf8_filter", utf8Q.SQL)

	suite.runCase(t, stage1CatBinding, "kind_string_namedargs_chinese", func(t *testing.T) {
		qp := stage1MustCompileParams(t, utf8Query, map[string]any{"name": "知识图谱"})
		got := stage1QueryStrings(t, db, qp.SQL, qp.NamedArgs()...)
		stage1SameSet(t, "Chinese name filter", got, []string{"topic:kg"})
	})
	suite.runCase(t, stage1CatBinding, "kind_string_manual_bind_chinese", func(t *testing.T) {
		got := stage1QueryStrings(t, db, utf8Q.SQL, sql.Named("name", "知识图谱"))
		stage1SameSet(t, "Chinese name filter (manual bind)", got, []string{"topic:kg"})
	})
	suite.runCase(t, stage1CatBinding, "kind_string_equality_is_exact_no_prefix", func(t *testing.T) {
		got := stage1QueryStrings(t, db, utf8Q.SQL, sql.Named("name", "知识"))
		if len(got) != 0 {
			t.Errorf("prefix value %q matched %v, want zero rows (equality, not LIKE)", "知识", got)
		}
	})
	// Lossless round trip: the value stored by InsertNode through json.Marshal
	// must come back byte-identical through json_extract and the driver.
	suite.runCase(t, stage1CatCompat, "utf8_roundtrip_return_name", func(t *testing.T) {
		backQ := stage1MustCompile(t, "MATCH (t:Topic) WHERE t.id = $tid RETURN t.name")
		got := stage1QueryStrings(t, db, backQ.SQL, sql.Named("tid", "topic:kg"))
		if len(got) != 1 || got[0] != "知识图谱" {
			t.Errorf("returned name = %q, want exactly 知识图谱", got)
		}
		harness.EmitValue(t, report.Stage1, "utf8_status", "pass: Chinese property stored via JSON and read via json_extract round-trips losslessly")
	})

	// ---- Parameter kinds against typed JSON properties ---------------------
	// Every kind compiles to `json_extract(...) = @v` and is executed
	// end-to-end. Probe-verified facts encoded below:
	//   - int/float/bool binds match their JSON values (json_extract returns
	//     INTEGER/REAL for numbers and 1/0 for booleans),
	//   - SQLite compares numerically across INTEGER/REAL: float64(42) matches
	//     the JSON integer 42,
	//   - a null bind always compares false: silent zero rows, never an error,
	//   - a value of the wrong Go type (string "42" against an integer
	//     property) also silently zeroes: TEXT never equals INTEGER.
	kindsSQL := "MATCH (n:Stage1Probe) WHERE n.i = $v RETURN n.id"
	kindsQ := stage1MustCompile(t, kindsSQL)
	suite.runCheck(t, stage1CatBinding, "compiled_sql_shape_param_kinds", func(t *testing.T) {
		if !strings.Contains(kindsQ.SQL, "json_extract(n.properties, '$.i') = @v") {
			t.Errorf("numeric property should compile to json_extract = @v: %s", kindsQ.SQL)
		}
	})
	harness.EmitValue(t, report.Stage1, "generated_sql_param_kinds", kindsQ.SQL)

	suite.runCase(t, stage1CatBinding, "kind_int_int64", func(t *testing.T) {
		qp := stage1MustCompileParams(t, kindsSQL, map[string]any{"v": int64(42)})
		got := stage1QueryStrings(t, db, qp.SQL, qp.NamedArgs()...)
		stage1SameSet(t, "int64(42) bind", got, []string{"stage1:props"})
	})
	suite.runCase(t, stage1CatBinding, "kind_int_go_int", func(t *testing.T) {
		qp := stage1MustCompileParams(t, kindsSQL, map[string]any{"v": 42})
		got := stage1QueryStrings(t, db, qp.SQL, qp.NamedArgs()...)
		stage1SameSet(t, "Go int 42 bind", got, []string{"stage1:props"})
	})
	suite.runCase(t, stage1CatBinding, "kind_int_via_float64_matches_integer_json", func(t *testing.T) {
		qp := stage1MustCompileParams(t, kindsSQL, map[string]any{"v": 42.0})
		got := stage1QueryStrings(t, db, qp.SQL, qp.NamedArgs()...)
		stage1SameSet(t, "float64(42) against JSON integer", got, []string{"stage1:props"})
		harness.EmitValue(t, report.Stage1, "param_kind_numeric_note",
			"numeric binds compare by SQLite value across storage classes: float64(42) matched the JSON integer 42")
	})
	suite.runCase(t, stage1CatBinding, "kind_float_float64", func(t *testing.T) {
		fq := stage1MustCompileParams(t, "MATCH (n:Stage1Probe) WHERE n.f = $v RETURN n.id", map[string]any{"v": 2.25})
		got := stage1QueryStrings(t, db, fq.SQL, fq.NamedArgs()...)
		stage1SameSet(t, "float64(2.25) bind", got, []string{"stage1:props-alt"})
	})
	suite.runCase(t, stage1CatBinding, "kind_bool_true", func(t *testing.T) {
		bq := stage1MustCompileParams(t, "MATCH (n:Stage1Probe) WHERE n.b = $v RETURN n.id", map[string]any{"v": true})
		got := stage1QueryStrings(t, db, bq.SQL, bq.NamedArgs()...)
		stage1SameSet(t, "bool true bind", got, []string{"stage1:props"})
	})
	suite.runCase(t, stage1CatBinding, "kind_bool_false", func(t *testing.T) {
		bq := stage1MustCompileParams(t, "MATCH (n:Stage1Probe) WHERE n.b = $v RETURN n.id", map[string]any{"v": false})
		got := stage1QueryStrings(t, db, bq.SQL, bq.NamedArgs()...)
		stage1SameSet(t, "bool false bind", got, []string{"stage1:props-alt"})
	})
	suite.runCase(t, stage1CatBinding, "kind_null_param_silently_matches_zero_rows", func(t *testing.T) {
		// Observed: the bind succeeds, the query succeeds, and the result is
		// always empty — `json_extract(...) = NULL` is NULL in SQL, so no row
		// qualifies. This matches Cypher's own three-valued logic (x = null is
		// null there too), but a caller who passes nil by accident gets a
		// silent miss rather than an error. Filter for absent properties with
		// Cypher `IS NULL` instead of a bound parameter.
		got := stage1QueryStrings(t, db, kindsQ.SQL, sql.Named("v", nil))
		if len(got) != 0 {
			t.Errorf("nil bind returned %v, want zero rows", got)
		}
		harness.EmitValue(t, report.Stage1, "param_kind_null_note",
			"null bind executes without error but silently matches zero rows (SQL NULL comparison); use Cypher IS NULL to test for absent properties")
	})
	suite.runCase(t, stage1CatBinding, "kind_null_vs_json_null_property", func(t *testing.T) {
		// json_extract on a JSON null also yields SQL NULL, so even the
		// semantically "matching" combination (nil bind, JSON null property)
		// returns nothing.
		zq := stage1MustCompile(t, "MATCH (n:Stage1Probe) WHERE n.z = $v RETURN n.id")
		got := stage1QueryStrings(t, db, zq.SQL, sql.Named("v", nil))
		if len(got) != 0 {
			t.Errorf("nil bind against JSON null property returned %v, want zero rows", got)
		}
	})
	suite.runCase(t, stage1CatBinding, "kind_wrong_go_type_silently_zeroes", func(t *testing.T) {
		// The silent-zero-hit footgun the MySQL full-text design pattern warns
		// about: binding "42" (TEXT) against an integer JSON value (INTEGER 42)
		// is a type mismatch SQLite resolves as "not equal" — no error, no rows.
		got := stage1QueryStrings(t, db, kindsQ.SQL, sql.Named("v", "42"))
		if len(got) != 0 {
			t.Errorf("string bind against integer property returned %v, want zero rows", got)
		}
		harness.EmitValue(t, report.Stage1, "param_kind_type_mismatch_note",
			"bind value of the wrong Go type (string vs integer JSON) silently returns zero rows; SQLite storage classes never compare equal across TEXT/INTEGER")
	})

	// ---- List parameters ----------------------------------------------------
	// Observed: `IN $ids` compiles to `IN (SELECT value FROM json_each(@ids))`,
	// so the bind must be a JSON text document, not a Go slice. Rows arrive in
	// plan order, so the comparison is a set comparison.
	listQuery := "MATCH (c:Chunk) WHERE c.id IN $ids RETURN c.id"
	listQ := stage1MustCompile(t, listQuery)
	suite.runCheck(t, stage1CatBinding, "compiled_sql_shape_in_list", func(t *testing.T) {
		if !strings.Contains(listQ.SQL, "IN (SELECT value FROM json_each(@ids))") {
			t.Errorf("IN $ids should compile to json_each: %s", listQ.SQL)
		}
	})
	harness.EmitValue(t, report.Stage1, "generated_sql_in_list", listQ.SQL)

	suite.runCase(t, stage1CatBinding, "kind_list_json_text_namedargs", func(t *testing.T) {
		qp := stage1MustCompileParams(t, listQuery, map[string]any{
			"ids": `["chunk:kg-1","chunk:tx-2","chunk:missing"]`,
		})
		got := stage1QueryStrings(t, db, qp.SQL, qp.NamedArgs()...)
		stage1SameSet(t, "JSON text list bind", got, []string{"chunk:kg-1", "chunk:tx-2"})
	})
	suite.runCase(t, stage1CatBinding, "kind_list_json_text_manual_bind", func(t *testing.T) {
		got := stage1QueryStrings(t, db, listQ.SQL,
			sql.Named("ids", `["chunk:kg-1","chunk:tx-2","chunk:missing"]`))
		stage1SameSet(t, "JSON text list bind (manual)", got, []string{"chunk:kg-1", "chunk:tx-2"})
	})
	suite.runCase(t, stage1CatBinding, "kind_list_json_integers", func(t *testing.T) {
		iq := stage1MustCompile(t, "MATCH (n:Stage1Probe) WHERE n.i IN $vs RETURN n.id")
		got := stage1QueryStrings(t, db, iq.SQL, sql.Named("vs", `[42,7]`))
		stage1SameSet(t, "integer JSON list bind", got, []string{"stage1:props", "stage1:props-alt"})
	})
	suite.runCase(t, stage1CatBinding, "kind_list_go_slice_fails_loudly", func(t *testing.T) {
		// CompileWithParams stores a Go slice as-is; database/sql then refuses
		// to convert it. Observed error text:
		//   sql: converting argument with name "ids" type: unsupported type []string, a slice of string
		// The failure is loud (good); the fix is marshalling to a JSON text
		// document before binding.
		qp := stage1MustCompileParams(t, listQuery, map[string]any{"ids": []string{"chunk:kg-1"}})
		_, err := db.QueryContext(ctx, qp.SQL, qp.NamedArgs()...)
		if err == nil {
			t.Fatal("binding []string succeeded, want a conversion error")
		}
		if !strings.Contains(err.Error(), "unsupported type []string") {
			t.Errorf("slice bind error = %v, want it to mention unsupported type []string", err)
		}
		harness.EmitValue(t, report.Stage1, "list_bind_slice_error", err.Error())
	})

	// ---- Wrong bind style: positional args against named placeholders -------
	// Observed: gosqlite answers every positional attempt (value provided, no
	// args, wrong name) with `missing named argument "v"` — the failure mode is
	// loud, never a silent zero-hit.
	posQ := stage1MustCompile(t, "MATCH (n:Stage1Probe) WHERE n.i = $v RETURN n.id")
	suite.runCase(t, stage1CatBinding, "positional_bind_with_value_errors", func(t *testing.T) {
		_, err := db.QueryContext(ctx, posQ.SQL, int64(42))
		if err == nil || !strings.Contains(err.Error(), `missing named argument`) {
			t.Fatalf("positional bind error = %v, want missing named argument", err)
		}
		harness.EmitValue(t, report.Stage1, "positional_bind_error", err.Error())
	})
	suite.runCase(t, stage1CatBinding, "positional_bind_without_args_errors", func(t *testing.T) {
		_, err := db.QueryContext(ctx, posQ.SQL)
		if err == nil || !strings.Contains(err.Error(), `missing named argument`) {
			t.Fatalf("no-args bind error = %v, want missing named argument", err)
		}
	})
	suite.runCase(t, stage1CatBinding, "positional_bind_wrong_name_errors", func(t *testing.T) {
		_, err := db.QueryContext(ctx, posQ.SQL, sql.Named("wrong", int64(42)))
		if err == nil || !strings.Contains(err.Error(), `missing named argument`) {
			t.Fatalf("wrong-name bind error = %v, want missing named argument", err)
		}
	})

	// ---- Compile-time error paths ------------------------------------------
	// The compiler is read-only: write clauses do not parse, and neither does
	// broken syntax. Observed error texts are pinned below.
	suite.runCheck(t, stage1CatCompat, "compile_error_create_rejected", func(t *testing.T) {
		_, err := cyphersql.Compile("CREATE (c:Chunk {id:'x'})")
		if err == nil || !strings.Contains(err.Error(), "parse error") || !strings.Contains(err.Error(), "expected RETURN clause") {
			t.Fatalf("CREATE compile error = %v, want a parse error demanding a RETURN clause", err)
		}
		harness.EmitValue(t, report.Stage1, "compile_error_create", err.Error())
	})
	suite.runCheck(t, stage1CatCompat, "compile_error_delete_rejected", func(t *testing.T) {
		_, err := cyphersql.Compile("MATCH (c:Chunk) DELETE c RETURN c.id")
		if err == nil || !strings.Contains(err.Error(), "parse error") || !strings.Contains(err.Error(), "expected RETURN clause") {
			t.Fatalf("DELETE compile error = %v, want a parse error demanding a RETURN clause", err)
		}
		harness.EmitValue(t, report.Stage1, "compile_error_delete", err.Error())
	})
	suite.runCheck(t, stage1CatCompat, "compile_error_broken_syntax_rejected", func(t *testing.T) {
		_, err := cyphersql.Compile("MATCH ( RETURN 1")
		if err == nil || !strings.Contains(err.Error(), "parse error at 1:16") || !strings.Contains(err.Error(), "expected )") {
			t.Fatalf("syntax compile error = %v, want parse error at 1:16 expecting )", err)
		}
		harness.EmitValue(t, report.Stage1, "compile_error_syntax", err.Error())
	})

	// ---- Cross-connection visibility (R4 end-to-end) ------------------------
	// Pin the reader connection BEFORE the write transaction: the pool must
	// then serve the transaction from a different physical connection, so the
	// read below proves committed WAL data is visible across connections —
	// written through plain SQL, read back through compiled Cypher SQL.
	suite.runCase(t, stage1CatCompat, "tx_visibility_other_connection_sees_commit", func(t *testing.T) {
		reader, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin reader connection: %v", err)
		}
		defer reader.Close()

		if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID:    "doc:stage1-live",
				Kind:  harness.KindDocument,
				Props: map[string]any{harness.PropTitle: "Stage 1 live probe"},
			}); err != nil {
				return err
			}
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID:   "chunk:stage1-live",
				Kind: harness.KindChunk,
				Props: map[string]any{
					harness.PropText:   "事务提交后立即可查。",
					harness.PropStatus: "draft",
				},
			}); err != nil {
				return err
			}
			return harness.InsertEdge(ctx, q, harness.Edge{
				From: "doc:stage1-live", To: "chunk:stage1-live", Kind: harness.RelHasChunk,
			})
		}); err != nil {
			t.Fatalf("write tx: %v", err)
		}

		liveQ := stage1MustCompile(t,
			"MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk) WHERE d.id = $doc_id RETURN c.id")
		harness.EmitValue(t, report.Stage1, "generated_sql_tx_visibility", liveQ.SQL)
		got := stage1QueryStrings(t, reader, liveQ.SQL, sql.Named("doc_id", "doc:stage1-live"))
		stage1SameSet(t, "chunks of doc:stage1-live on another connection", got, []string{"chunk:stage1-live"})
		harness.EmitValue(t, report.Stage1, "tx_visibility_status",
			"pass: committed WriteTx data visible on a different pooled connection via compiled Cypher SQL")
	})

	// ---- Stage 1 metrics ----------------------------------------------------
	// The silent zero-row cases recorded above (null binds, wrong-type binds,
	// swapped call-site values) follow SQL and Cypher semantics — `x = null` is
	// never true in Cypher either — so they are documented footguns carried by
	// the notes, not compatibility limits: the stage passes when no case failed.
	compatStatus, bindingStatus := report.StatusPass, report.StatusPass
	if suite.compatFail {
		compatStatus = report.StatusFail
	}
	if suite.bindingFail {
		bindingStatus = report.StatusFail
	}
	overall := report.StatusPass
	if compatStatus == report.StatusFail || bindingStatus == report.StatusFail {
		overall = report.StatusFail
	}
	harness.EmitValue(t, report.Stage1, report.MMode, harness.Mode())
	harness.EmitValue(t, report.Stage1, report.S1CompatStatus, compatStatus)
	harness.EmitValue(t, report.Stage1, report.S1ParamBindingStatus, bindingStatus)
	harness.Emit(t, report.Stage1, report.S1QueriesTotal, suite.total)
	harness.Emit(t, report.Stage1, report.S1QueriesPassed, suite.passed)
	harness.EmitValue(t, report.Stage1, report.S1ParamKinds, "string,int,float,bool,list-json,null")
	harness.EmitValue(t, report.Stage1, report.MStatus, overall)
}
