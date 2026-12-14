package poc

// Stage 6 of the PoC validation suite (requirements R3, R10, R11, AE4): the
// multi-index transaction boundary across the five stores, split into the
// two paths the plan derives from KTD-6 and a five-dimension consistency
// auditor over a closed-and-reopened database:
//
//	Path A1  — the typed gosqlite.org APIs cannot join a caller's
//	           *sql.Tx: fts.Open(db *sql.DB, name string, cols ...string)
//	           (fts/fts.go) and vec.Open(db *sql.DB, name string, dim int,
//	           opts vec.Options) (vec/table.go) of gosqlite.org v0.14.0
//	           take a *sql.DB only — a *sql.Tx does not compile, the
//	           boundary is static — and every Index.Insert / Table.Insert
//	           opens its OWN transaction through db.BeginTx. A typed write
//	           issued while the caller's tx holds the WAL write lock
//	           self-deadlocks on SQLITE_BUSY; its two sibling shapes
//	           (deferred stale snapshot, single-connection pool) are pinned
//	           as extras.
//	Path A2  — typed writes issued OUTSIDE the caller's tx commit
//	           immediately and observably by a third connection; the
//	           caller's tx then cannot commit (SQLITE_BUSY_SNAPSHOT) or,
//	           on the reverse path, commits graph rows that typed index
//	           steps fail to mirror — the auditor exposes the orphan index
//	           rows and the suite classifies them as the expected typed-API
//	           transaction boundary limitation.
//	Path B   — the consistent alternative: nodes, edges, search_mapping,
//	           standard contentful FTS5 (explicit DELETE + INSERT) and raw
//	           vec0 (vec.Binary encode bound through vec_f32(?)) inside ONE
//	           *sql.Tx opened with BEGIN IMMEDIATE (the harness TxLock
//	           option), with fault injection in this Go orchestration layer
//	           (no extra database/sql driver registration, per
//	           docs/solutions/architecture-patterns/
//	           go-runtime-mysql-obda-pipeline.md): Create, Update and Delete
//	           are aborted at EVERY intermediate step, rolled back and
//	           audited for zero drift after close-and-reopen.
//
// Measured and asserted here:
//
//	auditor       — the five-dimension auditor of internal/store/writer.go
//	                passes a pristine fixture (OrphanIndexRows 0) and
//	                catches one deliberately injected drift per dimension:
//	                deleted search_mapping row (bijection), dangling edge
//	                inserted with foreign_keys disabled (edges), FTS text
//	                tamper and vector byte tamper incl. live MATCH/KNN
//	                probes (content), chunk_fts_content shadow tamper
//	                (integrity: "database disk image is malformed (267)"),
//	                committed orphan index row (snapshot digest);
//	happy path    — Create + Update (text and vector rewritten in place) +
//	                Delete commit, and after db.Reopen all five dimensions
//	                pass, the compiled Cypher MATCH (d:Document)-[:HAS_CHUNK]->
//	                (c:Chunk) agrees, store.Hydrate hydrates the created
//	                chunk, and store.FTSRoute / store.VectorRoute show the
//	                new content searchable and the old/deleted content gone;
//	fault matrix  — 5 create + 3 update + 5 delete fault points: each hook
//	                rejection aborts exactly before its step (the steps
//	                before ran, the failing step is the first one not
//	                executed), the error wraps the injected sentinel, and
//	                the reopened database audits OK with the pre-operation
//	                snapshot equal and no ghost hits;
//	lock evidence — while a Path B tx holds BEGIN IMMEDIATE (hook before
//	                the first statement), another pool's INSERT fails with
//	                "database is locked (5) (SQLITE_BUSY)" in ~110 ms; in-
//	                transaction vec0 UPDATE and DELETE+INSERT are visible
//	                to a same-transaction KNN at rank 1 and vanish on
//	                rollback (bytes verified);
//	constraints   — a duplicate chunk id through the writer
//	                ("UNIQUE constraint failed: nodes.id (1555)"), a
//	                duplicate search_mapping.node_id
//	                ("... (2067)") and an FK RESTRICT delete
//	                ("FOREIGN KEY constraint failed (1811)") each roll the
//	                whole transaction back with no half-written residue;
//	concurrency   — under WAL, writer B's BEGIN IMMEDIATE queues behind
//	                writer A (~250 ms with busy_timeout 5 s) and both
//	                commits succeed, B re-reading A's committed state
//	                inside its transaction (one read-modify-write
//	                collision); on a 100 ms busy pool B's write fails
//	                cleanly with SQLITE_BUSY and the audit stays green.
//
// Every assertion below encodes behavior first observed with a scratch
// probe against the pinned libraries (gosqlite.org v0.14.0,
// cypher-sql-go v0.6.0). Facts the assertions rely on:
//
//   - Path A1 (busy_timeout 100 ms, 2 connections, TxLock immediate, 500 ms
//     deadline): typed vec.Table.Insert and typed fts.Index.Insert both
//     fail after ~111 ms with "database is locked (5) (SQLITE_BUSY)" and
//     tx.Rollback() returns nil. The deferred variant: after the caller tx
//     has read, a typed fts insert COMMITS and the caller's next write
//     fails immediately (0 ms) with "database is locked (517)"
//     (SQLITE_BUSY_SNAPSHOT — busy_timeout is not applied). The
//     single-connection variant: the typed call blocks on the pool until
//     the context expires ("context deadline exceeded" ~460-500 ms) and
//     database/sql has already rolled the tx back (Rollback reports
//     sql.ErrTxDone).
//   - Path B fault points: store.Steps(OpCreate) = chunk_node, graph_edges,
//     mapping, fts, vector; store.Steps(OpUpdate) = node_properties, fts,
//     vector; store.Steps(OpDelete) = fts, vector, mapping, edges_delete,
//     node_delete — matching the writer implementation.
//   - vec.Encode(v, vec.Binary) returns the placeholder "vec_f32(?)" and
//     bytes identical to harness.EncodeVector; the vec0 float[1024] column
//     stores the bound blob verbatim (probed 4096 bytes for the fixture
//     vectors), which is what the auditor's byte comparison reads back.
//   - FTS5 MATCH terms below were probed against the jieba tokenizer and
//     the fixture corpus: 负责/抽取/邻居/召回率/合并/残留 hit exactly chunk
//     rowids 1-6, 冰川 and 甲烷 hit nothing in the pristine fixture; 回滚
//     is NOT unique (both tx chunks tokenize 回+滚). The vec0 KNN probes
//     are deterministic because each audited chunk's vector is
//     harness.HashVector of its own text (self-distance exactly 0; the
//     nearest OTHER row differs for every ghost vector probed:
//     create-ghost → rowid 4, update-ghost → rowid 6, tx-2-ghost → rowid 5
//     on the pristine fixture). Orthogonal axis vectors are NOT usable as
//     KNN probes here: they sit at cosine distance 1.0 from every hash
//     vector, and the rank-1 tie-break among them is arbitrary.
//   - Fixture load order fixes the search_ids 1..6 (chunk:kg-1, chunk:kg-2,
//     chunk:vec-1, chunk:vec-2, chunk:tx-1, chunk:tx-2); a committed create
//     after the fixture allocates search_id 7 (AUTOINCREMENT), which is
//     the ghost rowid the create-fault negative probes guard.
//
// Residual risk (out of scope by the plan): OS-level crash / SIGKILL
// half-written WAL replay is NOT covered. Only in-process injected faults
// plus rollback / close-and-reopen are exercised here; a power-loss
// recovery audit would need a separate harness.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gosqlite.org/fts"
	"gosqlite.org/vec"

	cyphersql "github.com/vmikhailov/cypher-sql-go"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
	"github.com/openfoundry/poc/internal/store"
)

// Fixed stage 6 fingerprint: the created and updated chunk texts and their
// probe terms are part of the metric set, so a rerun reproduces every
// number. Tokenization evidence lives in the file header.
const (
	// stage6CreateText is the new chunk's initial text (unique term 甲烷).
	stage6CreateText = "甲烷样本记录第七号，熔岩洞穴观测已归档。"
	// stage6CreateTerm is the MATCH term unique to stage6CreateText.
	stage6CreateTerm = "甲烷"
	// stage6UpdateText replaces the created chunk's text (unique term 冰川).
	stage6UpdateText = "冰川融化速度观测报告，候鸟迁徙路线更新。"
	// stage6UpdateTerm is the MATCH term unique to stage6UpdateText.
	stage6UpdateTerm = "冰川"
	// stage6NewChunkID is the chunk created in the happy path and fault matrix.
	stage6NewChunkID = "chunk:s6-new"
	// stage6OrphanChunkID is the reverse-A2 chunk whose graph rows commit
	// but whose typed vector step fails.
	stage6OrphanChunkID = "chunk:s6-orphan"
	// stage6A2Rowid is the rowid the forward A2 typed writes commit without
	// a mapping (outside the fixture range 1..6).
	stage6A2Rowid = int64(77)
	// stage6A1Rowid is the rowid the typed A1 writes attempt (they must
	// fail before writing anything).
	stage6A1Rowid = int64(999)
)

// stage6ProbeTerms maps every fixture chunk node id to a MATCH term that
// hits exactly that chunk (probed; see the file header).
var stage6ProbeTerms = map[string]string{
	"chunk:kg-1":  "负责",
	"chunk:kg-2":  "抽取",
	"chunk:vec-1": "邻居",
	"chunk:vec-2": "召回率",
	"chunk:tx-1":  "合并",
	"chunk:tx-2":  "残留",
}

// Case areas feeding the stage 6 status metrics, mirroring the stage 5 area
// split.
const (
	stage6AreaAuditor    = "auditor"
	stage6AreaPathB      = "path_b"
	stage6AreaPathA1     = "path_a1"
	stage6AreaPathA2     = "path_a2"
	stage6AreaConstraint = "constraint"
	stage6AreaConcurrent = "concurrent"
)

// ------------------------------------------------------------- helpers ----

// stage6FixtureExpect returns the auditor expectation of one fixture chunk:
// its own text, its derived vector and its unique MATCH term.
func stage6FixtureExpect(dim int, c harness.Chunk) store.ChunkExpectation {
	return store.ChunkExpectation{
		Text:      c.Text,
		Vector:    harness.HashVector(c.Text, dim),
		ProbeTerm: stage6ProbeTerms[c.ID],
	}
}

// stage6FixtureExpectations maps every fixture chunk to its expectation.
func stage6FixtureExpectations(dim int) map[string]store.ChunkExpectation {
	expect := make(map[string]store.ChunkExpectation)
	for _, c := range harness.Fixture().Chunks() {
		expect[c.ID] = stage6FixtureExpect(dim, c)
	}
	return expect
}

// stage6OpenFixture opens a fresh temp database and loads the canonical
// fixture (3 documents, 6 chunks, 5 topics; search_ids 1..6). Every subtest
// opens its own database so mutating cases cannot leak into their siblings.
func stage6OpenFixture(t *testing.T, ctx context.Context, opts ...harness.Options) *harness.DB {
	t.Helper()
	db := harness.Open(t, opts...)
	if err := harness.LoadFixture(ctx, db, harness.Fixture()); err != nil {
		t.Fatalf("stage6: load fixture: %v", err)
	}
	return db
}

// stage6Axis returns the dim-dimensional unit vector along axis idx. It is
// used only for in-transaction vec0 write probes where the asserted row
// carries the vector itself (self-distance 0 pins rank 1); it is never used
// as a KNN probe against hash-vector rows, whose tie-break is arbitrary
// (see the file header).
func stage6Axis(dim, idx int) []float32 {
	v := make([]float32, dim)
	v[idx] = 1
	return v
}

// stage6Status renders pass | fail from a verdict, never hard-coded.
func stage6Status(ok bool) string {
	if ok {
		return report.StatusPass
	}
	return report.StatusFail
}

// stage6JoinSteps renders a step list for the step-list extras.
func stage6JoinSteps(steps []store.Step) string {
	parts := make([]string, len(steps))
	for i, s := range steps {
		parts[i] = string(s)
	}
	return strings.Join(parts, ",")
}

// stage6DumpFindings logs every finding detail of rep, so a failing audit
// shows what drifted instead of just failing.
func stage6DumpFindings(t *testing.T, rep store.AuditReport) {
	t.Helper()
	for _, d := range slices.Concat(rep.Bijection.Details, rep.Edges.Details, rep.Content.Details, rep.Integrity.Details, rep.Snapshot.Details) {
		t.Logf("finding: %s", d)
	}
}

// ---------------------------------------------------------------- suite ----

// stage6Suite accumulates the per-case verdicts feeding the stage 6 metric
// set, so the final status is computed from what actually happened and
// emitted exactly once (mirrors the stage 5 suite).
type stage6Suite struct {
	total, passed int
	areasFailed   map[string]bool
}

func stage6NewSuite() *stage6Suite {
	return &stage6Suite{areasFailed: map[string]bool{}}
}

// runCase wraps one asserted case in a subtest and counts it whatever its
// outcome; areas lists the status metrics the case feeds.
func (s *stage6Suite) runCase(t *testing.T, areas []string, name string, fn func(t *testing.T)) {
	t.Helper()
	s.total++
	if ok := t.Run(name, fn); ok {
		s.passed++
		return
	}
	for _, area := range areas {
		s.areasFailed[area] = true
	}
}

// ------------------------------------------------------------------ test ----

// TestStage6TransactionConsistency is the R3/R10/R11/AE4 stage 6 entry.
// Running it via -run TestStage6TransactionConsistency exercises the whole
// stage standalone: every subtest opens its own database and the stage
// emits its complete metric set exactly once.
func TestStage6TransactionConsistency(t *testing.T) {
	s := stage6NewSuite()

	// Static typed-API boundary (KTD-6): both typed index APIs take a
	// *sql.DB only — fts.Open(db *sql.DB, name string, cols ...string) and
	// vec.Open(db *sql.DB, name string, dim int, opts vec.Options) of
	// gosqlite.org v0.14.0 — so a typed write can never join a caller's
	// *sql.Tx. Paths A1/A2 below demonstrate the consequence at runtime.
	harness.EmitValue(t, report.Stage6, report.S6TypedAPITxBoundary, "not_joinable")

	// ---- 1. The auditor passes a pristine fixture and catches every ----
	// ----    deliberately injected dimension drift (execution note:   ----
	// ----    proven BEFORE the fault matrix relies on it).            ----
	s.runCase(t, []string{stage6AreaAuditor}, "auditor_detects_injected_drift", func(t *testing.T) {
		ctx := context.Background()
		auditsPassed := 0
		auditsTotal := 0
		audit := func(name string, fn func(t *testing.T)) {
			auditsTotal++
			if t.Run(name, fn) {
				auditsPassed++
			}
		}

		audit("pristine_passes", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			// Byte identity of the typed and raw vector encodings, asserted
			// once on this pin: vec.Encode binds vec_f32(?) with exactly the
			// harness.EncodeVector bytes.
			v := harness.HashVector(stage6CreateText, db.Opts.VectorDim)
			ph, val := vec.Encode(v, vec.Binary)
			if ph != "vec_f32(?)" {
				t.Fatalf("vec.Encode placeholder = %q, want vec_f32(?)", ph)
			}
			if blob, ok := val.([]byte); !ok || !bytes.Equal(blob, harness.EncodeVector(v)) {
				t.Fatalf("vec.Encode bytes diverge from harness.EncodeVector")
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, nil)
			if err != nil {
				t.Fatalf("pristine audit: %v", err)
			}
			if !rep.OK() || rep.OrphanIndexRows != 0 {
				stage6DumpFindings(t, rep)
				t.Fatalf("pristine fixture failed the audit: OK=%v orphans=%d", rep.OK(), rep.OrphanIndexRows)
			}
		})

		audit("bijection_delete_mapping", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			if _, err := db.ExecContext(ctx, "DELETE FROM "+harness.SearchMappingTable+" WHERE node_id = 'chunk:kg-2'"); err != nil {
				t.Fatalf("delete mapping row: %v", err)
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, nil)
			if err != nil {
				t.Fatalf("audit: %v", err)
			}
			if rep.Bijection.OK || rep.OrphanIndexRows != 3 {
				stage6DumpFindings(t, rep)
				t.Errorf("deleted mapping row: bijection OK=%v orphans=%d, want failure with 3 orphans "+
					"(fts + vector row without mapping, chunk node without mapping)", rep.Bijection.OK, rep.OrphanIndexRows)
			}
		})

		audit("edges_dangling_foreign_key_check", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			// PRAGMA foreign_keys is per-connection and a no-op inside a
			// transaction, so the dangling edge is inserted on a pinned
			// connection outside any transaction; the pin is released
			// before the audit re-reads the store through the pool.
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin connection: %v", err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
				t.Fatalf("disable foreign keys: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "INSERT INTO "+harness.EdgesTable+
				" (from_id, to_id, kind, properties) VALUES ('node:ghost','chunk:kg-1','RELATED_TO','{}')"); err != nil {
				t.Fatalf("insert dangling edge: %v", err)
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, nil)
			if err != nil {
				t.Fatalf("audit: %v", err)
			}
			if rep.Edges.OK || len(rep.Edges.Details) == 0 {
				t.Errorf("dangling edge: edges OK=%v details=%v, want foreign_key_check findings", rep.Edges.OK, rep.Edges.Details)
			}
		})

		audit("content_fts_text_tamper", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			if _, err := db.ExecContext(ctx, "UPDATE "+harness.FTSTable+" SET "+harness.FTSColumn+
				" = '甲烷篡改后的索引文本' WHERE rowid = 1"); err != nil {
				t.Fatalf("tamper fts value: %v", err)
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, nil)
			if err != nil {
				t.Fatalf("audit: %v", err)
			}
			if rep.Content.OK || len(rep.Content.Details) == 0 {
				t.Errorf("fts tamper: content OK=%v, want text/probe findings", rep.Content.OK)
			}
			if !rep.Integrity.OK {
				t.Errorf("fts VALUE tamper must not trip the integrity dimension, got %v", rep.Integrity.OK)
			}
		})

		audit("content_vector_byte_tamper", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			bogus := stage6Axis(db.Opts.VectorDim, 5)
			if _, err := db.ExecContext(ctx, "UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+
				" = vec_f32(?) WHERE rowid = 1", harness.EncodeVector(bogus)); err != nil {
				t.Fatalf("tamper vector: %v", err)
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, nil)
			if err != nil {
				t.Fatalf("audit: %v", err)
			}
			if rep.Content.OK || len(rep.Content.Details) < 2 {
				t.Errorf("vector tamper: content OK=%v details=%d, want the byte comparison AND the KNN probe to disagree",
					rep.Content.OK, len(rep.Content.Details))
			}
		})

		audit("integrity_shadow_content_tamper", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			if _, err := db.ExecContext(ctx, "UPDATE chunk_fts_content SET c0 = '阴影表篡改文本' WHERE id = 1"); err != nil {
				t.Fatalf("tamper shadow content: %v", err)
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, nil)
			if err != nil {
				t.Fatalf("audit: %v", err)
			}
			if rep.Integrity.OK || len(rep.Integrity.Details) == 0 {
				t.Errorf("shadow tamper: integrity OK=%v, want integrity-check findings", rep.Integrity.OK)
			}
		})

		audit("snapshot_divergence", func(t *testing.T) {
			db := stage6OpenFixture(t, ctx)
			before, err := store.TakeSnapshot(ctx, db)
			if err != nil {
				t.Fatalf("baseline snapshot: %v", err)
			}
			// A committed change after the baseline must diverge the digest.
			if _, err := db.ExecContext(ctx, "INSERT INTO "+harness.FTSTable+"(rowid, "+harness.FTSColumn+
				" ) VALUES (500, '孤儿索引漂移文本')"); err != nil {
				t.Fatalf("commit drift: %v", err)
			}
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(db.Opts.VectorDim), nil, &before)
			if err != nil {
				t.Fatalf("audit: %v", err)
			}
			if rep.Snapshot.OK || len(rep.Snapshot.Details) == 0 {
				t.Errorf("committed drift: snapshot OK=%v details=%v, want a diff against the baseline",
					rep.Snapshot.OK, rep.Snapshot.Details)
			}
		})

		ok := auditsPassed == auditsTotal
		t.Logf("auditor drift capture: %d/%d injected drifts detected (pristine included)", auditsPassed, auditsTotal)
		harness.EmitValue(t, report.Stage6, report.S6AuditorStatus, stage6Status(ok))
	})

	// ---- 2. Path B happy path: create, update, delete commit; the      ----
	// ----    reopened database passes all five audit dimensions and     ----
	// ----    graph + retrieval agree.                                   ----
	s.runCase(t, []string{stage6AreaPathB}, "path_b_happy_path", func(t *testing.T) {
		ctx := context.Background()
		db := stage6OpenFixture(t, ctx)
		dim := db.Opts.VectorDim

		created, err := store.Write(ctx, db.SQL(), db.Opts, store.OpCreate, store.ChunkInput{
			ID: stage6NewChunkID, Text: stage6CreateText, Status: "active",
			DocumentID: "doc:kg", Topics: []string{"topic:kg"},
			Vector: harness.HashVector(stage6CreateText, dim),
		}, 0, nil)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if want := int64(7); created != want { // fixture search_ids 1..6
			t.Fatalf("create allocated search_id %d, want %d", created, want)
		}
		if _, err := store.Write(ctx, db.SQL(), db.Opts, store.OpUpdate, store.ChunkInput{
			ID: stage6NewChunkID, Text: stage6UpdateText, Status: "published",
			Vector: harness.HashVector(stage6UpdateText, dim),
		}, created, nil); err != nil {
			t.Fatalf("update: %v", err)
		}
		deleted, err := harness.SearchID(ctx, db, "chunk:tx-2")
		if err != nil {
			t.Fatalf("search id chunk:tx-2: %v", err)
		}
		if _, err := store.Write(ctx, db.SQL(), db.Opts, store.OpDelete, store.ChunkInput{ID: "chunk:tx-2"}, deleted, nil); err != nil {
			t.Fatalf("delete: %v", err)
		}

		// Close and reopen: the audit runs against a fresh pool over the
		// same file, exactly what a post-crash verifier would see.
		db = db.Reopen(t)
		expect := stage6FixtureExpectations(dim)
		delete(expect, "chunk:tx-2")
		expect[stage6NewChunkID] = store.ChunkExpectation{
			Text: stage6UpdateText, Vector: harness.HashVector(stage6UpdateText, dim), ProbeTerm: stage6UpdateTerm,
		}
		absent := []store.AbsentProbe{
			// The deleted chunk: its term matches nothing and its old
			// vector's nearest row is no longer its own rowid (probed
			// nearest: rowid 5).
			{Term: stage6ProbeTerms["chunk:tx-2"], Vector: harness.HashVector(harness.Fixture().Chunks()[5].Text, dim), NotRowid: deleted},
			// The created chunk's pre-update text: gone after the update.
			{Term: stage6CreateTerm},
		}
		rep, err := store.Audit(ctx, db, expect, absent, nil)
		if err != nil {
			t.Fatalf("post-commit audit: %v", err)
		}
		if !rep.OK() || rep.OrphanIndexRows != 0 {
			stage6DumpFindings(t, rep)
			t.Fatalf("post-commit audit failed: OK=%v orphans=%d", rep.OK(), rep.OrphanIndexRows)
		}

		// The graph agrees: one compiled Cypher query lists the surviving
		// chunks; the created chunk is present, the deleted chunk is not.
		q, err := cyphersql.CompileWithParams(
			"MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk) RETURN c.id ORDER BY c.id", nil)
		if err != nil {
			t.Fatalf("compile cypher: %v", err)
		}
		rows, err := db.QueryContext(ctx, q.SQL)
		if err != nil {
			t.Fatalf("cypher query: %v", err)
		}
		var chunkIDs []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				t.Fatalf("scan cypher row: %v", err)
			}
			chunkIDs = append(chunkIDs, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate cypher rows: %v", err)
		}
		if !slices.Contains(chunkIDs, stage6NewChunkID) || slices.Contains(chunkIDs, "chunk:tx-2") {
			t.Errorf("graph chunks = %v, want %s present and chunk:tx-2 absent", chunkIDs, stage6NewChunkID)
		}

		// Hydration of the created chunk: full Document -> Chunk -> Topic
		// context with the UPDATED text and status.
		contexts, err := store.Hydrate(ctx, db, []string{stage6NewChunkID})
		if err != nil {
			t.Fatalf("hydrate created chunk: %v", err)
		}
		if len(contexts) != 1 {
			t.Fatalf("hydrate returned %d contexts, want 1", len(contexts))
		}
		c := contexts[0]
		if c.ChunkID != stage6NewChunkID || c.DocumentID != "doc:kg" || c.Title != "知识图谱入门" ||
			c.Text != stage6UpdateText || c.Status != "published" ||
			len(c.Topics) != 1 || c.Topics[0].ID != "topic:kg" || c.Topics[0].Name != "知识图谱" {
			t.Errorf("created chunk hydration = %+v, want doc:kg/知识图谱入门 with updated text, published, topic:kg", c)
		}

		// Old/new retrieval through the store routes.
		ftsNew, err := store.FTSRoute(ctx, db, `"`+stage6UpdateTerm+`"`, 5)
		if err != nil || len(ftsNew) != 1 || ftsNew[0].SearchID != created {
			t.Errorf(`FTSRoute %q = %v (err %v), want exactly the created search_id %d`, stage6UpdateTerm, ftsNew, err, created)
		}
		ftsOld, err := store.FTSRoute(ctx, db, `"`+stage6CreateTerm+`"`, 5)
		if err != nil || len(ftsOld) != 0 {
			t.Errorf("pre-update term still searchable after update: %v (err %v)", ftsOld, err)
		}
		ftsDel, err := store.FTSRoute(ctx, db, `"`+stage6ProbeTerms["chunk:tx-2"]+`"`, 5)
		if err != nil || len(ftsDel) != 0 {
			t.Errorf("deleted chunk still searchable: %v (err %v)", ftsDel, err)
		}
		knnNew, err := store.VectorRoute(ctx, db, harness.HashVector(stage6UpdateText, dim), 3)
		if err != nil || len(knnNew) == 0 || knnNew[0].SearchID != created {
			t.Errorf("VectorRoute(new vector) = %v (err %v), want the created search_id at rank 1", knnNew, err)
		}
		knnDel, err := store.VectorRoute(ctx, db, harness.HashVector(harness.Fixture().Chunks()[5].Text, dim), 3)
		if err != nil {
			t.Fatalf("VectorRoute(deleted vector): %v", err)
		}
		for _, cand := range knnDel {
			if cand.SearchID == deleted {
				t.Errorf("deleted search_id %d still in KNN top-3: %v", deleted, knnDel)
			}
		}
	})

	// ---- 3. Path B fault matrix: every step of every op, fresh DB per  ----
	// ----    fault point, hook rejects exactly there, rollback, reopen, ----
	// ----    five-dimension zero-drift audit with negative probes.      ----
	s.runCase(t, []string{stage6AreaPathB}, "path_b_fault_matrix", func(t *testing.T) {
		ctx := context.Background()
		sentinel := errors.New("stage6 injected fault")
		totals := map[store.Op]int{}
		passed := map[store.Op]int{}
		zeroDrift := true

		runOp := func(op store.Op) {
			steps := store.Steps(op)
			if len(steps) == 0 {
				t.Fatalf("store.Steps(%s) returned no fault points", op)
			}
			harness.EmitValue(t, report.Stage6, "path_b_steps_"+string(op), stage6JoinSteps(steps))
			for i, target := range steps {
				name := fmt.Sprintf("%s_fault_at_%s", op, target)
				totals[op]++
				ok := t.Run(name, func(t *testing.T) {
					db := stage6OpenFixture(t, ctx)
					dim := db.Opts.VectorDim
					before, err := store.TakeSnapshot(ctx, db)
					if err != nil {
						t.Fatalf("baseline snapshot: %v", err)
					}

					// Op-specific target, input, search id, expectations
					// and negative probes. After a clean rollback the
					// fixture state is intact: the created chunk's new
					// content must be unsearchable, the updated chunk's
					// new content must be unsearchable, the deleted chunk
					// must still be searchable (positive expect entry).
					var in store.ChunkInput
					var searchID int64
					expect := stage6FixtureExpectations(dim)
					var absent []store.AbsentProbe
					switch op {
					case store.OpCreate:
						in = store.ChunkInput{
							ID: stage6NewChunkID, Text: stage6CreateText, Status: "active",
							DocumentID: "doc:kg", Topics: []string{"topic:kg"},
							Vector: harness.HashVector(stage6CreateText, dim),
						}
						absent = []store.AbsentProbe{{
							Term: stage6CreateTerm,
							// search_id 7 is the AUTOINCREMENT key the
							// create WOULD have committed; a ghost row would
							// carry exactly this vector at distance 0.
							Vector: harness.HashVector(stage6CreateText, dim), NotRowid: 7,
						}}
					case store.OpUpdate:
						searchID, err = harness.SearchID(ctx, db, "chunk:kg-1")
						if err != nil {
							t.Fatalf("search id chunk:kg-1: %v", err)
						}
						in = store.ChunkInput{
							ID: "chunk:kg-1", Text: stage6UpdateText, Status: "published",
							Vector: harness.HashVector(stage6UpdateText, dim),
						}
						absent = []store.AbsentProbe{{
							Term:   stage6UpdateTerm,
							Vector: harness.HashVector(stage6UpdateText, dim), NotRowid: searchID,
						}}
					case store.OpDelete:
						searchID, err = harness.SearchID(ctx, db, "chunk:tx-2")
						if err != nil {
							t.Fatalf("search id chunk:tx-2: %v", err)
						}
						in = store.ChunkInput{ID: "chunk:tx-2"}
					}

					// The hook records every step it let through and fails
					// exactly at the target.
					var ran []store.Step
					invocations := 0
					hook := func(_ context.Context, _ *sql.Tx, step store.Step) error {
						invocations++
						if step == target {
							return sentinel
						}
						ran = append(ran, step)
						return nil
					}
					_, err = store.Write(ctx, db.SQL(), db.Opts, op, in, searchID, hook)
					if !errors.Is(err, sentinel) {
						t.Fatalf("fault at %s: err = %v, want the wrapped injected sentinel", target, err)
					}
					if invocations != i+1 || !slices.Equal(ran, steps[:i]) {
						t.Errorf("hook invocations = %d, executed steps = %v; want %d invocations with %v executed "+
							"(%s is the first step not executed)", invocations, ran, i+1, steps[:i], target)
					}

					db = db.Reopen(t)
					rep, err := store.Audit(ctx, db, expect, absent, &before)
					if err != nil {
						t.Fatalf("post-rollback audit: %v", err)
					}
					if !rep.OK() {
						zeroDrift = false
						stage6DumpFindings(t, rep)
						t.Errorf("rollback at %s left drift: bijection=%v edges=%v content=%v integrity=%v snapshot=%v",
							target, rep.Bijection.OK, rep.Edges.OK, rep.Content.OK, rep.Integrity.OK, rep.Snapshot.OK)
					}
				})
				if ok {
					passed[op]++
				}
			}
		}

		runOp(store.OpCreate)
		runOp(store.OpUpdate)
		runOp(store.OpDelete)

		total := totals[store.OpCreate] + totals[store.OpUpdate] + totals[store.OpDelete]
		passedTotal := passed[store.OpCreate] + passed[store.OpUpdate] + passed[store.OpDelete]
		harness.Emit(t, report.Stage6, report.S6PathBCreateFaults, totals[store.OpCreate])
		harness.Emit(t, report.Stage6, report.S6PathBCreatePassed, passed[store.OpCreate])
		harness.Emit(t, report.Stage6, report.S6PathBUpdateFaults, totals[store.OpUpdate])
		harness.Emit(t, report.Stage6, report.S6PathBUpdatePassed, passed[store.OpUpdate])
		harness.Emit(t, report.Stage6, report.S6PathBDeleteFaults, totals[store.OpDelete])
		harness.Emit(t, report.Stage6, report.S6PathBDeletePassed, passed[store.OpDelete])
		harness.Emit(t, report.Stage6, report.S6PathBFaultsTotal, total)
		harness.Emit(t, report.Stage6, report.S6PathBFaultsPassed, passedTotal)
		harness.EmitValue(t, report.Stage6, report.S6PathBZeroDrift, strconv.FormatBool(zeroDrift))
		t.Logf("fault matrix: %d/%d fault points rolled back to zero drift (zero_drift=%v)",
			passedTotal, total, zeroDrift)
	})

	// ---- 4. BEGIN IMMEDIATE evidence and in-transaction vec0 semantics ----
	s.runCase(t, []string{stage6AreaPathB}, "path_b_begin_immediate_evidence", func(t *testing.T) {
		ctx := context.Background()
		opts := harness.DefaultOptions()
		opts.BusyTimeout = 100 * time.Millisecond
		opts.MaxOpenConns = 2
		opts.TxLock = "immediate"
		db := stage6OpenFixture(t, ctx, opts)
		dim := db.Opts.VectorDim
		// A second pool over the same file: the writer's tx holds the
		// single WAL write lock, so this pool's INSERT is the contender.
		otherOpts := harness.DefaultOptions()
		otherOpts.BusyTimeout = 100 * time.Millisecond
		otherOpts.MaxOpenConns = 1
		other := harness.OpenAt(t, ctx, db.Path, otherOpts)

		status := report.StatusFail
		var lockErr error
		var elapsed time.Duration
		defer func() {
			harness.EmitValue(t, report.Stage6, "path_b_begin_mode", db.Opts.TxLock)
			harness.EmitValue(t, report.Stage6, "path_b_in_tx_vec0_note",
				"in-tx UPDATE and DELETE+INSERT visible to same-tx KNN at rank 1 (distance 0); rollback restores the pre-tx bytes")
		}()

		// The hook fires after BeginTx and BEFORE the writer's first
		// statement, so the contender meets the plain BEGIN IMMEDIATE lock.
		hook := func(_ context.Context, _ *sql.Tx, step store.Step) error {
			if step == store.StepChunkNode {
				start := time.Now()
				_, lockErr = other.ExecContext(ctx, "INSERT INTO "+harness.NodesTable+
					" (id, kind, properties) VALUES ('node:s6-blocked','Chunk','{}')")
				elapsed = time.Since(start)
			}
			return nil
		}
		if _, err := store.Write(ctx, db.SQL(), db.Opts, store.OpCreate, store.ChunkInput{
			ID: "chunk:s6-bi", Text: stage6CreateText, Status: "active",
			Vector: harness.HashVector(stage6CreateText, dim),
		}, 0, hook); err != nil {
			t.Fatalf("path B write with a contender: %v", err)
		}
		if lockErr == nil || !strings.Contains(lockErr.Error(), "SQLITE_BUSY") || !strings.Contains(lockErr.Error(), "database is locked") {
			t.Errorf("contender insert err = %v, want SQLITE_BUSY database is locked", lockErr)
		}
		if elapsed >= 500*time.Millisecond {
			t.Errorf("contender blocked %v, want a fast busy rejection (~100 ms busy_timeout)", elapsed)
		}
		t.Logf("contender insert failed after %v: %v", elapsed, lockErr)
		if lockErr != nil && strings.Contains(lockErr.Error(), "SQLITE_BUSY") && elapsed < 500*time.Millisecond {
			status = report.StatusPass
		}
		harness.EmitValue(t, report.Stage6, "path_b_begin_lock_ms", strconv.FormatInt(elapsed.Milliseconds(), 10))
		harness.EmitValue(t, report.Stage6, "path_b_begin_lock_status", status)

		// In-transaction vec0 semantics on this pin: UPDATE of an existing
		// rowid and DELETE+INSERT of the same rowid are both visible to a
		// KNN ON THE SAME TRANSACTION at rank 1, and both vanish on
		// rollback (byte-verified against the fixture vectors).
		chunks := harness.Fixture().Chunks()
		tx, err := db.BeginTx(ctx, nil) // BEGIN IMMEDIATE via the pool option
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		e9, e8 := stage6Axis(dim, 9), stage6Axis(dim, 8)
		ph, val := vec.Encode(e9, vec.Binary)
		if _, err := tx.ExecContext(ctx, "UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+
			" = "+ph+" WHERE rowid = 1", val); err != nil {
			_ = tx.Rollback()
			t.Fatalf("in-tx vector UPDATE: %v", err)
		}
		knn, err := harness.VectorKNN(ctx, tx, e9, 3)
		if err != nil || len(knn) == 0 || knn[0] != 1 {
			_ = tx.Rollback()
			t.Fatalf("in-tx KNN after UPDATE rowid 1 = %v (err %v), want rowid 1 at rank 1", knn, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+harness.VectorsTable+" WHERE rowid = 2"); err != nil {
			_ = tx.Rollback()
			t.Fatalf("in-tx vector DELETE: %v", err)
		}
		ph, val = vec.Encode(e8, vec.Binary)
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+
			") VALUES (2, "+ph+")", val); err != nil {
			_ = tx.Rollback()
			t.Fatalf("in-tx vector re-INSERT: %v", err)
		}
		knn, err = harness.VectorKNN(ctx, tx, e8, 3)
		if err != nil || len(knn) == 0 || knn[0] != 2 {
			_ = tx.Rollback()
			t.Fatalf("in-tx KNN after DELETE+INSERT rowid 2 = %v (err %v), want rowid 2 at rank 1", knn, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		// After the rollback both rows carry their pre-tx bytes again.
		for _, probe := range []struct {
			rowid int64
			want  []float32
		}{
			{1, harness.HashVector(chunks[0].Text, dim)},
			{2, harness.HashVector(chunks[1].Text, dim)},
		} {
			var blob []byte
			if err := db.QueryRowContext(ctx, "SELECT "+harness.VectorColumn+" FROM "+harness.VectorsTable+
				" WHERE rowid = ?", probe.rowid).Scan(&blob); err != nil {
				t.Fatalf("read vector row %d: %v", probe.rowid, err)
			}
			if !bytes.Equal(blob, harness.EncodeVector(probe.want)) {
				t.Errorf("vector row %d did not revert on rollback", probe.rowid)
			}
		}
	})

	// ---- 5. Path A1: the typed-API self-deadlock plus its two sibling ----
	// ----    shapes (deferred stale snapshot, single-connection pool). ----
	s.runCase(t, []string{stage6AreaPathA1}, "path_a1_self_deadlock", func(t *testing.T) {
		var (
			status     = "unexpected"
			errVec     error
			errFTS     error
			elapsedVec time.Duration
			elapsedFTS time.Duration
			errCaller  error
			errTyped   error
			errSingle  error
			rollErr    error
			elapsed1C  time.Duration
		)
		defer func() {
			harness.EmitValue(t, report.Stage6, report.S6PathA1Status, status)
			if errVec != nil {
				harness.EmitValue(t, report.Stage6, report.S6PathA1Error, errVec.Error())
			} else {
				harness.EmitValue(t, report.Stage6, report.S6PathA1Error, "none")
			}
			harness.Emit(t, report.Stage6, report.S6PathA1ElapsedMS, elapsedVec.Milliseconds())
			if errFTS != nil {
				harness.EmitValue(t, report.Stage6, "path_a1_fts_error", errFTS.Error())
			}
			harness.Emit(t, report.Stage6, "path_a1_fts_elapsed_ms", elapsedFTS.Milliseconds())
			if errCaller != nil {
				harness.EmitValue(t, report.Stage6, "path_a1_deferred_snapshot_error",
					fmt.Sprintf("typed=%v caller=%v", errTyped, errCaller))
			}
			if errSingle != nil {
				harness.EmitValue(t, report.Stage6, "path_a1_single_conn_error",
					fmt.Sprintf("%v | tx.Rollback: %v", errSingle, rollErr))
			}
		}()

		ctx := context.Background()
		opts := harness.DefaultOptions()
		opts.BusyTimeout = 100 * time.Millisecond
		opts.MaxOpenConns = 2
		opts.TxLock = "immediate"
		db := stage6OpenFixture(t, ctx, opts)
		dim := db.Opts.VectorDim

		// The caller's tx holds the WAL write lock from BeginTx on (BEGIN
		// IMMEDIATE); the typed writes target the SAME *sql.DB pool and
		// need a second connection, which blocks on the file lock. The
		// 500 ms deadline covers exactly this window, not the fixture load.
		ctx500, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		tx, err := db.BeginTx(ctx500, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		table, err := vec.Open(db.SQL(), harness.VectorsTable, dim, vec.Options{Metric: vec.Cosine, Encoding: vec.Binary})
		if err != nil {
			t.Fatalf("vec.Open: %v", err)
		}
		start := time.Now()
		errVec = table.Insert(ctx500, stage6A1Rowid, stage6Axis(dim, 9))
		elapsedVec = time.Since(start)
		index, err := fts.Open[int64, string](db.SQL(), harness.FTSTable)
		if err != nil {
			t.Fatalf("fts.Open: %v", err)
		}
		start = time.Now()
		errFTS = index.Insert(ctx500, fts.Attr[int64, string]{Key: stage6A1Rowid, Value: "typed fts self-deadlock probe"})
		elapsedFTS = time.Since(start)
		rollErr = tx.Rollback() // the caller's tx is untouched and rolls back cleanly

		busy := func(err error, elapsed time.Duration) bool {
			return err != nil && strings.Contains(err.Error(), "SQLITE_BUSY") &&
				strings.Contains(err.Error(), "database is locked") && elapsed < 500*time.Millisecond
		}
		switch {
		case busy(errVec, elapsedVec) && busy(errFTS, elapsedFTS) && rollErr == nil:
			status = "self_deadlock_reproduced"
		case errVec != nil || errFTS != nil:
			status = "not_reproduced"
		}
		if status != "self_deadlock_reproduced" {
			t.Errorf("self-deadlock not reproduced: vec err=%v (%v), fts err=%v (%v), rollback=%v",
				errVec, elapsedVec, errFTS, elapsedFTS, rollErr)
		}
		t.Logf("typed vec insert failed after %v: %v", elapsedVec, errVec)
		t.Logf("typed fts insert failed after %v: %v", elapsedFTS, errFTS)

		// Sibling 1: deferred tx with a stale read snapshot. The typed
		// write COMMITS; the caller's next write fails immediately with
		// SQLITE_BUSY_SNAPSHOT (busy_timeout not applied).
		dOpts := harness.DefaultOptions()
		dOpts.BusyTimeout = 100 * time.Millisecond
		dOpts.MaxOpenConns = 2
		dOpts.TxLock = ""
		ddb := stage6OpenFixture(t, ctx, dOpts)
		dtx, err := ddb.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("deferred begin: %v", err)
		}
		var n int
		if err := dtx.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.SearchMappingTable).Scan(&n); err != nil {
			t.Fatalf("stale read: %v", err)
		}
		dIndex, err := fts.Open[int64, string](ddb.SQL(), harness.FTSTable)
		if err != nil {
			t.Fatalf("fts.Open: %v", err)
		}
		errTyped = dIndex.Insert(ctx, fts.Attr[int64, string]{Key: stage6A1Rowid, Value: "typed sibling commit"})
		if errTyped != nil {
			t.Errorf("deferred sibling: typed write should commit, got %v", errTyped)
		}
		_, errCaller = dtx.ExecContext(ctx, "INSERT INTO "+harness.NodesTable+
			" (id, kind, properties) VALUES ('node:s6-deferred','Chunk','{}')")
		if errCaller == nil || !strings.Contains(errCaller.Error(), "517") {
			t.Errorf("deferred sibling caller write = %v, want database is locked (517)", errCaller)
		}
		t.Logf("deferred sibling: typed=%v caller=%v", errTyped, errCaller)
		if err := dtx.Rollback(); err != nil {
			t.Errorf("deferred tx rollback: %v", err)
		}

		// Sibling 2: a one-connection pool. The typed call blocks on the
		// POOL (not the file lock) until the context expires, and
		// database/sql has already rolled the tx back.
		sOpts := harness.DefaultOptions()
		sOpts.BusyTimeout = 100 * time.Millisecond
		sOpts.MaxOpenConns = 1
		sOpts.TxLock = "immediate"
		sdb := stage6OpenFixture(t, ctx, sOpts)
		sctx, sCancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer sCancel()
		stx, err := sdb.BeginTx(sctx, nil)
		if err != nil {
			t.Fatalf("single-conn begin: %v", err)
		}
		sTable, err := vec.Open(sdb.SQL(), harness.VectorsTable, dim, vec.Options{Metric: vec.Cosine, Encoding: vec.Binary})
		if err != nil {
			t.Fatalf("vec.Open: %v", err)
		}
		start = time.Now()
		errSingle = sTable.Insert(sctx, stage6A1Rowid, stage6Axis(dim, 9))
		elapsed1C = time.Since(start)
		rollErr = stx.Rollback()
		if errSingle == nil || !strings.Contains(errSingle.Error(), "context deadline exceeded") || elapsed1C >= 700*time.Millisecond {
			t.Errorf("single-conn typed call = %v after %v, want context deadline exceeded ~500 ms", errSingle, elapsed1C)
		}
		if !errors.Is(rollErr, sql.ErrTxDone) {
			t.Errorf("single-conn rollback = %v, want sql.ErrTxDone (database/sql rolled it back already)", rollErr)
		}
		t.Logf("single-conn sibling: %v after %v; rollback: %v", errSingle, elapsed1C, rollErr)
	})

	// ---- 6. Path A2: typed writes outside the caller's tx drift.        ----
	s.runCase(t, []string{stage6AreaPathA2}, "path_a2_drift", func(t *testing.T) {
		ctx := context.Background()
		var forwardOrphans, reverseOrphans int
		var forwardOK, reverseOK bool

		// Forward: caller tx reads, typed FTS + vector writes commit for a
		// rowid with NO mapping, a third connection observes them, the
		// caller cannot commit (stale snapshot) and rolls back — the typed
		// rows persist as orphans.
		forward := func(t *testing.T) {
			opts := harness.DefaultOptions()
			opts.MaxOpenConns = 3
			opts.TxLock = ""
			db := stage6OpenFixture(t, ctx, opts)
			dim := db.Opts.VectorDim
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			var n int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.SearchMappingTable).Scan(&n); err != nil {
				t.Fatalf("caller read: %v", err)
			}
			index, err := fts.Open[int64, string](db.SQL(), harness.FTSTable)
			if err != nil {
				t.Fatalf("fts.Open: %v", err)
			}
			table, err := vec.Open(db.SQL(), harness.VectorsTable, dim, vec.Options{Metric: vec.Cosine, Encoding: vec.Binary})
			if err != nil {
				t.Fatalf("vec.Open: %v", err)
			}
			if err := index.Insert(ctx, fts.Attr[int64, string]{Key: stage6A2Rowid, Value: "typed orphan probe text"}); err != nil {
				t.Fatalf("typed fts write: %v", err)
			}
			if err := table.Insert(ctx, stage6A2Rowid, stage6Axis(dim, 9)); err != nil {
				t.Fatalf("typed vector write: %v", err)
			}
			observer, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin observer: %v", err)
			}
			t.Cleanup(func() { _ = observer.Close() })
			var ftsN, vecN, mapN int
			if err := observer.QueryRowContext(ctx,
				"SELECT (SELECT count(*) FROM "+harness.FTSTable+" WHERE rowid = "+fmt.Sprint(stage6A2Rowid)+"),"+
					"(SELECT count(*) FROM "+harness.VectorsTable+" WHERE rowid = "+fmt.Sprint(stage6A2Rowid)+"),"+
					"(SELECT count(*) FROM "+harness.SearchMappingTable+" WHERE search_id = "+fmt.Sprint(stage6A2Rowid)+")").
				Scan(&ftsN, &vecN, &mapN); err != nil {
				t.Fatalf("observer read: %v", err)
			}
			if ftsN != 1 || vecN != 1 || mapN != 0 {
				t.Errorf("observer before commit: fts=%d vec=%d mapping=%d, want 1/1/0 (typed rows visible early)",
					ftsN, vecN, mapN)
			}
			// Release the pinned connection before the pool is closed for
			// the reopen (its t.Cleanup close is a no-op then).
			if err := observer.Close(); err != nil {
				t.Logf("observer close: %v", err)
			}
			// The caller's stale tx cannot write anymore.
			_, errCaller := tx.ExecContext(ctx, "INSERT INTO "+harness.NodesTable+
				" (id, kind, properties) VALUES ('node:s6-a2','Chunk','{}')")
			if errCaller == nil || !strings.Contains(errCaller.Error(), "517") {
				t.Errorf("caller write after typed commits = %v, want database is locked (517)", errCaller)
			}
			if err := tx.Rollback(); err != nil {
				t.Errorf("caller rollback: %v", err)
			}
			t.Logf("forward: typed rows visible early (fts=%d vec=%d mapping=%d), caller write: %v", ftsN, vecN, mapN, errCaller)

			db = db.Reopen(t)
			rep, err := store.Audit(ctx, db, stage6FixtureExpectations(dim), nil, nil)
			if err != nil {
				t.Fatalf("forward audit: %v", err)
			}
			forwardOK = rep.OK()
			forwardOrphans = rep.OrphanIndexRows
			if forwardOK || forwardOrphans != 2 || rep.Bijection.OK {
				stage6DumpFindings(t, rep)
				t.Errorf("forward drift: OK=%v orphans=%d, want failure with exactly 2 orphan index rows", forwardOK, forwardOrphans)
			}
		}

		// Reverse: the graph rows of a new chunk commit first (node + edge
		// + mapping, no index rows), the typed FTS insert succeeds, and the
		// typed vector step fails on a duplicate rowid — the reopened
		// database audits a mapping row without a vector row.
		reverse := func(t *testing.T) {
			opts := harness.DefaultOptions()
			opts.MaxOpenConns = 3
			opts.TxLock = ""
			db := stage6OpenFixture(t, ctx, opts)
			dim := db.Opts.VectorDim
			if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
				if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{ID: stage6OrphanChunkID, Kind: harness.KindChunk,
					Props: map[string]any{harness.PropText: "孤儿分块文本", harness.PropStatus: "active"}}); err != nil {
					return err
				}
				if err := harness.InsertEdge(ctx, q, harness.Edge{From: "doc:kg", To: stage6OrphanChunkID, Kind: harness.RelHasChunk}); err != nil {
					return err
				}
				_, err := q.ExecContext(ctx, "INSERT INTO "+harness.SearchMappingTable+"(node_id) VALUES (?)", stage6OrphanChunkID)
				return err
			}); err != nil {
				t.Fatalf("commit graph rows: %v", err)
			}
			searchID, err := harness.SearchID(ctx, db, stage6OrphanChunkID)
			if err != nil {
				t.Fatalf("search id: %v", err)
			}
			index, err := fts.Open[int64, string](db.SQL(), harness.FTSTable)
			if err != nil {
				t.Fatalf("fts.Open: %v", err)
			}
			table, err := vec.Open(db.SQL(), harness.VectorsTable, dim, vec.Options{Metric: vec.Cosine, Encoding: vec.Binary})
			if err != nil {
				t.Fatalf("vec.Open: %v", err)
			}
			errTypedFTS := index.Insert(ctx, fts.Attr[int64, string]{Key: searchID, Value: "typed orphan fts text"})
			if errTypedFTS != nil {
				t.Errorf("typed fts insert should succeed: %v", errTypedFTS)
			}
			// The vector step fails: rowid 1 already exists (vec0 has no
			// INSERT OR REPLACE).
			errTypedVec := table.Insert(ctx, 1, stage6Axis(dim, 9))
			if errTypedVec == nil || !strings.Contains(errTypedVec.Error(), "UNIQUE constraint failed on chunk_vectors primary key") {
				t.Errorf("typed vector duplicate insert = %v, want a vec0 primary key rejection", errTypedVec)
			}
			t.Logf("reverse: search_id=%d typed fts=%v typed vec=%v", searchID, errTypedFTS, errTypedVec)

			db = db.Reopen(t)
			expect := stage6FixtureExpectations(dim)
			expect[stage6OrphanChunkID] = store.ChunkExpectation{
				Text: "孤儿分块文本", Vector: stage6Axis(dim, 9), ProbeTerm: "孤儿",
			}
			rep, err := store.Audit(ctx, db, expect, nil, nil)
			if err != nil {
				t.Fatalf("reverse audit: %v", err)
			}
			reverseOK = rep.OK()
			reverseOrphans = rep.OrphanIndexRows
			if reverseOK || reverseOrphans != 1 || rep.Content.OK {
				stage6DumpFindings(t, rep)
				t.Errorf("reverse drift: OK=%v orphans=%d content=%v, want failure with exactly 1 orphan (mapping without vector)",
					reverseOK, reverseOrphans, rep.Content.OK)
			}
		}

		t.Run("forward_typed_commits_then_caller_rolls_back", forward)
		t.Run("reverse_graph_commits_then_vector_fails", reverse)

		// Drift counts as detected only when both scenarios ran to their
		// audited end: a subtest that aborted leaves its counters at 0.
		drift := !forwardOK && forwardOrphans == 2 && !reverseOK && reverseOrphans == 1
		status := "no_drift"
		if drift {
			status = "drift_detected"
		}
		harness.EmitValue(t, report.Stage6, report.S6PathA2Status, status)
		harness.Emit(t, report.Stage6, report.S6PathA2OrphanRows, forwardOrphans+reverseOrphans)
		harness.EmitValue(t, report.Stage6, "path_a2_classification",
			"expected typed API transaction boundary: typed writes commit independently of the caller's *sql.Tx")
		if !drift {
			t.Errorf("typed-API drift not detected: forward OK=%v (%d orphans), reverse OK=%v (%d orphans)",
				forwardOK, forwardOrphans, reverseOK, reverseOrphans)
		}
	})

	// ---- 7. Constraint violations roll the whole Path B tx back.       ----
	s.runCase(t, []string{stage6AreaConstraint}, "constraint_rollback", func(t *testing.T) {
		ctx := context.Background()
		db := stage6OpenFixture(t, ctx)
		dim := db.Opts.VectorDim
		before, err := store.TakeSnapshot(ctx, db)
		if err != nil {
			t.Fatalf("baseline snapshot: %v", err)
		}

		status := report.StatusFail
		defer func() { harness.EmitValue(t, report.Stage6, report.S6ConstraintRollback, status) }()

		// (a) The writer receives a chunk id that already exists: the
		// chunk-node insert fails first (PRIMARY KEY), the whole tx rolls
		// back. Either constraint error is accepted — the point is the
		// all-or-nothing rollback, not which store raised it.
		_, err = store.Write(ctx, db.SQL(), db.Opts, store.OpCreate, store.ChunkInput{
			ID: "chunk:kg-1", Text: stage6CreateText, Status: "active",
			Vector: harness.HashVector(stage6CreateText, dim),
		}, 0, nil)
		if err == nil || !strings.Contains(err.Error(), "constraint failed") {
			t.Errorf("duplicate chunk id via writer = %v, want a constraint failure", err)
		} else {
			t.Logf("duplicate chunk id: %v", err)
		}

		// (b) The search_mapping.node_id UNIQUE constraint, raised directly
		// inside a Path-B-style transaction.
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO "+harness.SearchMappingTable+"(node_id) VALUES ('chunk:kg-1')")
		if err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed: search_mapping.node_id") {
			t.Errorf("duplicate mapping = %v, want UNIQUE constraint failed: search_mapping.node_id", err)
		} else {
			t.Logf("duplicate mapping: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback after duplicate mapping: %v", err)
		}

		// (c) The ON DELETE RESTRICT foreign keys: deleting a referenced
		// chunk node while its edges and mapping remain is rejected.
		tx, err = db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM "+harness.NodesTable+" WHERE id = 'chunk:kg-1'")
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
			t.Errorf("restrict delete = %v, want FOREIGN KEY constraint failed", err)
		} else {
			t.Logf("restrict delete: %v", err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback after restrict delete: %v", err)
		}

		// Zero drift: reopen and audit against the baseline snapshot.
		db = db.Reopen(t)
		rep, err := store.Audit(ctx, db, stage6FixtureExpectations(dim), nil, &before)
		if err != nil {
			t.Fatalf("post-rollback audit: %v", err)
		}
		if !rep.OK() {
			stage6DumpFindings(t, rep)
			t.Errorf("constraint rollback left drift: OK=%v", rep.OK())
		}
		status = stage6Status(rep.OK())
	})

	// ---- 8. Concurrent read-modify-write: queueing under BEGIN         ----
	// ----    IMMEDIATE and the explicit-error variant.                 ----
	s.runCase(t, []string{stage6AreaConcurrent}, "concurrent_rmw", func(t *testing.T) {
		ctx := context.Background()

		// readStatus runs on pool connections AND inside writer goroutines,
		// so it never touches the testing.T of the subtest: callers on the
		// test goroutine wrap it with mustRead (t.Fatalf), goroutines
		// degrade an error into a sentinel string that fails the assertions.
		readStatus := func(q harness.DBTX, node string) (string, error) {
			var status string
			if err := q.QueryRowContext(ctx,
				"SELECT json_extract(properties, '$."+harness.PropStatus+"') FROM "+harness.NodesTable+
					" WHERE id = ?", node).Scan(&status); err != nil {
				return "", err
			}
			return status, nil
		}
		mustRead := func(q harness.DBTX, node string) string {
			t.Helper()
			status, err := readStatus(q, node)
			if err != nil {
				t.Fatalf("read status of %s: %v", node, err)
			}
			return status
		}

		status := report.StatusFail
		conflicts := 0
		// failed records every soft assertion failure of this subtest, so
		// the status metric never says pass while a t.Errorf fired.
		failed := false
		failf := func(format string, args ...any) {
			failed = true
			t.Errorf(format, args...)
		}
		defer func() {
			harness.EmitValue(t, report.Stage6, report.S6ConcurrentRMW, status)
			harness.Emit(t, report.Stage6, report.S6RMWConflicts, conflicts)
		}()

		// Variant 1: default busy_timeout 5 s — writer B queues behind
		// writer A and both commits succeed. Each hook re-reads the row
		// through its writer's own *sql.Tx: A reads the original value, and
		// B, whose BEGIN IMMEDIATE waited for A's commit, reads A's value.
		{
			opts := harness.DefaultOptions()
			opts.TxLock = "immediate"
			db := stage6OpenFixture(t, ctx, opts)
			dim := db.Opts.VectorDim
			searchID, err := harness.SearchID(ctx, db, "chunk:kg-1")
			if err != nil {
				t.Fatalf("search id chunk:kg-1: %v", err)
			}
			textA := "并发写入者甲的观测文本。"
			textB := "并发写入者乙的观测文本。"
			preA := mustRead(db, "chunk:kg-1")

			locked := make(chan struct{})
			doneA := make(chan error, 1)
			readA := make(chan string, 1)
			go func() {
				hook := func(_ context.Context, tx *sql.Tx, step store.Step) error {
					if step == store.StepNodeProperties {
						close(locked) // A now holds the write lock
						time.Sleep(200 * time.Millisecond)
						if s, err := readStatus(tx, "chunk:kg-1"); err == nil {
							readA <- s
						} else {
							readA <- "read error: " + err.Error()
						}
					}
					return nil
				}
				in := store.ChunkInput{ID: "chunk:kg-1", Text: textA, Status: "from-a",
					Vector: harness.HashVector(textA, dim)}
				doneA <- func() error {
					_, err := store.Write(ctx, db.SQL(), db.Opts, store.OpUpdate, in, searchID, hook)
					return err
				}()
			}()
			<-locked // A holds BEGIN IMMEDIATE; read B's pre-transaction state now
			preB := mustRead(db, "chunk:kg-1")

			var readB string
			hookB := func(_ context.Context, tx *sql.Tx, step store.Step) error {
				if step == store.StepNodeProperties {
					readB = mustRead(tx, "chunk:kg-1")
				}
				return nil
			}
			inB := store.ChunkInput{ID: "chunk:kg-1", Text: textB, Status: "from-b",
				Vector: harness.HashVector(textB, dim)}
			start := time.Now()
			_, errB := store.Write(ctx, db.SQL(), db.Opts, store.OpUpdate, inB, searchID, hookB)
			queued := time.Since(start)
			errA := <-doneA
			inTxA := <-readA

			if errA != nil || errB != nil {
				t.Fatalf("queued variant errors: A=%v B=%v, want both commits to succeed", errA, errB)
			}
			if preA != "active" || preB != "active" {
				failf("pre-transaction reads = %s/%s, want active/active", preA, preB)
			}
			// One read-modify-write collision: B's in-transaction read saw
			// A's committed status, A's saw the original.
			if inTxA != preA {
				conflicts++
			}
			if readB != preB {
				conflicts++
			}
			if readB != "from-a" || inTxA != "active" {
				failf("in-transaction reads = A:%s B:%s, want A:active (pre-A) and B:from-a (post-A)",
					inTxA, readB)
			}
			if got := mustRead(db, "chunk:kg-1"); got != "from-b" {
				failf("final status = %s, want from-b (last committer)", got)
			}
			// Zero drift: the surviving state is exactly B's update over
			// the untouched fixture.
			expect := stage6FixtureExpectations(dim)
			expect["chunk:kg-1"] = store.ChunkExpectation{
				Text: textB, Vector: harness.HashVector(textB, dim), ProbeTerm: "",
			}
			rep, err := store.Audit(ctx, db, expect, nil, nil)
			if err != nil || !rep.OK() {
				stage6DumpFindings(t, rep)
				failf("queued variant audit: OK=%v err=%v", rep.OK(), err)
			}
			harness.Emit(t, report.Stage6, "concurrent_rmw_queued_ms", queued.Milliseconds())
			t.Logf("queued: A=%v B=%v in-tx reads A:%s B:%s conflicts=%d queued=%v",
				errA, errB, inTxA, readB, conflicts, queued)
		}

		// Variant 2: busy_timeout 100 ms — writer A holds the lock ~300 ms
		// and B's write fails explicitly with SQLITE_BUSY, leaving zero
		// drift behind.
		{
			opts := harness.DefaultOptions()
			opts.BusyTimeout = 100 * time.Millisecond
			opts.TxLock = "immediate"
			db := stage6OpenFixture(t, ctx, opts)
			dim := db.Opts.VectorDim
			searchID, err := harness.SearchID(ctx, db, "chunk:kg-1")
			if err != nil {
				t.Fatalf("search id chunk:kg-1: %v", err)
			}
			textA := "并发长锁写入者的观测文本。"

			locked := make(chan struct{})
			doneA := make(chan error, 1)
			go func() {
				hook := func(_ context.Context, _ *sql.Tx, step store.Step) error {
					if step == store.StepNodeProperties {
						close(locked)
						time.Sleep(300 * time.Millisecond)
					}
					return nil
				}
				in := store.ChunkInput{ID: "chunk:kg-1", Text: textA, Status: "holding",
					Vector: harness.HashVector(textA, dim)}
				doneA <- func() error {
					_, err := store.Write(ctx, db.SQL(), db.Opts, store.OpUpdate, in, searchID, hook)
					return err
				}()
			}()
			<-locked
			bctx, bCancel := context.WithTimeout(ctx, 500*time.Millisecond)
			inB := store.ChunkInput{ID: "chunk:kg-1", Text: "并发短超时写入者的观测文本。", Status: "blocked",
				Vector: harness.HashVector("并发短超时写入者的观测文本。", dim)}
			start := time.Now()
			_, errB := store.Write(bctx, db.SQL(), db.Opts, store.OpUpdate, inB, searchID, nil)
			took := time.Since(start)
			bCancel()
			errA := <-doneA

			if errB == nil || !strings.Contains(errB.Error(), "SQLITE_BUSY") {
				failf("timeout variant B = %v after %v, want SQLITE_BUSY within 500 ms", errB, took)
			} else if took >= 500*time.Millisecond {
				failf("timeout variant B took %v, want a fast explicit error", took)
			}
			if errA != nil {
				failf("timeout variant A = %v, want a successful commit", errA)
			}
			t.Logf("timeout: B=%v after %v, A=%v", errB, took, errA)
			harness.EmitValue(t, report.Stage6, "concurrent_rmw_timeout_error", func() string {
				if errB != nil {
					return errB.Error()
				}
				return "none"
			}())

			// Zero drift: only A's committed update survives.
			expect := stage6FixtureExpectations(dim)
			expect["chunk:kg-1"] = store.ChunkExpectation{
				Text: textA, Vector: harness.HashVector(textA, dim), ProbeTerm: "",
			}
			rep, err := store.Audit(ctx, db, expect, nil, nil)
			if err != nil || !rep.OK() {
				stage6DumpFindings(t, rep)
				failf("timeout variant audit: OK=%v err=%v", rep.OK(), err)
			}
		}

		if conflicts == 1 && !failed {
			status = report.StatusPass
		}
	})

	// ---- Stage 6 metrics (emitted exactly once) -----------------------------

	// Every case must pass for status=pass; the status is computed from the
	// case results, never hard-coded.
	stage6StatusValue := report.StatusPass
	if s.total != s.passed {
		stage6StatusValue = report.StatusFail
	}

	harness.EmitValue(t, report.Stage6, report.MMode, harness.Mode())
	harness.Emit(t, report.Stage6, "cases_total", s.total)
	harness.Emit(t, report.Stage6, "cases_passed", s.passed)
	harness.EmitValue(t, report.Stage6, report.MStatus, stage6StatusValue)
}
