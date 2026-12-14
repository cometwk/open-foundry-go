// This file adds the write side of the five-store pipeline to package store:
// a five-dimension consistency auditor for a (re)opened database, and the
// Path B chunk writer that keeps nodes, edges, search_mapping, the FTS5
// index and the vec0 index inside one caller-owned *sql.Tx, with a fault
// hook before every step for the stage 6 injection tests.
//
// The typed gosqlite.org APIs cannot join a caller's transaction: both
// fts.Open and vec.Open accept a *sql.DB only (fts/fts.go, vec/table.go of
// gosqlite.org v0.14.0 — a *sql.Tx does not compile), and every
// Index.Insert / Table.Insert opens its own transaction through
// db.BeginTx. A typed write therefore commits or fails independently of
// the caller's *sql.Tx. The writer below is the consistent alternative:
// raw SQL on the caller's transaction, with fault injection done in this
// Go orchestration layer (no extra database/sql driver registration, per
// docs/solutions/architecture-patterns/go-runtime-mysql-obda-pipeline.md).
//
// Behaviors relied on below were probed against the pinned libraries
// (gosqlite.org v0.14.0) and are asserted by poc/stage6_tx_test.go:
//
//   - PRAGMA foreign_key_check returns zero rows on a consistent database
//     and reports (table, rowid, parent, fkid) rows for edges inserted with
//     foreign_keys disabled; PRAGMA integrity_check returns "ok", and the
//     FTS5 'integrity-check' command ("INSERT INTO chunk_fts(chunk_fts)
//     VALUES('integrity-check')") errors once the chunk_fts_content shadow
//     row has been tampered with.
//   - A vec0 float[N] column stores the bound blob verbatim, so the stored
//     bytes equal harness.EncodeVector's output, and vec.Encode(v,
//     vec.Binary) binds the identical bytes under the vec_f32(?)
//     placeholder.
//   - vec0 has no INSERT OR REPLACE (a duplicate rowid is a UNIQUE
//     constraint error) and UPDATE / DELETE of a missing rowid are silent
//     no-ops, so the writer checks RowsAffected on the vector UPDATE and on
//     every DELETE of the delete path.
//   - Inside one *sql.Tx, MATCH and KNN observe the transaction's own
//     uncommitted writes; after a rollback the previous rows are back.

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"gosqlite.org/vec"

	"github.com/openfoundry/poc/internal/harness"
)

// diffCap bounds the per-store entry count of Snapshot.Diff so a large
// divergence cannot flood the audit log.
const diffCap = 8

// knnProbeK is the KNN depth of the auditor's live rank-1 probes: the
// expected rowid must be the nearest neighbor, not merely present.
const knnProbeK = 5

// ------------------------------------------------------------- snapshot ----

// Snapshot is a canonical, order-independent capture of all five stores: one
// formatted string per row of nodes, edges, search_mapping, chunk_fts and
// chunk_vectors, sorted within each store, plus a SHA-256 digest over the
// sorted rows. The rowid-bearing stores capture their search_id keys, so a
// rolled back AUTOINCREMENT allocation cannot survive inside a digest.
type Snapshot struct {
	// Nodes holds "id|kind|properties" rows sorted lexicographically.
	Nodes []string
	// Edges holds "from_id|to_id|kind|properties" rows sorted lexicographically.
	Edges []string
	// Mappings holds "search_id|node_id" rows sorted lexicographically.
	Mappings []string
	// FTS holds "rowid|value" rows sorted lexicographically.
	FTS []string
	// Vectors holds "rowid|<hex embedding>" rows sorted lexicographically.
	Vectors []string
	// Digest is the SHA-256 of every store's sorted rows in a fixed order;
	// Equal compares digests only.
	Digest string
}

// snapshotRows runs query and renders every row through render into a sorted
// slice of row strings.
func snapshotRows(ctx context.Context, q harness.DBTX, label, query string, render func(rows *sql.Rows) (string, error)) ([]string, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("store: snapshot %s: %w", label, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		row, err := render(rows)
		if err != nil {
			return nil, fmt.Errorf("store: snapshot %s: %w", label, err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: snapshot %s: %w", label, err)
	}
	slices.Sort(out)
	return out, nil
}

// TakeSnapshot captures all five stores behind q into a Snapshot. An empty
// database is a valid snapshot.
func TakeSnapshot(ctx context.Context, q harness.DBTX) (Snapshot, error) {
	var s Snapshot
	var err error
	if s.Nodes, err = snapshotRows(ctx, q, harness.NodesTable,
		"SELECT id, kind, properties FROM "+harness.NodesTable,
		func(rows *sql.Rows) (string, error) {
			var id, kind, props string
			if err := rows.Scan(&id, &kind, &props); err != nil {
				return "", err
			}
			return id + "|" + kind + "|" + props, nil
		}); err != nil {
		return Snapshot{}, err
	}
	if s.Edges, err = snapshotRows(ctx, q, harness.EdgesTable,
		"SELECT from_id, to_id, kind, properties FROM "+harness.EdgesTable,
		func(rows *sql.Rows) (string, error) {
			var from, to, kind, props string
			if err := rows.Scan(&from, &to, &kind, &props); err != nil {
				return "", err
			}
			return from + "|" + to + "|" + kind + "|" + props, nil
		}); err != nil {
		return Snapshot{}, err
	}
	if s.Mappings, err = snapshotRows(ctx, q, harness.SearchMappingTable,
		"SELECT search_id, node_id FROM "+harness.SearchMappingTable,
		func(rows *sql.Rows) (string, error) {
			var id int64
			var node string
			if err := rows.Scan(&id, &node); err != nil {
				return "", err
			}
			return fmt.Sprintf("%d|%s", id, node), nil
		}); err != nil {
		return Snapshot{}, err
	}
	if s.FTS, err = snapshotRows(ctx, q, harness.FTSTable,
		"SELECT rowid, "+harness.FTSColumn+" FROM "+harness.FTSTable,
		func(rows *sql.Rows) (string, error) {
			var id int64
			var value string
			if err := rows.Scan(&id, &value); err != nil {
				return "", err
			}
			return fmt.Sprintf("%d|%s", id, value), nil
		}); err != nil {
		return Snapshot{}, err
	}
	if s.Vectors, err = snapshotRows(ctx, q, harness.VectorsTable,
		"SELECT rowid, "+harness.VectorColumn+" FROM "+harness.VectorsTable,
		func(rows *sql.Rows) (string, error) {
			var id int64
			var blob []byte
			if err := rows.Scan(&id, &blob); err != nil {
				return "", err
			}
			return fmt.Sprintf("%d|%s", id, hex.EncodeToString(blob)), nil
		}); err != nil {
		return Snapshot{}, err
	}
	s.Digest = snapshotDigest(s)
	return s, nil
}

// snapshotDigest hashes the sorted rows of all five stores in a fixed
// section order with a separator between sections.
func snapshotDigest(s Snapshot) string {
	h := sha256.New()
	for _, section := range [][]string{s.Nodes, s.Edges, s.Mappings, s.FTS, s.Vectors} {
		for _, row := range section {
			_, _ = h.Write([]byte(row))
			_, _ = h.Write([]byte{'\n'})
		}
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Equal reports whether other captured the same five-store content. The
// comparison is the digest, which covers every captured row of every store.
func (s Snapshot) Equal(other Snapshot) bool { return s.Digest == other.Digest }

// Diff lists the row-level changes that transform other into s: entries
// prefixed "+" are rows present in s but missing from other, entries
// prefixed "-" are rows present in other but missing from s. At most
// diffCap entries are listed per store, followed by one "... N more" entry
// when the remainder would flood the audit log.
func (s Snapshot) Diff(other Snapshot) []string {
	var out []string
	for _, store := range []struct {
		label      string
		have, want []string
	}{
		{harness.NodesTable, s.Nodes, other.Nodes},
		{harness.EdgesTable, s.Edges, other.Edges},
		{harness.SearchMappingTable, s.Mappings, other.Mappings},
		{harness.FTSTable, s.FTS, other.FTS},
		{harness.VectorsTable, s.Vectors, other.Vectors},
	} {
		wantSet := make(map[string]struct{}, len(store.want))
		for _, row := range store.want {
			wantSet[row] = struct{}{}
		}
		haveSet := make(map[string]struct{}, len(store.have))
		var added, removed []string
		for _, row := range store.have {
			haveSet[row] = struct{}{}
			if _, ok := wantSet[row]; !ok {
				added = append(added, "+ "+store.label+": "+row)
			}
		}
		for _, row := range store.want {
			if _, ok := haveSet[row]; !ok {
				removed = append(removed, "- "+store.label+": "+row)
			}
		}
		rows := append(added, removed...)
		slices.Sort(rows)
		if extra := len(rows) - diffCap; extra > 0 {
			out = append(out, rows[:diffCap]...)
			out = append(out, fmt.Sprintf("... %d more %s rows", extra, store.label))
			continue
		}
		out = append(out, rows...)
	}
	return out
}

// --------------------------------------------------------------- audit ----

// ChunkExpectation is the desired five-store state of one chunk node: its
// node text, indexed text and vector must agree across search_mapping, FTS5
// and vec0. A nil Vector skips the vector byte comparison and the KNN
// probe; an empty ProbeTerm skips the FTS MATCH probe.
type ChunkExpectation struct {
	// Text is the expected nodes.properties text and chunk_fts value.
	Text string
	// Vector is the expected embedding; nil skips the vector checks.
	Vector []float32
	// ProbeTerm is a word that must MATCH this chunk and no other.
	ProbeTerm string
}

// AbsentProbe is a negative live probe: something that must NOT be
// searchable after an operation. Findings are reported under the Content
// dimension.
type AbsentProbe struct {
	// Term is an FTS MATCH expression that must match no row at all.
	Term string
	// Vector is a KNN query whose nearest row must not be NotRowid.
	Vector []float32
	// NotRowid is the rowid the KNN query must not rank first.
	NotRowid int64
}

// Findings is the verdict of one audit dimension: OK plus a human-readable
// detail line per violated expectation.
type Findings struct {
	// OK is true when the dimension found no violation.
	OK bool
	// Details lists one line per violation, empty when OK.
	Details []string
}

// AuditReport aggregates the five audit dimensions. OrphanIndexRows counts
// index and graph rows outside the bijection regardless of the per-dimension
// verdicts: FTS or vec0 rows without a search_mapping row, search_mapping
// rows without an FTS or vec0 row, and chunk nodes without a search_mapping
// row.
type AuditReport struct {
	// Bijection is dimension 1: search_id set equality across
	// search_mapping, chunk_fts and chunk_vectors, and node_id set equality
	// with the kind='Chunk' nodes.
	Bijection Findings
	// Edges is dimension 2: PRAGMA foreign_key_check empty and no edge
	// endpoint missing from nodes.
	Edges Findings
	// Content is dimension 3: per-row text/vector agreement plus the live
	// MATCH / KNN probes and the caller's negative AbsentProbes.
	Content Findings
	// Integrity is dimension 4: the FTS5 integrity-check command and
	// PRAGMA integrity_check pass.
	Integrity Findings
	// Snapshot is dimension 5: the current five-store capture equals the
	// before snapshot. Always OK when Audit ran with before == nil.
	Snapshot Findings
	// OrphanIndexRows is the orphan count defined on the type.
	OrphanIndexRows int
}

// OK reports whether all five dimensions passed.
func (r AuditReport) OK() bool {
	return r.Bijection.OK && r.Edges.OK && r.Content.OK && r.Integrity.OK && r.Snapshot.OK
}

// Audit runs the five-dimension audit against q (usually a freshly reopened
// database pool). Dimensions 1-4 always run; the Content dimension checks
// every expect entry's text, vector bytes, MATCH probe and KNN rank-1 probe
// plus every absent probe, and, when before is non-nil, dimension 5
// re-captures the stores and requires exact equality with before. Query
// plumbing failures are returned as errors; semantic violations are
// collected in the findings.
func Audit(ctx context.Context, q harness.DBTX, expect map[string]ChunkExpectation, absent []AbsentProbe, before *Snapshot) (AuditReport, error) {
	var report AuditReport
	bijection, orphans, err := auditBijection(ctx, q)
	if err != nil {
		return AuditReport{}, err
	}
	report.Bijection = bijection
	report.OrphanIndexRows = orphans
	if report.Edges, err = auditEdges(ctx, q); err != nil {
		return AuditReport{}, err
	}
	if report.Content, err = auditContent(ctx, q, expect, absent); err != nil {
		return AuditReport{}, err
	}
	if report.Integrity, err = auditIntegrity(ctx, q); err != nil {
		return AuditReport{}, err
	}
	if before != nil {
		now, err := TakeSnapshot(ctx, q)
		if err != nil {
			return AuditReport{}, err
		}
		if !now.Equal(*before) {
			report.Snapshot = Findings{Details: now.Diff(*before)}
		} else {
			report.Snapshot = Findings{OK: true}
		}
	} else {
		report.Snapshot = Findings{OK: true}
	}
	return report, nil
}

// queryIDSet runs a single-column integer query and collects the values into
// a set, so set comparisons never depend on row order.
func queryIDSet(ctx context.Context, q harness.DBTX, label, query string) (map[int64]struct{}, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("store: audit %s: %w", label, err)
	}
	defer rows.Close()
	set := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: audit %s: %w", label, err)
		}
		set[id] = struct{}{}
	}
	return set, rows.Err()
}

// auditBijection is dimension 1: the search_id sets of search_mapping,
// chunk_fts and chunk_vectors must coincide, the node_id set of
// search_mapping must coincide with the kind='Chunk' nodes, and every mapped
// node must be a chunk. It also computes the OrphanIndexRows count.
func auditBijection(ctx context.Context, q harness.DBTX) (Findings, int, error) {
	f := Findings{OK: true}
	mappingIDs := make(map[int64]struct{})
	mappingNode := make(map[int64]string)
	rows, err := q.QueryContext(ctx, "SELECT search_id, node_id FROM "+harness.SearchMappingTable)
	if err != nil {
		return f, 0, fmt.Errorf("store: audit mapping: %w", err)
	}
	for rows.Next() {
		var id int64
		var node string
		if err := rows.Scan(&id, &node); err != nil {
			rows.Close()
			return f, 0, fmt.Errorf("store: audit mapping: %w", err)
		}
		mappingIDs[id] = struct{}{}
		mappingNode[id] = node
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return f, 0, fmt.Errorf("store: audit mapping: %w", err)
	}
	rows.Close()

	ftsSet, err := queryIDSet(ctx, q, harness.FTSTable, "SELECT rowid FROM "+harness.FTSTable)
	if err != nil {
		return f, 0, err
	}
	vecSet, err := queryIDSet(ctx, q, harness.VectorsTable, "SELECT rowid FROM "+harness.VectorsTable)
	if err != nil {
		return f, 0, err
	}

	chunkNodes := make(map[string]struct{})
	nodeKind := make(map[string]string)
	rows, err = q.QueryContext(ctx, "SELECT id, kind FROM "+harness.NodesTable)
	if err != nil {
		return f, 0, fmt.Errorf("store: audit nodes: %w", err)
	}
	for rows.Next() {
		var id, kind string
		if err := rows.Scan(&id, &kind); err != nil {
			rows.Close()
			return f, 0, fmt.Errorf("store: audit nodes: %w", err)
		}
		nodeKind[id] = kind
		if kind == harness.KindChunk {
			chunkNodes[id] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return f, 0, fmt.Errorf("store: audit nodes: %w", err)
	}
	rows.Close()

	orphans := 0
	for id := range ftsSet {
		if _, ok := mappingIDs[id]; !ok {
			f.OK = false
			orphans++
			f.Details = append(f.Details, fmt.Sprintf("chunk_fts rowid %d has no search_mapping row", id))
		}
	}
	for id := range vecSet {
		if _, ok := mappingIDs[id]; !ok {
			f.OK = false
			orphans++
			f.Details = append(f.Details, fmt.Sprintf("chunk_vectors rowid %d has no search_mapping row", id))
		}
	}
	mappedNodes := make(map[string]struct{}, len(mappingNode))
	for id, node := range mappingNode {
		_, inFTS := ftsSet[id]
		_, inVec := vecSet[id]
		if !inFTS || !inVec {
			orphans++ // counted once per mapping row
			f.OK = false
			f.Details = append(f.Details, fmt.Sprintf("search_mapping %d (node %s) lacks an index row (fts %v, vec %v)", id, node, inFTS, inVec))
		}
		mappedNodes[node] = struct{}{}
		kind, ok := nodeKind[node]
		switch {
		case !ok:
			f.OK = false
			f.Details = append(f.Details, fmt.Sprintf("search_mapping %d maps missing node %s", id, node))
		case kind != harness.KindChunk:
			f.OK = false
			f.Details = append(f.Details, fmt.Sprintf("search_mapping %d maps %s node %s", id, kind, node))
		}
	}
	for node := range chunkNodes {
		if _, ok := mappedNodes[node]; !ok {
			f.OK = false
			orphans++
			f.Details = append(f.Details, fmt.Sprintf("chunk node %s has no search_mapping row", node))
		}
	}
	return f, orphans, nil
}

// auditEdges is dimension 2: PRAGMA foreign_key_check must return zero rows
// and every edge endpoint must exist in nodes (the latter also catches
// rows that foreign_key_check can no longer attribute after a purge).
func auditEdges(ctx context.Context, q harness.DBTX) (Findings, error) {
	f := Findings{OK: true}
	rows, err := q.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return f, fmt.Errorf("store: audit foreign_key_check: %w", err)
	}
	for rows.Next() {
		var table, parent string
		var rowid, fkid int64
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			rows.Close()
			return f, fmt.Errorf("store: audit foreign_key_check: %w", err)
		}
		f.OK = false
		f.Details = append(f.Details, fmt.Sprintf("foreign_key_check: table %s rowid %d violates %s (fkid %d)", table, rowid, parent, fkid))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return f, fmt.Errorf("store: audit foreign_key_check: %w", err)
	}
	rows.Close()

	nodeSet := make(map[string]struct{})
	rows, err = q.QueryContext(ctx, "SELECT id FROM "+harness.NodesTable)
	if err != nil {
		return f, fmt.Errorf("store: audit nodes: %w", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return f, fmt.Errorf("store: audit nodes: %w", err)
		}
		nodeSet[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return f, fmt.Errorf("store: audit nodes: %w", err)
	}
	rows.Close()

	rows, err = q.QueryContext(ctx, "SELECT from_id, to_id FROM "+harness.EdgesTable)
	if err != nil {
		return f, fmt.Errorf("store: audit edges: %w", err)
	}
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			rows.Close()
			return f, fmt.Errorf("store: audit edges: %w", err)
		}
		for _, end := range []struct{ role, id string }{{"from_id", from}, {"to_id", to}} {
			if _, ok := nodeSet[end.id]; !ok {
				f.OK = false
				f.Details = append(f.Details, fmt.Sprintf("edge %s endpoint %s missing from nodes", end.role, end.id))
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return f, fmt.Errorf("store: audit edges: %w", err)
	}
	rows.Close()
	return f, nil
}

// auditContent is dimension 3: for every search_mapping row the FTS value
// must equal the node's $.text property; every expect entry's indexed text,
// stored vector bytes, MATCH probe term and KNN rank-1 position must agree;
// every absent probe must not be searchable.
func auditContent(ctx context.Context, q harness.DBTX, expect map[string]ChunkExpectation, absent []AbsentProbe) (Findings, error) {
	f := Findings{OK: true}
	seen := make(map[string]bool, len(expect))
	rows, err := q.QueryContext(ctx,
		"SELECT m.search_id, m.node_id, idx."+harness.FTSColumn+", json_extract(n.properties, '$."+harness.PropText+"'), n.kind "+
			"FROM "+harness.SearchMappingTable+" m "+
			"LEFT JOIN "+harness.FTSTable+" idx ON idx.rowid = m.search_id "+
			"LEFT JOIN "+harness.NodesTable+" n ON n.id = m.node_id "+
			"ORDER BY m.search_id")
	if err != nil {
		return f, fmt.Errorf("store: audit content: %w", err)
	}
	type mappingRow struct {
		searchID int64
		nodeID   string
		ftsValue sql.NullString
		text     sql.NullString
		kind     sql.NullString
	}
	var mappings []mappingRow
	for rows.Next() {
		var m mappingRow
		if err := rows.Scan(&m.searchID, &m.nodeID, &m.ftsValue, &m.text, &m.kind); err != nil {
			rows.Close()
			return f, fmt.Errorf("store: audit content: %w", err)
		}
		mappings = append(mappings, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return f, fmt.Errorf("store: audit content: %w", err)
	}
	rows.Close()

	for _, m := range mappings {
		seen[m.nodeID] = true
		label := fmt.Sprintf("search_id %d (node %s)", m.searchID, m.nodeID)
		switch {
		case !m.kind.Valid:
			f.OK = false
			f.Details = append(f.Details, label+": node is missing from nodes")
			continue
		case !m.ftsValue.Valid:
			f.OK = false
			f.Details = append(f.Details, label+": no chunk_fts row")
			continue
		}
		if m.ftsValue.String != m.text.String {
			f.OK = false
			f.Details = append(f.Details, label+": chunk_fts value disagrees with nodes.properties text")
		}
		exp, watched := expect[m.nodeID]
		if !watched {
			continue
		}
		if m.ftsValue.String != exp.Text {
			f.OK = false
			f.Details = append(f.Details, label+": indexed text disagrees with the expectation")
		}
		if exp.Vector != nil {
			var blob []byte
			err := q.QueryRowContext(ctx, "SELECT "+harness.VectorColumn+" FROM "+harness.VectorsTable+" WHERE rowid = ?", m.searchID).Scan(&blob)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				f.OK = false
				f.Details = append(f.Details, label+": no chunk_vectors row")
			case err != nil:
				return f, fmt.Errorf("store: audit content: %w", err)
			case !bytes.Equal(blob, harness.EncodeVector(exp.Vector)):
				f.OK = false
				f.Details = append(f.Details, label+": stored embedding bytes disagree with the expectation")
			}
		}
		if exp.ProbeTerm != "" {
			hits, err := harness.FTSSearch(ctx, q, exp.ProbeTerm, knnProbeK)
			if err != nil {
				return f, fmt.Errorf("store: audit content: %w", err)
			}
			if len(hits) != 1 || hits[0] != m.searchID {
				f.OK = false
				f.Details = append(f.Details, fmt.Sprintf("%s: MATCH %q = %v, want exactly [%d]", label, exp.ProbeTerm, hits, m.searchID))
			}
		}
		if exp.Vector != nil {
			knn, err := harness.VectorKNN(ctx, q, exp.Vector, knnProbeK)
			if err != nil {
				return f, fmt.Errorf("store: audit content: %w", err)
			}
			if len(knn) == 0 || knn[0] != m.searchID {
				f.OK = false
				f.Details = append(f.Details, fmt.Sprintf("%s: KNN rank 1 = %v, want [%d]", label, knn, m.searchID))
			}
		}
	}
	for node := range expect {
		if seen[node] {
			continue
		}
		f.OK = false
		f.Details = append(f.Details, fmt.Sprintf("chunk %s has no search_mapping row", node))
	}
	for _, probe := range absent {
		if probe.Term != "" {
			hits, err := harness.FTSSearch(ctx, q, probe.Term, knnProbeK)
			if err != nil {
				return f, fmt.Errorf("store: audit content: %w", err)
			}
			if len(hits) != 0 {
				f.OK = false
				f.Details = append(f.Details, fmt.Sprintf("negative probe: MATCH %q hit %v, want no rows", probe.Term, hits))
			}
		}
		if probe.Vector != nil {
			knn, err := harness.VectorKNN(ctx, q, probe.Vector, knnProbeK)
			if err != nil {
				return f, fmt.Errorf("store: audit content: %w", err)
			}
			if len(knn) > 0 && knn[0] == probe.NotRowid {
				f.OK = false
				f.Details = append(f.Details, fmt.Sprintf("negative probe: KNN nearest of the absent vector is rowid %d, want any other row", probe.NotRowid))
			}
		}
	}
	return f, nil
}

// auditIntegrity is dimension 4: the FTS5 integrity-check command must not
// error and PRAGMA integrity_check must answer "ok". An integrity-check
// error is a finding, not a Go error, so a corrupted index still audits
// instead of aborting the run.
func auditIntegrity(ctx context.Context, q harness.DBTX) (Findings, error) {
	f := Findings{OK: true}
	if _, err := q.ExecContext(ctx, "INSERT INTO "+harness.FTSTable+"("+harness.FTSTable+") VALUES('integrity-check')"); err != nil {
		f.OK = false
		f.Details = append(f.Details, "FTS5 integrity-check failed: "+err.Error())
	}
	var check string
	if err := q.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return f, fmt.Errorf("store: audit integrity_check: %w", err)
	}
	if check != "ok" {
		f.OK = false
		f.Details = append(f.Details, "PRAGMA integrity_check = "+check+", want ok")
	}
	return f, nil
}

// --------------------------------------------------------------- writer ----

// Step names one fault point of a Path B write operation, in execution
// order. A Hook observes (and may abort) the operation immediately before
// each step runs.
type Step string

// The fault points of the three write operations.
const (
	// StepChunkNode inserts the kind='Chunk' nodes row (CreateChunk).
	StepChunkNode Step = "chunk_node"
	// StepGraphEdges inserts the HAS_CHUNK and ABOUT edges (CreateChunk).
	StepGraphEdges Step = "graph_edges"
	// StepMapping allocates the search_mapping row (CreateChunk).
	StepMapping Step = "mapping"
	// StepFTS writes the chunk_fts row (create: INSERT; update: explicit
	// DELETE + INSERT; delete: DELETE).
	StepFTS Step = "fts"
	// StepVector writes the chunk_vectors row (create: INSERT; update:
	// UPDATE; delete: DELETE).
	StepVector Step = "vector"
	// StepNodeProperties rewrites the nodes.properties document
	// (UpdateChunk).
	StepNodeProperties Step = "node_properties"
	// StepEdgesDelete removes every edge touching the chunk (DeleteChunk;
	// the ON DELETE RESTRICT foreign keys require edges to go first).
	StepEdgesDelete Step = "edges_delete"
	// StepNodeDelete removes the chunk nodes row (DeleteChunk).
	StepNodeDelete Step = "node_delete"
)

// Op selects the write operation.
type Op string

// The three Path B operations.
const (
	// OpCreate adds a new chunk with its graph edges and index rows.
	OpCreate Op = "create"
	// OpUpdate rewrites the text, properties and vector of an existing chunk.
	OpUpdate Op = "update"
	// OpDelete removes a chunk from all five stores.
	OpDelete Op = "delete"
)

// Steps returns the fault points of op in execution order: create runs
// chunk_node, graph_edges, mapping, fts, vector; update runs
// node_properties, fts, vector; delete runs fts, vector, mapping,
// edges_delete, node_delete. An unknown op yields nil.
func Steps(op Op) []Step {
	switch op {
	case OpCreate:
		return []Step{StepChunkNode, StepGraphEdges, StepMapping, StepFTS, StepVector}
	case OpUpdate:
		return []Step{StepNodeProperties, StepFTS, StepVector}
	case OpDelete:
		return []Step{StepFTS, StepVector, StepMapping, StepEdgesDelete, StepNodeDelete}
	default:
		return nil
	}
}

// Hook runs immediately BEFORE each step of a write, inside the write's
// transaction: tx is the *sql.Tx the step is about to write through, so a
// hook reads what earlier steps wrote, or the last committed state once the
// transaction has the write lock. A non-nil error aborts the operation and
// rolls the transaction back; the error is wrapped, so errors.Is still
// matches the injected sentinel. A nil Hook runs every step.
type Hook func(ctx context.Context, tx *sql.Tx, step Step) error

// ChunkInput is the business-level input of one chunk write. ID is the chunk
// node id (the delete/update target as well as the create key); Vector is
// required for create and update — the writer never writes a placeholder
// vector. Props merges extra node properties over the text/status document.
type ChunkInput struct {
	// ID is the chunk node id.
	ID string
	// Text is the chunk text written to nodes.properties and chunk_fts.
	Text string
	// Status is the chunk status property.
	Status string
	// DocumentID is the HAS_CHUNK parent; empty skips the edge.
	DocumentID string
	// Topics lists ABOUT targets.
	Topics []string
	// Vector is the embedding written to chunk_vectors.
	Vector []float32
	// Props carries additional node properties merged over text and status.
	Props map[string]any
}

// runHook invokes hook for step inside tx, wrapping a rejection with the step
// name so callers see where the fault was injected. A nil hook is a
// pass-through.
func runHook(ctx context.Context, tx *sql.Tx, hook Hook, step Step) error {
	if hook == nil {
		return nil
	}
	if err := hook(ctx, tx, step); err != nil {
		return fmt.Errorf("store: fault injected before step %s: %w", step, err)
	}
	return nil
}

// chunkProps renders the nodes.properties document of in: text and status
// plus every extra property of in.Props.
func chunkProps(in ChunkInput) map[string]any {
	props := map[string]any{
		harness.PropText:   in.Text,
		harness.PropStatus: in.Status,
	}
	for k, v := range in.Props {
		props[k] = v
	}
	return props
}

// CreateChunk writes a new chunk and its index rows inside tx, in five
// steps: chunk node, graph edges (HAS_CHUNK to in.DocumentID when set and
// ABOUT to every topic), the search_mapping row (whose AUTOINCREMENT key
// becomes the search_id), the chunk_fts row and the chunk_vectors row, both
// keyed by that search_id. The vector travels through vec.Encode with the
// vec.Binary encoding (vec_f32(?)). Every hook rejection aborts tx's work.
func CreateChunk(ctx context.Context, tx *sql.Tx, o harness.Options, in ChunkInput, hook Hook) (int64, error) {
	if in.ID == "" {
		return 0, fmt.Errorf("store: create chunk: ID is required")
	}
	if len(in.Vector) == 0 {
		return 0, fmt.Errorf("store: create chunk %s: Vector is required", in.ID)
	}
	if err := runHook(ctx, tx, hook, StepChunkNode); err != nil {
		return 0, err
	}
	if err := harness.InsertNode(ctx, tx, o, harness.Node{ID: in.ID, Kind: harness.KindChunk, Props: chunkProps(in)}); err != nil {
		return 0, fmt.Errorf("store: step %s: %w", StepChunkNode, err)
	}
	if err := runHook(ctx, tx, hook, StepGraphEdges); err != nil {
		return 0, err
	}
	if in.DocumentID != "" {
		if err := harness.InsertEdge(ctx, tx, harness.Edge{From: in.DocumentID, To: in.ID, Kind: harness.RelHasChunk}); err != nil {
			return 0, fmt.Errorf("store: step %s: %w", StepGraphEdges, err)
		}
	}
	for _, topic := range in.Topics {
		if err := harness.InsertEdge(ctx, tx, harness.Edge{From: in.ID, To: topic, Kind: harness.RelAbout}); err != nil {
			return 0, fmt.Errorf("store: step %s: %w", StepGraphEdges, err)
		}
	}
	if err := runHook(ctx, tx, hook, StepMapping); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, "INSERT INTO "+harness.SearchMappingTable+"(node_id) VALUES (?)", in.ID)
	if err != nil {
		return 0, fmt.Errorf("store: step %s: %w", StepMapping, err)
	}
	searchID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: step %s: last insert id: %w", StepMapping, err)
	}
	if err := runHook(ctx, tx, hook, StepFTS); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO "+harness.FTSTable+"(rowid, "+harness.FTSColumn+") VALUES (?, ?)", searchID, in.Text); err != nil {
		return 0, fmt.Errorf("store: step %s: %w", StepFTS, err)
	}
	if err := runHook(ctx, tx, hook, StepVector); err != nil {
		return 0, err
	}
	ph, val := vec.Encode(in.Vector, vec.Binary)
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO "+harness.VectorsTable+"(rowid, "+harness.VectorColumn+") VALUES (?, "+ph+")", searchID, val); err != nil {
		return 0, fmt.Errorf("store: step %s: %w", StepVector, err)
	}
	return searchID, nil
}

// UpdateChunk rewrites an existing chunk inside tx in three steps: the
// nodes.properties document, the chunk_fts row (an explicit DELETE + INSERT
// — vec0-style REPLACE semantics are neither needed nor used for FTS5), and
// the chunk_vectors row via UPDATE. The vector UPDATE must touch exactly one
// row: vec0 makes a missing rowid a silent no-op, which would desynchronize
// the stores, so UpdateChunk fails instead.
func UpdateChunk(ctx context.Context, tx *sql.Tx, searchID int64, in ChunkInput, hook Hook) error {
	if in.ID == "" {
		return fmt.Errorf("store: update chunk: ID is required")
	}
	if len(in.Vector) == 0 {
		return fmt.Errorf("store: update chunk %s: Vector is required", in.ID)
	}
	if err := runHook(ctx, tx, hook, StepNodeProperties); err != nil {
		return err
	}
	props, err := marshalProps(in)
	if err != nil {
		return fmt.Errorf("store: update chunk %s: %w", in.ID, err)
	}
	res, err := tx.ExecContext(ctx,
		"UPDATE "+harness.NodesTable+" SET properties = ? WHERE id = ?", props, in.ID)
	if err != nil {
		return fmt.Errorf("store: step %s: %w", StepNodeProperties, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("store: step %s: node %s not found (updated %d rows)", StepNodeProperties, in.ID, n)
	}
	if err := runHook(ctx, tx, hook, StepFTS); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+harness.FTSTable+" WHERE rowid = ?", searchID); err != nil {
		return fmt.Errorf("store: step %s: %w", StepFTS, err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO "+harness.FTSTable+"(rowid, "+harness.FTSColumn+") VALUES (?, ?)", searchID, in.Text); err != nil {
		return fmt.Errorf("store: step %s: %w", StepFTS, err)
	}
	if err := runHook(ctx, tx, hook, StepVector); err != nil {
		return err
	}
	ph, val := vec.Encode(in.Vector, vec.Binary)
	res, err = tx.ExecContext(ctx,
		"UPDATE "+harness.VectorsTable+" SET "+harness.VectorColumn+" = "+ph+" WHERE rowid = ?", val, searchID)
	if err != nil {
		return fmt.Errorf("store: step %s: %w", StepVector, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("store: step %s: no chunk_vectors row %d (UPDATE touched %d rows; vec0 updates missing rowids silently)", StepVector, searchID, n)
	}
	return nil
}

// marshalProps renders the properties document UpdateChunk writes back. A
// property that cannot be marshaled fails the update rather than writing a
// stripped document.
func marshalProps(in ChunkInput) (string, error) {
	doc, err := json.Marshal(chunkProps(in))
	if err != nil {
		return "", fmt.Errorf("marshal properties: %w", err)
	}
	return string(doc), nil
}

// DeleteChunk removes a chunk from all five stores inside tx in five steps:
// the chunk_fts and chunk_vectors rows, the search_mapping row, every edge
// touching the node (the ON DELETE RESTRICT foreign keys on edges and
// search_mapping require the children to go first), and finally the nodes
// row. Every DELETE must touch exactly one row: a missing index or mapping
// row means the stores had already drifted, and the delete fails instead of
// widening the drift.
func DeleteChunk(ctx context.Context, tx *sql.Tx, nodeID string, searchID int64, hook Hook) error {
	if nodeID == "" {
		return fmt.Errorf("store: delete chunk: node ID is required")
	}
	if err := runHook(ctx, tx, hook, StepFTS); err != nil {
		return err
	}
	if err := deleteOneRow(ctx, tx, StepFTS, harness.FTSTable, searchID); err != nil {
		return err
	}
	if err := runHook(ctx, tx, hook, StepVector); err != nil {
		return err
	}
	if err := deleteOneRow(ctx, tx, StepVector, harness.VectorsTable, searchID); err != nil {
		return err
	}
	if err := runHook(ctx, tx, hook, StepMapping); err != nil {
		return err
	}
	if err := deleteOneRow(ctx, tx, StepMapping, harness.SearchMappingTable, searchID); err != nil {
		return err
	}
	if err := runHook(ctx, tx, hook, StepEdgesDelete); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM "+harness.EdgesTable+" WHERE from_id = ? OR to_id = ?", nodeID, nodeID); err != nil {
		return fmt.Errorf("store: step %s: %w", StepEdgesDelete, err)
	}
	if err := runHook(ctx, tx, hook, StepNodeDelete); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM "+harness.NodesTable+" WHERE id = ?", nodeID)
	if err != nil {
		return fmt.Errorf("store: step %s: %w", StepNodeDelete, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("store: step %s: node %s not found (deleted %d rows)", StepNodeDelete, nodeID, n)
	}
	return nil
}

// deleteOneRow deletes the rowid row of table inside tx and fails when the
// statement did not touch exactly one row. FTS5 and vec0 both report a
// missing rowid as a silent no-op.
func deleteOneRow(ctx context.Context, tx *sql.Tx, step Step, table string, rowid int64) error {
	res, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE rowid = ?", rowid)
	if err != nil {
		return fmt.Errorf("store: step %s: %w", step, err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("store: step %s: no %s row %d (DELETE touched %d rows)", step, table, rowid, n)
	}
	return nil
}

// Write runs one Path B operation: it opens ONE *sql.Tx on db (the pool's
// TxLock configuration decides BEGIN DEFERRED vs BEGIN IMMEDIATE — the
// harness "immediate" option makes BeginTx issue BEGIN IMMEDIATE, which
// eliminates the deferred-transaction lock-upgrade window), dispatches to
// the operation's step function and commits. Any error — a hook rejection,
// a constraint violation or an SQL failure — rolls the whole transaction
// back and is returned wrapped; the returned search_id is the mapping key
// of a created chunk and 0 otherwise.
func Write(ctx context.Context, db *sql.DB, o harness.Options, op Op, in ChunkInput, searchID int64, hook Hook) (int64, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: begin %s: %w", op, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var id int64
	switch op {
	case OpCreate:
		id, err = CreateChunk(ctx, tx, o, in, hook)
	case OpUpdate:
		err = UpdateChunk(ctx, tx, searchID, in, hook)
	case OpDelete:
		err = DeleteChunk(ctx, tx, in.ID, searchID, hook)
	default:
		err = fmt.Errorf("store: unknown op %q", string(op))
	}
	if err != nil {
		return 0, fmt.Errorf("store: %s %s: %w", op, in.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit %s %s: %w", op, in.ID, err)
	}
	committed = true
	return id, nil
}
