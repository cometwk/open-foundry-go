package harness_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cyphersql "github.com/vmikhailov/cypher-sql-go"
	sqlite "gosqlite.org"

	"github.com/openfoundry/poc/internal/harness"
)

// pinConnections holds n pool connections open at once so every physical
// connection of the pool can be exercised.
func pinConnections(ctx context.Context, t *testing.T, db *harness.DB, n int) []*sql.Conn {
	t.Helper()
	conns := make([]*sql.Conn, n)
	for i := range conns {
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin connection %d: %v", i, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		conns[i] = c
	}
	return conns
}

func pragmaInt(ctx context.Context, t *testing.T, q harness.DBTX, name string) int {
	t.Helper()
	var v int
	if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&v); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return v
}

func TestOpen_AppliesPragmasTokenizerAndVecToEveryPooledConnection(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)

	var journal string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if journal != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}

	const conns = 4
	conns4 := pinConnections(ctx, t, db, conns)
	dim := db.Opts.VectorDim
	for i, c := range conns4 {
		if fk := pragmaInt(ctx, t, c, "foreign_keys"); fk != 1 {
			t.Errorf("connection %d: foreign_keys = %d, want 1", i, fk)
		}
		if bt := pragmaInt(ctx, t, c, "busy_timeout"); time.Duration(bt)*time.Millisecond != harness.DefaultBusyTimeout {
			t.Errorf("connection %d: busy_timeout = %d ms, want %v", i, bt, harness.DefaultBusyTimeout)
		}
		if cs := pragmaInt(ctx, t, c, "cache_size"); cs != -harness.DefaultCacheSizeKiB {
			t.Errorf("connection %d: cache_size = %d, want %d", i, cs, -harness.DefaultCacheSizeKiB)
		}

		// The jieba tokenizer must be registered on this connection: index
		// Chinese text here and match it here. gse segments the text as
		// 第/1/条/中文/全文检索/记录, so the query uses the single indexed
		// token 中文: a query for 中文全文 would demand a 全文 token that the
		// document does not carry.
		rowid := int64(i + 1)
		text := "第" + strconv.Itoa(i+1) + " " + "条中文全文检索记录"
		if _, err := c.ExecContext(ctx, "INSERT INTO chunk_fts(rowid, value) VALUES (?, ?)", rowid, text); err != nil {
			t.Fatalf("connection %d: insert into chunk_fts: %v", i, err)
		}
		var hits int
		if err := c.QueryRowContext(ctx,
			"SELECT count(*) FROM chunk_fts WHERE chunk_fts MATCH ?", "中文").Scan(&hits); err != nil {
			t.Fatalf("connection %d: MATCH through custom tokenizer: %v", i, err)
		}
		if hits != i+1 {
			t.Errorf("connection %d: MATCH 中文 hits = %d, want %d", i, hits, i+1)
		}

		// sqlite-vec must be loaded on this connection.
		vec := make([]float32, dim)
		vec[i] = 1
		if _, err := c.ExecContext(ctx,
			"INSERT INTO chunk_vectors(rowid, embedding) VALUES (?, vec_f32(?))", rowid, harness.EncodeVector(vec)); err != nil {
			t.Fatalf("connection %d: insert into chunk_vectors: %v", i, err)
		}
		var nearest int64
		if err := c.QueryRowContext(ctx,
			"SELECT rowid FROM chunk_vectors WHERE embedding MATCH vec_f32(?) ORDER BY distance LIMIT 1",
			harness.EncodeVector(vec)).Scan(&nearest); err != nil {
			t.Fatalf("connection %d: KNN: %v", i, err)
		}
		if nearest != rowid {
			t.Errorf("connection %d: nearest rowid = %d, want %d", i, nearest, rowid)
		}
	}
	// Every pool slot is pinned; release them before querying through the pool.
	for _, c := range conns4 {
		_ = c.Close()
	}

	rows, err := db.Query("SELECT name FROM sqlite_master WHERE name NOT LIKE 'chunk_fts_%' AND name NOT LIKE 'chunk_vectors_%'")
	if err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{harness.NodesTable, harness.EdgesTable, harness.SearchMappingTable, harness.FTSTable, harness.VectorsTable,
		"idx_edges_from_kind_to", "idx_edges_to_kind_from"} {
		if !have[want] {
			t.Errorf("schema object %q missing from sqlite_master", want)
		}
	}
}

func TestOpen_OverridesBusyTimeoutCacheAndPoolSize(t *testing.T) {
	ctx := context.Background()
	opts := harness.DefaultOptions()
	opts.BusyTimeout = 100 * time.Millisecond
	opts.CacheSizeKiB = 1024
	opts.MaxOpenConns = 2
	db := harness.Open(t, opts)

	if bt := pragmaInt(ctx, t, db, "busy_timeout"); bt != 100 {
		t.Errorf("busy_timeout = %d, want 100", bt)
	}
	if cs := pragmaInt(ctx, t, db, "cache_size"); cs != -1024 {
		t.Errorf("cache_size = %d, want -1024", cs)
	}
	if stats := db.Stats(); stats.MaxOpenConnections != 2 {
		t.Errorf("MaxOpenConnections = %d, want 2", stats.MaxOpenConnections)
	}
}

func TestOpen_RejectsInvalidOptions(t *testing.T) {
	_, err := harness.OpenPath(context.Background(), filepath.Join(t.TempDir(), "poc.db"), harness.Options{TxLock: "optimistic"})
	if err == nil {
		t.Fatal("OpenPath with TxLock=optimistic: want error")
	}
	_, err = harness.OpenPath(context.Background(), filepath.Join(t.TempDir(), "poc.db"), harness.Options{VectorChunkSize: 100})
	if err == nil {
		t.Fatal("OpenPath with VectorChunkSize=100: want error")
	}
}

func TestLoadFixture_WritesConsistentStores(t *testing.T) {
	ctx := context.Background()
	opts := harness.DefaultOptions()
	opts.Promoted = []harness.PromotedCol{{Prop: harness.PropStatus, Decl: "TEXT"}}
	db := harness.Open(t, opts)
	fx := harness.Fixture()
	if err := harness.LoadFixture(ctx, db, fx); err != nil {
		t.Fatalf("LoadFixture: %v", err)
	}

	graph := fx.Graph()
	chunks := fx.Chunks()
	count := func(query string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"SELECT count(*) FROM nodes", len(graph.Nodes)},
		{"SELECT count(*) FROM edges", len(graph.Edges)},
		{"SELECT count(*) FROM search_mapping", len(chunks)},
		{"SELECT count(*) FROM chunk_fts", len(chunks)},
		{"SELECT count(*) FROM chunk_vectors", len(chunks)},
		{"SELECT count(*) FROM nodes WHERE status = 'draft'", 2},
	} {
		if got := count(tc.query); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.query, got, tc.want)
		}
	}

	// Every chunk is indexed under the same search_id in all three stores.
	for _, c := range chunks {
		id, err := harness.SearchID(ctx, db, c.ID)
		if err != nil {
			t.Fatalf("%s: %v", c.ID, err)
		}
		var text string
		if err := db.QueryRow("SELECT value FROM chunk_fts WHERE rowid = ?", id).Scan(&text); err != nil {
			t.Fatalf("chunk_fts row %d: %v", id, err)
		}
		if text != c.Text {
			t.Errorf("chunk_fts row %d text = %q, want %q", id, text, c.Text)
		}
		var blob []byte
		if err := db.QueryRow("SELECT embedding FROM chunk_vectors WHERE rowid = ?", id).Scan(&blob); err != nil {
			t.Fatalf("chunk_vectors row %d: %v", id, err)
		}
		if len(blob) != 4*db.Opts.VectorDim {
			t.Errorf("chunk_vectors row %d is %d bytes, want %d", id, len(blob), 4*db.Opts.VectorDim)
		}
	}

	// Chinese term search resolves to the transaction chunks through search_mapping.
	ids, err := harness.FTSSearch(ctx, db, "事务", 10)
	if err != nil {
		t.Fatalf("FTSSearch: %v", err)
	}
	got := map[string]bool{}
	for _, id := range ids {
		var nodeID string
		if err := db.QueryRow("SELECT node_id FROM search_mapping WHERE search_id = ?", id).Scan(&nodeID); err != nil {
			t.Fatal(err)
		}
		got[nodeID] = true
	}
	want := map[string]bool{"chunk:tx-1": true, "chunk:tx-2": true}
	if len(got) != len(want) {
		t.Errorf("FTS 事务 matched %v, want %v", got, want)
	}
	for id := range want {
		if !got[id] {
			t.Errorf("FTS 事务 missing %s", id)
		}
	}

	// The derived vector of a query made of shared words finds its chunk first.
	nearest, err := harness.VectorKNN(ctx, db, harness.HashVector("事务 回滚 孤立索引", db.Opts.VectorDim), 1)
	if err != nil || len(nearest) != 1 {
		t.Fatalf("VectorKNN: %v, %v", nearest, err)
	}
	tx2, err := harness.SearchID(ctx, db, "chunk:tx-2")
	if err != nil {
		t.Fatal(err)
	}
	if nearest[0] != tx2 {
		t.Errorf("nearest search_id = %d, want %d (chunk:tx-2)", nearest[0], tx2)
	}

	// The promoted status column is read directly instead of through json_extract.
	q, err := cyphersql.CompileWithSchema(
		"MATCH (c:Chunk) WHERE c.status = 'draft' RETURN c.id", db.Opts.Schema())
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	if !strings.Contains(q.SQL, "c.status") || strings.Contains(q.SQL, "json_extract(c.properties, '$.status')") {
		t.Errorf("promoted property still compiled through JSON: %s", q.SQL)
	}
	rows, err := db.Query(q.SQL, q.NamedArgs()...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	var drafts []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		drafts = append(drafts, id)
	}
	rows.Close()
	if strings.Join(drafts, ",") != "chunk:kg-2,chunk:tx-2" {
		t.Errorf("draft chunks = %v, want [chunk:kg-2 chunk:tx-2]", drafts)
	}
}

// indexTempChunk writes a bare Chunk node and its search rows.
func indexTempChunk(ctx context.Context, q harness.DBTX, db *harness.DB, id, text string) (int64, error) {
	node := harness.Node{ID: id, Kind: harness.KindChunk, Props: map[string]any{harness.PropText: text}}
	if err := harness.InsertNode(ctx, q, db.Opts, node); err != nil {
		return 0, err
	}
	return harness.InsertSearchRow(ctx, q, node.ID, text, harness.HashVector(text, db.Opts.VectorDim))
}

func TestSchema_RestrictsDeletesAndKeepsSearchIDsMonotonic(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)
	if err := harness.LoadFixture(ctx, db, harness.Fixture()); err != nil {
		t.Fatalf("LoadFixture: %v", err)
	}
	for _, id := range []string{"topic:kg", "chunk:kg-1"} {
		_, err := db.ExecContext(ctx, "DELETE FROM nodes WHERE id = ?", id)
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
			t.Errorf("DELETE referenced node %s: err = %v, want FOREIGN KEY constraint failed", id, err)
		}
	}

	var first, second int64
	err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
		if id, err := indexTempChunk(ctx, q, db, "chunk:tmp-a", "临时"); err != nil {
			return err
		} else {
			first = id
		}
		if err := harness.DeleteSearchRow(ctx, q, first); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, "DELETE FROM nodes WHERE id = ?", "chunk:tmp-a"); err != nil {
			return err
		}
		id, err := indexTempChunk(ctx, q, db, "chunk:tmp-b", "再次")
		second = id
		return err
	})
	if err != nil {
		t.Fatalf("write tx: %v", err)
	}
	if second <= first {
		t.Errorf("search_id reused after delete: first = %d, second = %d", first, second)
	}
}

func TestDB_ReopenKeepsDataAndTokenizer(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)
	if err := harness.LoadFixture(ctx, db, harness.Fixture()); err != nil {
		t.Fatalf("LoadFixture: %v", err)
	}
	reopened := db.Reopen(t)
	if reopened.Path != db.Path {
		t.Fatalf("Reopen changed the path: %s != %s", reopened.Path, db.Path)
	}
	ids, err := harness.FTSSearch(ctx, reopened, "实体关系", 10)
	if err != nil {
		t.Fatalf("FTS after reopen: %v", err)
	}
	if len(ids) == 0 {
		t.Fatal("FTS after reopen returned no rows")
	}
	var nodes int
	if err := reopened.QueryRow("SELECT count(*) FROM nodes").Scan(&nodes); err != nil || nodes != len(harness.Fixture().Graph().Nodes) {
		t.Fatalf("nodes after reopen = %d, %v", nodes, err)
	}
}

// TestDB_ReopenKeepsTheOpeningTestAsOwner: Reopen called from a subtest must
// not tie the reopened database's lifetime to that subtest.
func TestDB_ReopenKeepsTheOpeningTestAsOwner(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)
	t.Run("reopen_inside_subtest", func(t *testing.T) {
		db = db.Reopen(t)
	})
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("reopened database died with its subtest: %v", err)
	}
}

// TestOpenAt_OwnsReopenOfAnExplicitPath: a database opened at an explicit
// path keeps the opening test as the owner across Reopen.
func TestOpenAt_OwnsReopenOfAnExplicitPath(t *testing.T) {
	ctx := context.Background()
	db := harness.OpenAt(t, ctx, filepath.Join(t.TempDir(), "explicit.db"), harness.DefaultOptions())
	t.Run("reopen_inside_subtest", func(t *testing.T) {
		db = db.Reopen(t)
	})
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatalf("reopened explicit-path database died with its subtest: %v", err)
	}
}

// TestDB_ClosedHandleReportsErrors: using a closed handle must surface an
// error rather than crash.
func TestDB_ClosedHandleReportsErrors(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t)
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Errorf("second Close = %v, want nil (idempotent)", err)
	}
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err == nil {
		t.Error("query on a closed database succeeded, want an error")
	}
	if _, err := db.Conn(ctx); err == nil {
		t.Error("Conn on a closed database succeeded, want an error")
	}
}

func TestInit_IsIdempotentAndConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Go(func() { errs <- harness.Init() })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Init: %v", err)
		}
	}
	if harness.Segmenter() == nil {
		t.Fatal("Segmenter is nil after Init")
	}
}

func TestJiebaTokenizer_EmitsWordTokensWithByteSpans(t *testing.T) {
	if err := harness.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	text := "SQLite向量检索，GraphRAG！  "

	raw := harness.Segment(text)
	if len(raw) == 0 {
		t.Fatal("Segment returned no segments")
	}
	if raw[0].Start != 0 || raw[len(raw)-1].End != len(text) {
		t.Fatalf("segments span [%d, %d), want [0, %d)", raw[0].Start, raw[len(raw)-1].End, len(text))
	}
	for i, s := range raw {
		if s.Start >= s.End {
			t.Errorf("segment %d %q has empty span [%d, %d)", i, s.Text, s.Start, s.End)
		}
		if i > 0 && raw[i-1].End != s.Start {
			t.Errorf("segment %d starts at %d, previous ended at %d", i, s.Start, raw[i-1].End)
		}
	}

	tokens := harness.Tokenize(text)
	var texts []string
	for i, tok := range tokens {
		texts = append(texts, tok.Text)
		if !harness.IsWordToken(tok.Text) {
			t.Errorf("token %d %q is not a word token", i, tok.Text)
		}
		if tok.Start >= tok.End || tok.End > len(text) {
			t.Errorf("token %d %q has invalid span [%d, %d)", i, tok.Text, tok.Start, tok.End)
		}
		if text[tok.Start:tok.End] == "" {
			t.Errorf("token %d %q points outside the text", i, tok.Text)
		}
		if i > 0 && tokens[i-1].End > tok.Start {
			t.Errorf("token %d overlaps the previous one", i)
		}
	}
	// English runs are lowercased by gse; punctuation and whitespace are dropped.
	if got := strings.Join(texts, " "); got != "sqlite 向量 检索 graphrag" {
		t.Errorf("tokens = %q, want %q", got, "sqlite 向量 检索 graphrag")
	}
	for _, empty := range []string{"   ", "，。！", ""} {
		if tokens := harness.Tokenize(empty); len(tokens) != 0 {
			t.Errorf("Tokenize(%q) = %v, want no tokens", empty, tokens)
		}
	}
	if tokens := harness.Tokenize("图"); len(tokens) != 1 || tokens[0].Text != "图" {
		t.Errorf("Tokenize(图) = %v, want one token", tokens)
	}

	// The FTS5 adapter emits exactly the word tokens with their byte spans.
	var tk sqlite.FTS5Tokenizer = harness.JiebaTokenizer{}
	var emitted []harness.Token
	if err := tk.Tokenize(text, func(token string, start, end int) error {
		emitted = append(emitted, harness.Token{Text: token, Start: start, End: end})
		return nil
	}); err != nil {
		t.Fatalf("Tokenize: %v", err)
	}
	if len(emitted) != len(tokens) {
		t.Fatalf("adapter emitted %d tokens, want %d", len(emitted), len(tokens))
	}
	for i := range emitted {
		if emitted[i].Text != tokens[i].Text || emitted[i].Start != tokens[i].Start || emitted[i].End != tokens[i].End {
			t.Errorf("adapter token %d = %q[%d:%d], want %q[%d:%d]",
				i, emitted[i].Text, emitted[i].Start, emitted[i].End, tokens[i].Text, tokens[i].Start, tokens[i].End)
		}
	}
}

func TestJiebaTokenizer_ConcurrentSegmentationIsRaceFree(t *testing.T) {
	if err := harness.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	texts := []string{"知识图谱中的实体关系抽取", "SQLite向量检索GraphRAG", "全角标点，测试。", "图 检索"}
	want := make([][]harness.Token, len(texts))
	for i, text := range texts {
		want[i] = harness.Tokenize(text)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := 0; i < 300; i++ {
				k := (g + i) % len(texts)
				got := harness.Tokenize(texts[k])
				if len(got) != len(want[k]) {
					t.Errorf("goroutine %d: %q tokenized to %d tokens, want %d", g, texts[k], len(got), len(want[k]))
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestHashVectorAndUnitVector_AreUnitLength(t *testing.T) {
	if err := harness.Init(); err != nil {
		t.Fatalf("Init: %v", err)
	}
	const dim = 64
	for name, v := range map[string][]float32{
		"hash":   harness.HashVector("事务回滚 孤立索引", dim),
		"hash2":  harness.HashVector("事务回滚 孤立索引", dim),
		"random": harness.UnitVector(harness.NewRand(7), dim),
	} {
		var norm float64
		for _, x := range v {
			norm += float64(x) * float64(x)
		}
		if len(v) != dim || norm < 0.999 || norm > 1.001 {
			t.Errorf("%s vector: len = %d, squared norm = %f", name, len(v), norm)
		}
	}
	if a, b := harness.HashVector("事务回滚", dim), harness.HashVector("事务回滚", dim); a[0] != b[0] || a[1] != b[1] {
		t.Error("HashVector is not deterministic")
	}
	if a, b := harness.UnitVector(harness.NewRand(7), dim), harness.UnitVector(harness.NewRand(7), dim); a[0] != b[0] {
		t.Error("UnitVector with the same seed is not deterministic")
	}
}

func TestFull_ScaleTiers(t *testing.T) {
	for _, tc := range []struct {
		value string
		full  bool
	}{
		{"", false}, {"0", false}, {"true", false}, {"1", true},
	} {
		t.Setenv(harness.EnvFull, tc.value)
		if got := harness.Full(); got != tc.full {
			t.Errorf("POC_FULL=%q: Full() = %v, want %v", tc.value, got, tc.full)
		}
		want := "smoke"
		if tc.full {
			want = "full"
		}
		if got := harness.Mode(); got != want {
			t.Errorf("POC_FULL=%q: Mode() = %q, want %q", tc.value, got, want)
		}
		if got, want := harness.Scale(1, 10), map[bool]int{false: 1, true: 10}[tc.full]; got != want {
			t.Errorf("POC_FULL=%q: Scale(1, 10) = %d, want %d", tc.value, got, want)
		}
	}
}

func TestPercentiles_NearestRank(t *testing.T) {
	if _, err := harness.Percentiles(nil); !errors.Is(err, harness.ErrNoSamples) {
		t.Errorf("Percentiles(nil) err = %v, want ErrNoSamples", err)
	}

	samples := make([]time.Duration, 100)
	for i := range samples {
		samples[i] = time.Duration(100-i) * time.Millisecond // descending on purpose
	}
	got, err := harness.Percentiles(samples)
	if err != nil {
		t.Fatal(err)
	}
	want := harness.Latency{P50: 50 * time.Millisecond, P95: 95 * time.Millisecond, P99: 99 * time.Millisecond, N: 100}
	if got != want {
		t.Errorf("Percentiles = %+v, want %+v", got, want)
	}
	if samples[0] != 100*time.Millisecond {
		t.Error("Percentiles reordered its input")
	}

	one, err := harness.Percentiles([]time.Duration{5 * time.Millisecond})
	if err != nil || one.P50 != 5*time.Millisecond || one.P95 != 5*time.Millisecond || one.P99 != 5*time.Millisecond || one.N != 1 {
		t.Errorf("single sample = %+v, %v", one, err)
	}
}

func TestOpen_DatabasesInSeparateDirectoriesAreIsolated(t *testing.T) {
	ctx := context.Background()
	var wg sync.WaitGroup
	paths := make([]string, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			db := harness.Open(t)
			paths[i] = db.Path
			errs[i] = harness.LoadFixture(ctx, db, harness.Fixture())
			if errs[i] != nil {
				return
			}
			var nodes, mappings int
			if errs[i] = db.QueryRow("SELECT count(*) FROM nodes").Scan(&nodes); errs[i] != nil {
				return
			}
			if errs[i] = db.QueryRow("SELECT count(*) FROM search_mapping").Scan(&mappings); errs[i] != nil {
				return
			}
			if nodes != 14 || mappings != 6 {
				t.Errorf("database %d: nodes = %d, mappings = %d, want 14 and 6", i, nodes, mappings)
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("database %d: %v", i, err)
		}
	}
	if paths[0] == paths[1] || filepath.Dir(paths[0]) == filepath.Dir(paths[1]) {
		t.Errorf("both databases live in %q / %q", paths[0], paths[1])
	}
}

// TestPinnedVersions_MatchGoMod fails when go.mod stops locking the versions
// the fingerprint reports.
func TestPinnedVersions_MatchGoMod(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	locked := map[string]string{}
	for _, line := range strings.Split(string(source), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[1], "v") {
			locked[fields[0]] = fields[1]
		}
	}
	for _, dep := range harness.PinnedVersions {
		if got := locked[dep.Path]; got != dep.Version {
			t.Errorf("go.mod locks %s at %q, PinnedVersions says %q", dep.Path, got, dep.Version)
		}
	}
}

func TestEmitEnv_ReportsEngineVersions(t *testing.T) {
	if total := harness.TotalMemory(); total == 0 {
		t.Error("TotalMemory reported zero bytes")
	}
	db := harness.Open(t)
	// Emits into the test log only; the metric wire format itself is covered
	// in internal/report. It must not fail on a live database.
	harness.EmitEnv(context.Background(), t, db)
	harness.MemSample{}.EmitMem(t, "harness", "probe")
	harness.Latency{P50: time.Millisecond, P95: 2 * time.Millisecond, P99: 3 * time.Millisecond, N: 3}.
		EmitPercentiles(t, "harness", "probe", "")
	if m := harness.SampleMem(); m.HeapAlloc == 0 {
		t.Error("SampleMem reported an empty heap")
	}
}
