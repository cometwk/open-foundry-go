package poc

// Stage 3 of the PoC validation suite (requirements R3, R6, R7, AE1): the
// pure-Go Chinese FTS5 tokenizer stack, asserted in two layers so a failure
// can be attributed to its root cause (R7):
//
//	layer 1 — the gse v1.3.3 adapter itself (no SQLite): token sequences,
//	          UTF-8 byte spans, short words, mixed Chinese/English, punctuation;
//	layer 2 — FTS5 over the gosqlite.org v0.14.0 connection pool
//	          (MaxOpenConns 4): term / AND / OR / phrase queries, bm25()
//	          ranking, snippet() highlighting, typed-API probe, update and
//	          delete sync, a per-connection registration probe, a negative
//	          control, the FTS5_TOKEN_COLOCATED boundary probe and an
//	          8-goroutine AE1 concurrency cycle.
//
// Every assertion below encodes behavior first observed with scratch probes
// against the pinned library versions (characterization-first). Where the
// observed behavior differs from what the plan assumed, the comment states the
// evidence:
//
//   - "Professional long words" are NOT dictionary entries: 知识图谱 tokenizes
//     to 知识+图谱 and 实体关系抽取 to 实体+关系+抽取, while 全文检索 and
//     关键步骤 ARE single tokens. Queries must be segmented the same way as
//     documents: MATCH '中文全文' (中文+全文) misses documents carrying the
//     single token 全文检索 — a segmentation-layer outcome, not a
//     registration failure (this is exactly the R7 attribution split).
//   - SQLite FTS5 folds a multi-token bareword into an implicit PHRASE:
//     MATCH '知识图谱' excludes a document holding both 知识 and 图谱
//     non-adjacently, while MATCH '知识 图谱' (two barewords, implicit AND)
//     includes it. The plan's example phrase "知识图谱 实体关系" (quoted,
//     4-token adjacency) matches nothing; the same string UNQUOTED (AND of
//     two implicit phrases) matches 实体关系抽取…知识图谱.
//   - bm25() is negative (smaller = better) only while matched documents are
//     the corpus minority. A term in exactly half of the documents has
//     idf<=0 and FTS5 clamps it to +1e-6, so scores become ~-0.000001, and
//     equal-score ties come from equal token counts (FTS5 measures document
//     length in tokens).
//   - snippet() places markers from the tokenizer's byte offsets and merges
//     adjacent matched tokens into one span ([实体关系] for the phrase
//     "实体 关系"); a document longer than the 12-token window is truncated
//     with the ellipsis, a shorter one is returned whole.
//   - COLOCATED boundary (KTD-2): gosqlite's tokenize trampoline calls FTS5's
//     xToken with the flags argument hardcoded to 0 (fts5_tokenizer.go), and
//     the Go emit callback has no flags parameter at all, so a tokenizer can
//     never mark overlapping tokens as colocated. An experimental tokenizer
//     that emits a compound plus its sub-words sequentially shifts FTS5's
//     position counter and breaks phrase adjacency across the compound
//     ("图谱 应用" misses 知识图谱应用, which the jieba table matches),
//     while sub-word phrases inside the compound still match.

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	sqlite "gosqlite.org"
	"gosqlite.org/fts"

	"github.com/openfoundry/poc/internal/harness"
	"github.com/openfoundry/poc/internal/report"
)

// stage3Corpus is the Chinese chunk corpus of stage 3: ten deterministic
// documents that share terms (知识/图谱/检索/向量) so bm25 ranking is
// meaningful while matched documents stay a minority.
var stage3Corpus = []struct{ nodeID, text string }{
	{"chunk:s3-01", "知识图谱用节点和边表示实体之间的关系"},
	{"chunk:s3-02", "实体关系抽取是从文本中构建知识图谱的关键步骤"},
	{"chunk:s3-03", "知识图谱在智能问答与语义检索中的应用日益广泛，知识图谱为检索增强生成提供结构化支撑。"},
	{"chunk:s3-04", "向量检索通过嵌入模型把文本转换成向量，再用余弦相似度找最近的邻居。"},
	{"chunk:s3-05", "SQLite向量检索GraphRAG把关键词召回与语义召回融合。"},
	{"chunk:s3-06", "全文检索把中文切分成词语后建立倒排索引。"},
	{"chunk:s3-07", "全文检索与向量检索互为补充，中文全文检索依赖分词器的质量。"},
	{"chunk:s3-08", "图数据库支持图查询语言和事务一致性。"},
	{"chunk:s3-09", "短词检索：图与图谱的区别。"},
	{"chunk:s3-10", "知识服务依赖图谱数据，图谱支撑知识应用。"},
}

// stage3UpdateText replaces chunk:s3-02 during the update-sync case. It shares
// no token with the original document, so old terms must drop to zero hits and
// 意图 must appear — probed segmentation: 语义 解析 与 意图 识别 是 问答 系统
// 的 前置 环节.
const stage3UpdateText = "语义解析与意图识别是问答系统的前置环节。"

// stage3PerConnText formats the document indexed on each pinned physical pool
// connection (probed segmentation: 第 N 条 连接池 探针 记录).
func stage3PerConnText(i int) string { return fmt.Sprintf("第%d条连接池探针记录", i+1) }

// AE1 per-goroutine documents. Both segment deterministically (probed):
// 并发 写入|更新 苹果|香蕉 文档 N 号, so each goroutine has a private digit
// token, a private fruit term, and adjacency phrases inside its own document.
func stage3AE1TextA(g int) string { return fmt.Sprintf("并发写入苹果文档%d号", g) }
func stage3AE1TextB(g int) string { return fmt.Sprintf("并发更新香蕉文档%d号", g) }

// Attribution labels for the R7 fault split. The suite-level metric stays
// "none" while every assertion holds; a real failure records the first cause
// its helper could identify.
const (
	stage3AttributionNone         = "none"
	stage3AttributionRegistration = "registration"
	stage3AttributionSegmentation = "segmentation"
)

// Layer-2 metric areas; each maps onto one required *_status metric (or an
// extra), and any failure marks the whole pool layer failed.
const (
	stage3AreaTerm      = "term"
	stage3AreaPhrase    = "phrase"
	stage3AreaBM25      = "bm25"
	stage3AreaSnippet   = "snippet"
	stage3AreaTyped     = "typed"
	stage3AreaUpdate    = "update"
	stage3AreaDelete    = "delete"
	stage3AreaNegative  = "negative"
	stage3AreaColocated = "colocated"
	stage3AreaPerConn   = "perconn"
	stage3AreaAE1       = "ae1"
)

// stage3Suite accumulates per-case verdicts and the fault attribution, so the
// stage metrics can be computed from what actually happened (R7) and emitted
// exactly once at the end of the stage.
type stage3Suite struct {
	mu                   sync.Mutex
	total                int
	passed               int
	tokenizerLayerFailed bool
	poolLayerFailed      bool
	areaFailed           map[string]bool
	attribution          string
}

func stage3NewSuite() *stage3Suite {
	return &stage3Suite{
		areaFailed:  map[string]bool{},
		attribution: stage3AttributionNone,
	}
}

func (s *stage3Suite) runLayer1(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	s.mu.Lock()
	s.total++
	s.mu.Unlock()
	if !t.Run(name, fn) {
		s.mu.Lock()
		s.tokenizerLayerFailed = true
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.passed++
	s.mu.Unlock()
}

// runLayer2 wraps one pool-layer case; area selects which *_status metric the
// case feeds.
func (s *stage3Suite) runLayer2(t *testing.T, area, name string, fn func(t *testing.T)) {
	t.Helper()
	s.mu.Lock()
	s.total++
	s.mu.Unlock()
	if !t.Run(name, fn) {
		s.mu.Lock()
		s.poolLayerFailed = true
		s.areaFailed[area] = true
		s.mu.Unlock()
		return
	}
	s.mu.Lock()
	s.passed++
	s.mu.Unlock()
}

// classify records the first root cause identified for a real failure. Only
// genuine failures reach it: the negative control and the segmentation-miss
// probe are expected outcomes and assert the classifier's verdict without
// recording a fault.
func (s *stage3Suite) classify(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.attribution == stage3AttributionNone {
		s.attribution = kind
	}
}

func (s *stage3Suite) areaStatus(area string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.areaFailed[area] {
		return report.StatusFail
	}
	return report.StatusPass
}

// stage3IsTokenizerErr reports whether err is the tokenizer-availability
// failure signature — the registration-mechanism side of the R7 split.
// Observed at CREATE VIRTUAL TABLE time: "no such tokenizer: stage3_nosuch".
func stage3IsTokenizerErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such tokenizer")
}

// stage3MissingTokens returns the query tokens that appear in none of the
// documents' token sets. A zero-hit result whose query carries such tokens is
// explained by the dictionary segmentation (the query ran, the indexed
// documents simply never produced that token) — the segmentation side of R7.
func stage3MissingTokens(matchExpr string, docTexts []string) []string {
	present := map[string]bool{}
	for _, doc := range docTexts {
		for _, tok := range harness.Tokenize(doc) {
			present[tok.Text] = true
		}
	}
	var missing []string
	for _, tok := range harness.Tokenize(matchExpr) {
		if !present[tok.Text] {
			missing = append(missing, tok.Text)
		}
	}
	return missing
}

// stage3QueryIDs runs one MATCH through q (pool or pinned connection) and
// returns the rowids ordered by bm25(), best first. A tokenizer-availability
// error is classified registration before failing: that is the signature the
// negative control shows an unregistered tokenizer name produces.
func stage3QueryIDs(t *testing.T, s *stage3Suite, ctx context.Context, q harness.DBTX, matchExpr string) []int64 {
	t.Helper()
	rows, err := q.QueryContext(ctx,
		"SELECT rowid FROM "+harness.FTSTable+" WHERE "+harness.FTSTable+" MATCH ? ORDER BY bm25("+harness.FTSTable+")",
		matchExpr)
	if err != nil {
		if stage3IsTokenizerErr(err) {
			s.classify(stage3AttributionRegistration)
		}
		t.Fatalf("MATCH %q: %v", matchExpr, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan MATCH %q: %v", matchExpr, err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate MATCH %q: %v", matchExpr, err)
	}
	return out
}

// stage3AttributeEmptyHit classifies an unexpectedly empty hit set: query
// tokens absent from the expected documents' token sets mark a
// segmentation-layer miss (R7); anything else stays unattributed.
func stage3AttributeEmptyHit(t *testing.T, s *stage3Suite, matchExpr string, want []int64, textByID map[int64]string) {
	t.Helper()
	if len(want) == 0 {
		return
	}
	docs := make([]string, 0, len(want))
	for _, id := range want {
		docs = append(docs, textByID[id])
	}
	if missing := stage3MissingTokens(matchExpr, docs); len(missing) > 0 {
		s.classify(stage3AttributionSegmentation)
		t.Errorf("(segmentation miss: query tokens %v do not exist in the expected documents)", missing)
	}
}

// stage3ExpectIDs asserts one MATCH returns exactly want in bm25 order. The
// search pattern doc mandates asserting concrete non-empty hit sets, never
// just err == nil.
func stage3ExpectIDs(t *testing.T, s *stage3Suite, ctx context.Context, q harness.DBTX,
	textByID map[int64]string, what, matchExpr string, want []int64) {
	t.Helper()
	got := stage3QueryIDs(t, s, ctx, q, matchExpr)
	if slices.Equal(got, want) {
		return
	}
	if len(got) == 0 {
		stage3AttributeEmptyHit(t, s, matchExpr, want, textByID)
	}
	t.Fatalf("%s: MATCH %q = %v, want %v", what, matchExpr, got, want)
}

// stage3ExpectSet asserts got == want as unordered sets (bm25 ties make row
// order plan-dependent for set-level assertions).
func stage3ExpectSet(t *testing.T, s *stage3Suite, ctx context.Context, q harness.DBTX,
	textByID map[int64]string, what, matchExpr string, want []int64) {
	t.Helper()
	got := stage3QueryIDs(t, s, ctx, q, matchExpr)
	gotSorted := slices.Clone(got)
	wantSorted := slices.Clone(want)
	slices.Sort(gotSorted)
	slices.Sort(wantSorted)
	if slices.Equal(gotSorted, wantSorted) {
		return
	}
	if len(got) == 0 {
		stage3AttributeEmptyHit(t, s, matchExpr, want, textByID)
	}
	t.Fatalf("%s: MATCH %q = %v, want set %v", what, matchExpr, gotSorted, wantSorted)
}

// stage3QueryRanks returns rowids and their bm25() scores, best (most
// negative) first, for the ranking assertions.
func stage3QueryRanks(t *testing.T, s *stage3Suite, ctx context.Context, q harness.DBTX, matchExpr string) ([]int64, []float64) {
	t.Helper()
	rows, err := q.QueryContext(ctx,
		"SELECT rowid, bm25("+harness.FTSTable+") FROM "+harness.FTSTable+
			" WHERE "+harness.FTSTable+" MATCH ? ORDER BY bm25("+harness.FTSTable+")", matchExpr)
	if err != nil {
		if stage3IsTokenizerErr(err) {
			s.classify(stage3AttributionRegistration)
		}
		t.Fatalf("ranked MATCH %q: %v", matchExpr, err)
	}
	defer rows.Close()
	var ids []int64
	var ranks []float64
	for rows.Next() {
		var id int64
		var rank float64
		if err := rows.Scan(&id, &rank); err != nil {
			t.Fatalf("scan ranked MATCH %q: %v", matchExpr, err)
		}
		ids = append(ids, id)
		ranks = append(ranks, rank)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ranked MATCH %q: %v", matchExpr, err)
	}
	return ids, ranks
}

// stage3SnippetFor returns snippet() output for one matching row. Column
// index 0 is the value column; markers are placed from the tokenizer's byte
// offsets.
func stage3SnippetFor(t *testing.T, s *stage3Suite, ctx context.Context, q harness.DBTX, matchExpr string, rowid int64) string {
	t.Helper()
	var snip string
	err := q.QueryRowContext(ctx,
		"SELECT snippet("+harness.FTSTable+", 0, '[', ']', '…', 12) FROM "+harness.FTSTable+
			" WHERE "+harness.FTSTable+" MATCH ? AND rowid = ?", matchExpr, rowid).Scan(&snip)
	if err != nil {
		if stage3IsTokenizerErr(err) {
			s.classify(stage3AttributionRegistration)
		}
		t.Fatalf("snippet for MATCH %q rowid %d: %v", matchExpr, rowid, err)
	}
	return snip
}

// stage3CheckSnippet asserts the snippet-level contract: valid UTF-8 with no
// replacement characters, the highlight markers present, and the
// de-highlighted text (ellipsis removed) a substring of the source document —
// i.e. the markers point at real byte spans, never garble.
func stage3CheckSnippet(t *testing.T, what, snip, doc string) {
	t.Helper()
	if !utf8.ValidString(snip) {
		t.Fatalf("%s: snippet %q is not valid UTF-8", what, snip)
	}
	if strings.ContainsRune(snip, utf8.RuneError) {
		t.Fatalf("%s: snippet %q carries U+FFFD replacement characters", what, snip)
	}
	if !strings.Contains(snip, "[") || !strings.Contains(snip, "]") {
		t.Fatalf("%s: snippet %q lost the highlight markers", what, snip)
	}
	plain := strings.ReplaceAll(snip, "[", "")
	plain = strings.ReplaceAll(plain, "]", "")
	plain = strings.ReplaceAll(plain, "…", "")
	if !strings.Contains(doc, plain) {
		t.Fatalf("%s: de-highlighted snippet %q is not a substring of %q", what, plain, doc)
	}
}

// stage3WriteTx runs fn inside a BEGIN IMMEDIATE transaction, attributing a
// tokenizer-availability failure to the registration mechanism.
func stage3WriteTx(t *testing.T, s *stage3Suite, ctx context.Context, db *harness.DB, fn func(q harness.DBTX) error) {
	t.Helper()
	if err := harness.WriteTx(ctx, db.SQL(), fn); err != nil {
		if stage3IsTokenizerErr(err) {
			s.classify(stage3AttributionRegistration)
		}
		t.Fatalf("write transaction: %v", err)
	}
}

// stage3FTSCount returns the number of rows in the raw FTS5 table.
func stage3FTSCount(t *testing.T, s *stage3Suite, ctx context.Context, q harness.DBTX) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(ctx, "SELECT count(*) FROM "+harness.FTSTable).Scan(&n); err != nil {
		if stage3IsTokenizerErr(err) {
			s.classify(stage3AttributionRegistration)
		}
		t.Fatalf("count chunk_fts: %v", err)
	}
	return n
}

// stage3CheckSpans asserts the span contract of one text at the adapter
// boundary: raw gse segments cover [0, len) contiguously with non-empty
// spans, word tokens are non-overlapping, in bounds, Start < End (FTS5
// rejects zero-width tokens), and each token's text matches its source span
// (case-folded: gse lowercases English runs via its package-level ToLower).
func stage3CheckSpans(t *testing.T, text string) {
	t.Helper()
	segs := harness.Segment(text)
	if len(segs) == 0 {
		t.Fatalf("Segment(%q) returned no segments", text)
	}
	if segs[0].Start != 0 || segs[len(segs)-1].End != len(text) {
		t.Fatalf("Segment(%q) spans [%d,%d), want [0,%d)", text, segs[0].Start, segs[len(segs)-1].End, len(text))
	}
	for i, seg := range segs {
		if seg.Start >= seg.End {
			t.Fatalf("segment %d %q of %q has empty span [%d,%d)", i, seg.Text, text, seg.Start, seg.End)
		}
		if !utf8.ValidString(seg.Text) {
			t.Fatalf("segment %d %q of %q is not valid UTF-8", i, seg.Text, text)
		}
		if slice := text[seg.Start:seg.End]; seg.Text != slice && !strings.EqualFold(seg.Text, slice) {
			t.Fatalf("segment %d text %q does not match its span %q of %q", i, seg.Text, slice, text)
		}
		if i > 0 && segs[i-1].End != seg.Start {
			t.Fatalf("segment %d of %q starts at %d, previous ended at %d", i, text, seg.Start, segs[i-1].End)
		}
	}
	prevEnd := -1
	for i, tok := range harness.Tokenize(text) {
		if !harness.IsWordToken(tok.Text) {
			t.Fatalf("token %d %q of %q carries no letter or digit", i, tok.Text, text)
		}
		if tok.Start >= tok.End {
			t.Fatalf("token %d %q of %q has empty span [%d,%d) (FTS5 needs iStart < iEnd)", i, tok.Text, text, tok.Start, tok.End)
		}
		if tok.End > len(text) {
			t.Fatalf("token %d %q of %q spans past the end [%d,%d)", i, tok.Text, text, tok.Start, tok.End)
		}
		if slice := text[tok.Start:tok.End]; len(slice) == 0 {
			t.Fatalf("token %d %q of %q points at an empty source span", i, tok.Text, text)
		} else if tok.Text != slice && !strings.EqualFold(tok.Text, slice) {
			t.Fatalf("token %d text %q does not match its span %q of %q", i, tok.Text, slice, text)
		}
		if prevEnd >= 0 && tok.Start < prevEnd {
			t.Fatalf("token %d %q of %q overlaps the previous token (end %d)", i, tok.Text, text, prevEnd)
		}
		prevEnd = tok.End
	}
}

// stage3OverlapTokenizer is the COLOCATED-boundary probe tokenizer. It
// segments non-compound regions with gse and, for every occurrence of the
// compound 知识图谱, emits its two sub-words FIRST and the whole compound
// LAST. The sub-word byte spans overlap the compound span — exactly what
// FTS5_TOKEN_COLOCATED exists to mark so FTS5 keeps them on one position —
// but gosqlite's emit callback has no flags parameter, and its trampoline
// passes flags=0 unconditionally (fts5_tokenizer.go), so the overlap can only
// be expressed as extra sequential positions.
type stage3OverlapTokenizer struct{}

const stage3Compound = "知识图谱"

func (stage3OverlapTokenizer) Tokenize(text string, emit func(token string, start, end int) error) error {
	base := 0 // byte offset of rest within text
	rest := text
	for {
		i := strings.Index(rest, stage3Compound)
		if i < 0 {
			return stage3EmitWords(rest, base, emit)
		}
		if err := stage3EmitWords(rest[:i], base, emit); err != nil {
			return err
		}
		start := base + i
		if err := emit("知识", start, start+6); err != nil {
			return err
		}
		if err := emit("图谱", start+6, start+12); err != nil {
			return err
		}
		if err := emit(stage3Compound, start, start+12); err != nil {
			return err
		}
		base = start + len(stage3Compound)
		rest = rest[i+len(stage3Compound):]
	}
}

// stage3EmitWords emits the gse word tokens of s, offset by base.
func stage3EmitWords(s string, base int, emit func(token string, start, end int) error) error {
	for _, tok := range harness.Tokenize(s) {
		if err := emit(tok.Text, base+tok.Start, base+tok.End); err != nil {
			return err
		}
	}
	return nil
}

// stage3TokenTexts flattens tokens to their texts for sequence comparison.
func stage3TokenTexts(tokens []harness.Token) []string {
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		out = append(out, tok.Text)
	}
	return out
}

// stage3MustID resolves a corpus node's search_id (the FTS5 rowid).
func stage3MustID(t *testing.T, ctx context.Context, db *harness.DB, nodeID string) int64 {
	t.Helper()
	id, err := harness.SearchID(ctx, db, nodeID)
	if err != nil {
		t.Fatalf("SearchID %s: %v", nodeID, err)
	}
	return id
}

// stage3AE1RowHits reports whether MATCH query returns rowid. Safe for the
// AE1 worker goroutines: it only uses t.Errorf, never t.Fatalf.
func stage3AE1RowHits(t *testing.T, db *harness.DB, query string, rowid int64) bool {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT rowid FROM "+harness.FTSTable+" WHERE "+harness.FTSTable+" MATCH ?", query)
	if err != nil {
		t.Errorf("MATCH %q: %v", query, err)
		return false
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Errorf("scan: %v", err)
			return false
		}
		if id == rowid {
			found = true
		}
	}
	return found
}

// stage3AE1OnlyRow asserts the goroutine-private query hits exactly rowid and
// nothing else — the digit token makes each goroutine's live row unique.
func stage3AE1OnlyRow(t *testing.T, db *harness.DB, query string, rowid int64) bool {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		"SELECT rowid FROM "+harness.FTSTable+" WHERE "+harness.FTSTable+" MATCH ?", query)
	if err != nil {
		t.Errorf("MATCH %q: %v", query, err)
		return false
	}
	defer rows.Close()
	var got []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Errorf("scan: %v", err)
			return false
		}
		got = append(got, id)
	}
	return len(got) == 1 && got[0] == rowid
}

// TestStage3ChineseFTS5Tokenizer is the R6/R7/AE1 stage 3 entry. Running it
// via -run TestStage3ChineseFTS5Tokenizer exercises the whole stage
// standalone: it opens its own pooled database, indexes its own corpus and
// emits the complete stage 3 metric set exactly once.
func TestStage3ChineseFTS5Tokenizer(t *testing.T) {
	ctx := context.Background()
	db := harness.Open(t) // MaxOpenConns 4 is the harness default

	s := stage3NewSuite()

	// Layer-2 corpus: ten Chinese chunk nodes plus their search rows (FTS5
	// rowid = search_id), written inside one BEGIN IMMEDIATE transaction
	// through harness.InsertSearchRow — the production index-write path.
	textByID := map[int64]string{}
	stage3WriteTx(t, s, ctx, db, func(q harness.DBTX) error {
		vec := make([]float32, db.Opts.VectorDim)
		for i, doc := range stage3Corpus {
			clear(vec)
			vec[i%7] = 1
			if err := harness.InsertNode(ctx, q, db.Opts, harness.Node{
				ID:   doc.nodeID,
				Kind: harness.KindChunk,
				Props: map[string]any{
					harness.PropText:   doc.text,
					harness.PropStatus: "active",
				},
			}); err != nil {
				return err
			}
			id, err := harness.InsertSearchRow(ctx, q, doc.nodeID, doc.text, append([]float32(nil), vec...))
			if err != nil {
				return err
			}
			textByID[id] = doc.text
		}
		return nil
	})
	if len(textByID) != len(stage3Corpus) {
		t.Fatalf("indexed %d corpus rows, want %d", len(textByID), len(stage3Corpus))
	}

	harness.EmitEnv(ctx, t, db)

	// Observed outcomes captured by the subtests and emitted as metrics at
	// the end, whatever the verdicts were.
	var (
		bm25TopRank  float64
		bm25Measured bool
		// The COLOCATED probe outcome: the driver surface cannot carry the
		// flag, and the empirical probe confirms the position shift.
		colocatedSupported = false
	)

	// ---- Scenario group 1: layer 1, the gse adapter alone (no SQLite) ------

	t.Run("layer1_tokenizer_only", func(t *testing.T) {
		// Exact token sequences, probed with gse v1.3.3's embedded zh_s
		// dictionary. Notably the "professional long words" the plan expected
		// (知识图谱, 实体关系抽取) are NOT dictionary entries and split, while
		// 全文检索 / 关键步骤 / 互为补充 ARE single tokens — the segmentation
		// asymmetry every query expectation below is built on.
		sequences := []struct {
			text string
			want []string
		}{
			{"知识图谱用节点和边表示实体之间的关系",
				[]string{"知识", "图谱", "用", "节点", "和", "边", "表示", "实体", "之间", "的", "关系"}},
			{"实体关系抽取是从文本中构建知识图谱的关键步骤",
				[]string{"实体", "关系", "抽取", "是从", "文本", "中", "构建", "知识", "图谱", "的", "关键步骤"}},
			{"知识图谱在智能问答与语义检索中的应用日益广泛，知识图谱为检索增强生成提供结构化支撑。",
				[]string{"知识", "图谱", "在", "智能", "问答", "与", "语义", "检索", "中", "的", "应用", "日益", "广泛", "知识", "图谱", "为", "检索", "增强", "生成", "提供", "结构化", "支撑"}},
			{"向量检索通过嵌入模型把文本转换成向量，再用余弦相似度找最近的邻居。",
				[]string{"向量", "检索", "通过", "嵌入", "模型", "把", "文本", "转换成", "向量", "再", "用", "余弦", "相似", "度", "找", "最近", "的", "邻居"}},
			{"SQLite向量检索GraphRAG把关键词召回与语义召回融合。",
				[]string{"sqlite", "向量", "检索", "graphrag", "把", "关键词", "召回", "与", "语义", "召回", "融合"}},
			{"全文检索把中文切分成词语后建立倒排索引。",
				[]string{"全文检索", "把", "中文", "切", "分成", "词语", "后", "建立", "倒排", "索引"}},
			{"全文检索与向量检索互为补充，中文全文检索依赖分词器的质量。",
				[]string{"全文检索", "与", "向量", "检索", "互为补充", "中文", "全文检索", "依赖", "分词器", "的", "质量"}},
			{"图数据库支持图查询语言和事务一致性。",
				[]string{"图", "数据库", "支持", "图", "查询语言", "和", "事务", "一致性"}},
			{"短词检索：图与图谱的区别。",
				[]string{"短", "词", "检索", "图", "与", "图谱", "的", "区别"}},
			{"知识服务依赖图谱数据，图谱支撑知识应用。",
				[]string{"知识", "服务", "依赖", "图谱", "数据", "图谱", "支撑", "知识", "应用"}},
			// Query and AE1 strings whose FTS5 behavior layer 2 relies on.
			{"知识图谱", []string{"知识", "图谱"}},
			{"中文全文", []string{"中文", "全文"}},
			{"实体关系抽取", []string{"实体", "关系", "抽取"}},
			{"知识图谱中的实体关系抽取", []string{"知识", "图谱", "中", "的", "实体", "关系", "抽取"}},
			{"SQLite向量检索GraphRAG", []string{"sqlite", "向量", "检索", "graphrag"}},
			{"短词检索", []string{"短", "词", "检索"}},
			{"第1条连接池探针记录", []string{"第", "1", "条", "连接池", "探针", "记录"}},
			{"并发写入苹果文档3号", []string{"并发", "写入", "苹果", "文档", "3", "号"}},
			{"并发更新香蕉文档3号", []string{"并发", "更新", "香蕉", "文档", "3", "号"}},
			{stage3UpdateText,
				[]string{"语义", "解析", "与", "意图", "识别", "是", "问答", "系统", "的", "前置", "环节"}},
		}

		s.runLayer1(t, "layer1_exact_token_sequences", func(t *testing.T) {
			for _, seq := range sequences {
				if got := stage3TokenTexts(harness.Tokenize(seq.text)); !slices.Equal(got, seq.want) {
					t.Errorf("Tokenize(%q) = %v, want %v (gse zh_s dictionary behavior drifted)",
						seq.text, got, seq.want)
				}
			}
		})

		s.runLayer1(t, "layer1_short_words", func(t *testing.T) {
			// 1-2 character words are first-class tokens: single 图, standalone
			// 检索, and 短词 splits into 短+词 (not a dictionary entry).
			for _, tc := range []struct {
				text string
				want []string
			}{
				{"图", []string{"图"}},
				{"检索", []string{"检索"}},
				{"短词", []string{"短", "词"}},
				{"图 检索", []string{"图", "检索"}},
			} {
				if got := stage3TokenTexts(harness.Tokenize(tc.text)); !slices.Equal(got, tc.want) {
					t.Errorf("Tokenize(%q) = %v, want %v", tc.text, got, tc.want)
				}
			}
		})

		s.runLayer1(t, "layer1_mixed_chinese_english", func(t *testing.T) {
			// gse's package-level ToLower folds English runs: SQLite -> sqlite,
			// GraphRAG -> graphrag, so FTS5 term text is lowercase for ASCII.
			got := stage3TokenTexts(harness.Tokenize("SQLite向量检索GraphRAG"))
			want := []string{"sqlite", "向量", "检索", "graphrag"}
			if !slices.Equal(got, want) {
				t.Errorf("mixed-language tokens = %v, want %v", got, want)
			}
		})

		s.runLayer1(t, "layer1_punctuation_and_whitespace", func(t *testing.T) {
			// Full-width punctuation survives as single-character segments
			// with pos "x" and is dropped by the adapter; whitespace-only and
			// punctuation-only input produce segments but zero tokens — no
			// panic, no out-of-range span.
			for _, empty := range []string{"   ", "，。！", "。"} {
				if tokens := harness.Tokenize(empty); len(tokens) != 0 {
					t.Errorf("Tokenize(%q) = %v, want no tokens", empty, stage3TokenTexts(tokens))
				}
				stage3CheckSpans(t, empty) // must not panic or go out of range
			}
			var punct []harness.Token
			for _, seg := range harness.Segment("全角标点，测试。") {
				if !harness.IsWordToken(seg.Text) {
					punct = append(punct, seg)
				}
			}
			if len(punct) != 2 || punct[0].Text != "，" || punct[1].Text != "。" {
				t.Fatalf("punctuation segments = %v, want [， 。]", punct)
			}
			for _, p := range punct {
				if p.Pos != "x" {
					t.Errorf("punctuation segment %q pos = %q, want x", p.Text, p.Pos)
				}
				if r := []rune(p.Text); len(r) != 1 {
					t.Errorf("punctuation segment %q is %d runes, want 1", p.Text, len(r))
				}
			}
			if got := stage3TokenTexts(harness.Tokenize("全角标点，测试。")); !slices.Equal(got, []string{"全角", "标点", "测试"}) {
				t.Errorf("tokens around full-width punctuation = %v, want [全角 标点 测试]", got)
			}
		})

		s.runLayer1(t, "layer1_byte_spans_monotonic", func(t *testing.T) {
			// Every corpus and query text must produce contiguous raw segments
			// covering [0, len(text)) and non-overlapping in-bounds word token
			// spans — snippet() and highlight() are computed from these spans,
			// so a drifted offset shows up as garbled highlighting.
			texts := make([]string, 0, len(stage3Corpus)+6)
			for _, doc := range stage3Corpus {
				texts = append(texts, doc.text)
			}
			texts = append(texts, "中文全文", "知识图谱 实体关系", stage3UpdateText,
				"第1条连接池探针记录", "并发写入苹果文档3号", "SQLite向量检索GraphRAG")
			for _, text := range texts {
				stage3CheckSpans(t, text)
			}
		})

		s.runLayer1(t, "layer1_adapter_emits_tokenize_exactly", func(t *testing.T) {
			// The FTS5 adapter must emit exactly harness.Tokenize's tokens and
			// spans — layer 2's index contents are only as good as this
			// identity.
			var _ sqlite.FTS5Tokenizer = harness.JiebaTokenizer{}
			for _, text := range []string{
				stage3Corpus[4].text, "SQLite向量检索GraphRAG", "全角标点，测试。", stage3UpdateText,
			} {
				want := harness.Tokenize(text)
				var emitted []harness.Token
				tk := harness.JiebaTokenizer{}
				if err := tk.Tokenize(text, func(token string, start, end int) error {
					emitted = append(emitted, harness.Token{Text: token, Start: start, End: end})
					return nil
				}); err != nil {
					t.Fatalf("adapter Tokenize(%q): %v", text, err)
				}
				if len(emitted) != len(want) {
					t.Fatalf("adapter emitted %d tokens for %q, want %d", len(emitted), text, len(want))
				}
				for i := range emitted {
					// Pos is not part of the FTS5 emit surface (the adapter
					// drops it), so compare text and byte spans only.
					if emitted[i].Text != want[i].Text || emitted[i].Start != want[i].Start || emitted[i].End != want[i].End {
						t.Errorf("adapter token %d of %q = %q[%d,%d), want %q[%d,%d)",
							i, text, emitted[i].Text, emitted[i].Start, emitted[i].End,
							want[i].Text, want[i].Start, want[i].End)
					}
				}
			}
		})
	})

	// ---- Scenario group 2: layer 2, FTS5 through the 4-connection pool -----

	t.Run("layer2_pool_fts_queries", func(t *testing.T) {
		d := func(nodeID string) int64 { return stage3MustID(t, ctx, db, nodeID) }

		// Term queries: exact non-empty hit sets (the search pattern doc
		// forbids passing on err == nil alone).
		s.runLayer2(t, stage3AreaTerm, "term_query_exact_hit_sets", func(t *testing.T) {
			stage3ExpectIDs(t, s, ctx, db, textByID, "term 向量", "向量",
				[]int64{d("chunk:s3-04"), d("chunk:s3-05"), d("chunk:s3-07")})
			stage3ExpectIDs(t, s, ctx, db, textByID, "term 中文", "中文",
				[]int64{d("chunk:s3-06"), d("chunk:s3-07")})
			stage3ExpectIDs(t, s, ctx, db, textByID, "term 图", "图",
				[]int64{d("chunk:s3-08"), d("chunk:s3-09")})
			stage3ExpectIDs(t, s, ctx, db, textByID, "term 短词", "短词",
				[]int64{d("chunk:s3-09")})
			stage3ExpectIDs(t, s, ctx, db, textByID, "term 余弦", "余弦",
				[]int64{d("chunk:s3-04")})
		})

		s.runLayer2(t, stage3AreaTerm, "term_query_implicit_and", func(t *testing.T) {
			// Space-separated barewords are implicit AND (order and adjacency
			// irrelevant): 实体 图谱 matches both s3-01 (实体之间的关系) and
			// s3-02, which the adjacency phrase below must NOT.
			stage3ExpectSet(t, s, ctx, db, textByID, "AND 实体 图谱", "实体 图谱",
				[]int64{d("chunk:s3-01"), d("chunk:s3-02")})
			stage3ExpectSet(t, s, ctx, db, textByID, "AND 知识 图谱", "知识 图谱",
				[]int64{d("chunk:s3-01"), d("chunk:s3-02"), d("chunk:s3-03"), d("chunk:s3-10")})
		})

		s.runLayer2(t, stage3AreaTerm, "term_query_explicit_and_or", func(t *testing.T) {
			stage3ExpectSet(t, s, ctx, db, textByID, "explicit AND", "向量 AND 中文",
				[]int64{d("chunk:s3-07")})
			// OR across disjoint documents: both single-term hits return. The
			// order follows bm25 — s3-08 first (8 tokens vs 18: shorter
			// document, higher bm25 weight at the same tf=1). Observed ranks:
			// -2.131616 vs -1.525852.
			stage3ExpectIDs(t, s, ctx, db, textByID, "explicit OR", "余弦 OR 事务",
				[]int64{d("chunk:s3-08"), d("chunk:s3-04")})
		})

		// Characterization surprise: SQLite FTS5 folds a multi-token bareword
		// into an implicit phrase. MATCH '知识图谱' tokenizes to 知识+图谱 and
		// demands adjacency, so it EXCLUDES s3-10 (知识…图谱…知识, never
		// adjacent) even though the implicit AND over the same tokens matches
		// it. Callers writing "term" queries in Chinese compound form are
		// silently writing phrase queries.
		s.runLayer2(t, stage3AreaTerm, "term_query_bareword_is_implicit_phrase", func(t *testing.T) {
			stage3ExpectSet(t, s, ctx, db, textByID, "bareword 知识图谱", "知识图谱",
				[]int64{d("chunk:s3-01"), d("chunk:s3-02"), d("chunk:s3-03")})
			stage3ExpectSet(t, s, ctx, db, textByID, "AND contrast 知识 图谱", "知识 图谱",
				[]int64{d("chunk:s3-01"), d("chunk:s3-02"), d("chunk:s3-03"), d("chunk:s3-10")})
		})

		// Adjacency phrases whose expectations follow the REAL segmentation:
		// 实体关系 is adjacent inside s3-02 (实体+关系+抽取); the plan's example
		// "知识图谱 实体关系" is a 4-token phrase 知识/图谱/实体/关系 whose
		// adjacency no document satisfies (的 / 关键步骤 sit in between).
		s.runLayer2(t, stage3AreaPhrase, "phrase_match_and_miss", func(t *testing.T) {
			stage3ExpectIDs(t, s, ctx, db, textByID, "phrase 实体 关系", `"实体 关系"`,
				[]int64{d("chunk:s3-02")})
			// The three adjacency hits are compared as a set: bm25 orders them
			// [s3-03, s3-01, s3-02] (s3-03 carries the phrase twice), which is
			// exactly the order the ranking case relies on.
			stage3ExpectSet(t, s, ctx, db, textByID, "phrase 知识 图谱", `"知识 图谱"`,
				[]int64{d("chunk:s3-01"), d("chunk:s3-02"), d("chunk:s3-03")})
			// 关键步骤 is ONE dictionary token, so the phrase 关键+步骤 finds
			// nothing — segmentation again, not registration.
			stage3ExpectIDs(t, s, ctx, db, textByID, "phrase 关键 步骤", `"关键 步骤"`, nil)
		})

		s.runLayer2(t, stage3AreaPhrase, "phrase_plan_example_misses_by_adjacency", func(t *testing.T) {
			// The plan's example, quoted: zero hits because adjacency breaks
			// between 图谱 and 实体 in every document. All four tokens DO
			// exist in s3-02 — this miss is phrase semantics over the
			// dictionary cut, not a registration failure (the query ran
			// without error).
			stage3ExpectIDs(t, s, ctx, db, textByID, `quoted "知识图谱 实体关系"`, `"知识图谱 实体关系"`, nil)
			// The identical string unquoted becomes AND(phrase 知识图谱,
			// phrase 实体关系) and matches s3-02, which carries both phrases
			// apart. Callers must know quoting changes everything here.
			stage3ExpectSet(t, s, ctx, db, textByID, "unquoted 知识图谱 实体关系", "知识图谱 实体关系",
				[]int64{d("chunk:s3-02")})
		})

		// Segmentation-miss probe feeding the R7 attribution demo: the query
		// executes fine (no error, so not registration) and returns zero
		// because 全文 is a query token the documents never produced (they
		// carry the single token 全文检索). The classifier must label it
		// segmentation.
		s.runLayer2(t, stage3AreaTerm, "term_query_segmentation_miss_classified", func(t *testing.T) {
			if got := stage3QueryIDs(t, s, ctx, db, "中文全文"); len(got) != 0 {
				t.Fatalf("MATCH 中文全文 = %v, want zero hits (documents carry 全文检索 as one token)", got)
			}
			missing := stage3MissingTokens("中文全文",
				[]string{textByID[d("chunk:s3-06")], textByID[d("chunk:s3-07")]})
			if !slices.Equal(missing, []string{"全文"}) {
				t.Fatalf("segmentation classifier missing tokens = %v, want [全文]", missing)
			}
			harness.EmitValue(t, report.Stage3, "segmentation_miss_query", "中文全文:0_hits:attribution=segmentation")
			// Contrast on the same documents: the token 中文 exists and hits.
			stage3ExpectSet(t, s, ctx, db, textByID, "term 中文", "中文",
				[]int64{d("chunk:s3-06"), d("chunk:s3-07")})
		})

		// bm25 ranking: the 向量 documents are the minority (3 of 10), so all
		// ranks are strictly negative. s3-04 carries 向量 twice (tf=2) and
		// must rank first; s3-05 and s3-07 tie exactly (tf=1 and 11 tokens
		// each — FTS5 measures document length in tokens). Observed ranks:
		// -0.915897 / -0.786473 / -0.786473.
		s.runLayer2(t, stage3AreaBM25, "bm25_ordering_negative_ranks", func(t *testing.T) {
			ids, ranks := stage3QueryRanks(t, s, ctx, db, "向量")
			want := []int64{d("chunk:s3-04"), d("chunk:s3-05"), d("chunk:s3-07")}
			if !slices.Equal(ids, want) {
				t.Fatalf("ranking of MATCH 向量 = %v, want %v", ids, want)
			}
			for i, r := range ranks {
				if r >= 0 {
					t.Errorf("rank %d of MATCH 向量 = %f, want strictly negative", i, r)
				}
				if i > 0 && ranks[i-1] > ranks[i] {
					t.Errorf("ranks not ascending by score: %v", ranks)
				}
			}
			if ranks[0] >= ranks[1] {
				t.Errorf("tf=2 document must score strictly better (more negative): %v", ranks)
			}
			if ranks[1] != ranks[2] {
				t.Errorf("tf=1 documents of equal token count must tie exactly: %v", ranks)
			}
			// The multi-term query sums per-term contributions; the tf=2
			// document still leads. Observed: -0.915898 / -0.786474 / -0.786474.
			ids2, _ := stage3QueryRanks(t, s, ctx, db, "向量 检索")
			if !slices.Equal(ids2, want) {
				t.Fatalf("ranking of MATCH 向量 检索 = %v, want %v", ids2, want)
			}
			// A document without the term is absent (s3-01 has no 向量 token).
			if slices.Contains(ids, d("chunk:s3-01")) {
				t.Errorf("document without the term appeared in the ranking: %v", ids)
			}
			bm25TopRank = ranks[0]
			bm25Measured = true
		})

		s.runLayer2(t, stage3AreaBM25, "bm25_half_corpus_idf_clamped", func(t *testing.T) {
			// Characterization: a term in exactly half the documents has
			// idf<=0; FTS5 replaces a non-positive idf with 1e-6, so bm25
			// stays negative but shrinks to ~-0.000001 (displayed -0.0000).
			// Observed for 检索 and 图谱 (5/10 documents each).
			for _, term := range []string{"检索", "图谱"} {
				_, ranks := stage3QueryRanks(t, s, ctx, db, term)
				if len(ranks) != 5 {
					t.Fatalf("MATCH %s hit %d documents, want 5", term, len(ranks))
				}
				for i, r := range ranks {
					if r >= 0 || r < -1e-4 {
						t.Errorf("MATCH %s rank %d = %f, want the clamped ~-1e-6 magnitude", term, i, r)
					}
				}
			}
		})

		// snippet() highlighting: markers are placed from the tokenizer's
		// byte offsets; adjacent matched tokens merge into ONE span
		// ([实体关系] for the phrase "实体 关系"). All strings below are the
		// probed outputs on this corpus.
		s.runLayer2(t, stage3AreaSnippet, "snippet_highlight_valid_utf8", func(t *testing.T) {
			for _, tc := range []struct {
				matchExpr string
				nodeID    string
				want      string
			}{
				{`"实体 关系"`, "chunk:s3-02", "[实体关系]抽取是从文本中构建知识图谱的关键步骤"},
				{"向量", "chunk:s3-04", "[向量]检索通过嵌入模型把文本转换成[向量]，再用余弦…"},
				{"向量", "chunk:s3-05", "SQLite[向量]检索GraphRAG把关键词召回与语义召回融合。"},
				{"向量", "chunk:s3-07", "全文检索与[向量]检索互为补充，中文全文检索依赖分词器的质量。"},
				{"短词", "chunk:s3-09", "[短词]检索：图与图谱的区别。"},
			} {
				got := stage3SnippetFor(t, s, ctx, db, tc.matchExpr, d(tc.nodeID))
				if got != tc.want {
					t.Errorf("snippet(%q, row %s) = %q, want %q", tc.matchExpr, tc.nodeID, got, tc.want)
					continue
				}
				stage3CheckSnippet(t, fmt.Sprintf("snippet(%q, %s)", tc.matchExpr, tc.nodeID), got, textByID[d(tc.nodeID)])
			}
			// The s3-04 snippet was truncated at the 12-token window: it ends
			// with the ellipsis, while s3-05 (11 tokens) fits whole.
			if snip := stage3SnippetFor(t, s, ctx, db, "向量", d("chunk:s3-04")); !strings.HasSuffix(snip, "…") {
				t.Errorf("truncated snippet %q does not end with the ellipsis", snip)
			}
			if snip := stage3SnippetFor(t, s, ctx, db, "向量", d("chunk:s3-05")); strings.Contains(snip, "…") {
				t.Errorf("untruncated snippet %q contains an ellipsis", snip)
			}
		})

		// Typed API probe (plan exploration item): fts.New cannot register a
		// custom tokenizer, but fts.Open attaches to the raw tokenize='jieba'
		// table through the pool without validating the schema. Observed: it
		// works — SearchSlice returns the same hits, ranks and snippets as the
		// raw SQL path.
		s.runLayer2(t, stage3AreaTyped, "typed_fts_open_reads_jieba_table", func(t *testing.T) {
			idx, err := fts.Open[int64, string](db.SQL(), harness.FTSTable)
			if err != nil {
				harness.EmitValue(t, report.Stage3, "fts_typed_open_status", "open_failed: "+err.Error())
				t.Fatalf("fts.Open: %v", err)
			}
			hits, err := idx.SearchSlice(ctx, fts.Term("向量"), fts.WithRanking(),
				fts.WithSnippet("value", "[", "]", "…", 12), fts.WithLimit(5))
			if err != nil {
				if stage3IsTokenizerErr(err) {
					s.classify(stage3AttributionRegistration)
				}
				harness.EmitValue(t, report.Stage3, "fts_typed_open_status", "search_failed: "+err.Error())
				t.Fatalf("typed SearchSlice: %v", err)
			}
			var got []int64
			for _, h := range hits {
				got = append(got, h.Key)
				if h.Rank >= 0 {
					t.Errorf("typed hit %d rank = %f, want negative", h.Key, h.Rank)
				}
			}
			want := []int64{d("chunk:s3-04"), d("chunk:s3-05"), d("chunk:s3-07")}
			if !slices.Equal(got, want) {
				t.Errorf("typed SearchSlice keys = %v, want %v", got, want)
			}
			if len(hits) > 0 && hits[0].Snippet != "[向量]检索通过嵌入模型把文本转换成[向量]，再用余弦…" {
				t.Errorf("typed snippet = %q", hits[0].Snippet)
			}
			harness.EmitValue(t, report.Stage3, "fts_typed_open_status", "open_and_search_ok")
		})
	})

	// ---- Scenario group 3: per-physical-connection tokenizer probe ---------

	t.Run("per_connection_tokenizer", func(t *testing.T) {
		s.runLayer2(t, stage3AreaPerConn, "per_connection_all_four_slots_index_and_match", func(t *testing.T) {
			// Pin ALL four pool slots at once. Every physical connection must see
			// the jieba registration (harness installs it via RegisterAutoHook on
			// each new connection): index a distinct Chinese document on the
			// connection and match it on the same one. No pool queries may happen
			// while all slots are pinned.
			const probed = 4
			conns := make([]*sql.Conn, probed)
			for i := range conns {
				c, err := db.Conn(ctx)
				if err != nil {
					t.Fatalf("pin connection %d: %v", i, err)
				}
				conns[i] = c
				// Released even after a Fatalf, so an aborted probe never
				// leaves every pool slot pinned (the next pool query would hang).
				t.Cleanup(func() { _ = c.Close() })
			}
			if got := db.Stats().OpenConnections; got != probed {
				t.Errorf("pinned %d connections but pool reports %d open", probed, got)
			}
			for i, c := range conns {
				rowid := int64(800001 + i)
				text := stage3PerConnText(i)
				if _, err := c.ExecContext(ctx,
					"INSERT INTO "+harness.FTSTable+"(rowid, value) VALUES (?, ?)", rowid, text); err != nil {
					if stage3IsTokenizerErr(err) {
						s.classify(stage3AttributionRegistration)
					}
					t.Fatalf("connection %d: insert: %v", i, err)
				}
				var hits int
				if err := c.QueryRowContext(ctx,
					"SELECT count(*) FROM "+harness.FTSTable+" WHERE "+harness.FTSTable+" MATCH ?",
					"探针").Scan(&hits); err != nil {
					if stage3IsTokenizerErr(err) {
						s.classify(stage3AttributionRegistration)
					}
					t.Fatalf("connection %d: MATCH: %v", i, err)
				}
				if hits != 1 {
					t.Errorf("connection %d: MATCH 探针 hits = %d, want exactly this connection's row", i, hits)
				}
				if _, err := c.ExecContext(ctx, "DELETE FROM "+harness.FTSTable+" WHERE rowid = ?", rowid); err != nil {
					t.Fatalf("connection %d: delete: %v", i, err)
				}
			}
			for i, c := range conns {
				if err := c.Close(); err != nil {
					t.Errorf("close connection %d: %v", i, err)
				}
			}
			harness.Emit(t, report.Stage3, "pool_physical_connections_probed", probed)
			// Slots released; the probe rows must be gone.
			if got := stage3FTSCount(t, s, ctx, db); got != len(stage3Corpus) {
				t.Errorf("chunk_fts holds %d rows after the probe, want %d (probe rows must clean up)", got, len(stage3Corpus))
			}
		})
	})

	// ---- Scenario group 4: update and delete sync --------------------------

	t.Run("update_delete_sync", func(t *testing.T) {
		d := func(nodeID string) int64 { return stage3MustID(t, ctx, db, nodeID) }
		target := d("chunk:s3-02")

		// Verify from a DIFFERENT pooled connection than the writer: pin the
		// verifier first so the writer transaction lands on another slot.
		verifier, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("pin verifier connection: %v", err)
		}
		defer verifier.Close()

		s.runLayer2(t, stage3AreaUpdate, "update_swaps_old_terms_for_new", func(t *testing.T) {
			// Before: 实体 hits s3-01 and the row this update rewrites.
			stage3ExpectSet(t, s, ctx, verifier, textByID, "pre-update 实体", "实体",
				[]int64{d("chunk:s3-01"), target})

			stage3WriteTx(t, s, ctx, db, func(q harness.DBTX) error {
				// harness.UpdateSearchRow rewrites the FTS5 document as an
				// explicit DELETE + INSERT inside the transaction — the
				// production update path.
				_, err := harness.UpdateSearchRow(ctx, q, target, stage3UpdateText,
					harness.HashVector(stage3UpdateText, db.Opts.VectorDim))
				return err
			})
			textByID[target] = stage3UpdateText

			// Rowid unchanged, document replaced.
			var value string
			if err := verifier.QueryRowContext(ctx,
				"SELECT value FROM "+harness.FTSTable+" WHERE rowid = ?", target).Scan(&value); err != nil {
				t.Fatalf("read updated row: %v", err)
			}
			if value != stage3UpdateText {
				t.Errorf("row %d value = %q, want the updated text", target, stage3UpdateText)
			}
			// Old terms dropped for this row: 实体 only remains in s3-01; the
			// phrase 实体 关系 (its adjacency lived in s3-02) is gone entirely.
			stage3ExpectSet(t, s, ctx, verifier, textByID, "post-update 实体", "实体",
				[]int64{d("chunk:s3-01")})
			stage3ExpectIDs(t, s, ctx, verifier, textByID, "post-update phrase 实体 关系", `"实体 关系"`, nil)
			// 知识 vanished from the rewritten row, so the bareword
			// (implicit phrase) hits shrink to the untouched documents.
			stage3ExpectSet(t, s, ctx, verifier, textByID, "post-update 知识", "知识",
				[]int64{d("chunk:s3-01"), d("chunk:s3-03"), d("chunk:s3-10")})
			// The new term hits exactly the rewritten row (意图 exists only
			// there).
			stage3ExpectSet(t, s, ctx, verifier, textByID, "post-update 意图", "意图",
				[]int64{target})
		})

		s.runLayer2(t, stage3AreaDelete, "delete_drops_all_hits", func(t *testing.T) {
			victim := d("chunk:s3-09")
			before := stage3FTSCount(t, s, ctx, verifier)

			stage3WriteTx(t, s, ctx, db, func(q harness.DBTX) error {
				return harness.DeleteSearchRow(ctx, q, victim)
			})

			if after := stage3FTSCount(t, s, ctx, verifier); after != before-1 {
				t.Errorf("chunk_fts count %d -> %d, want exactly one row removed", before, after)
			}
			// 短词 existed only in the deleted document: zero hits now.
			stage3ExpectIDs(t, s, ctx, verifier, textByID, "post-delete 短词", "短词", nil)
			// The victim is gone from every remaining hit set (observed 图谱
			// set shrinks to s3-01/03/10 after the update above).
			stage3ExpectSet(t, s, ctx, verifier, textByID, "post-delete 图谱", "图谱",
				[]int64{d("chunk:s3-01"), d("chunk:s3-03"), d("chunk:s3-10")})
			var gone int
			if err := verifier.QueryRowContext(ctx,
				"SELECT count(*) FROM "+harness.FTSTable+" WHERE rowid = ?", victim).Scan(&gone); err != nil {
				t.Fatalf("count victim row: %v", err)
			}
			if gone != 0 {
				t.Errorf("deleted rowid %d still present", victim)
			}
		})
	})

	// ---- Scenario group 5: negative control (registration signature) -------

	t.Run("negative_control", func(t *testing.T) {
		s.runLayer2(t, stage3AreaNegative, "unregistered_tokenizer_name_rejected", func(t *testing.T) {
			// An unknown tokenizer name must fail at CREATE VIRTUAL TABLE
			// time with the registration signature. Observed error text:
			// "SQL logic error: no such tokenizer: stage3_nosuch (1)".
			_, err := db.ExecContext(ctx,
				"CREATE VIRTUAL TABLE stage3_neg_fts USING fts5(value, tokenize='stage3_nosuch')")
			if err == nil {
				t.Fatal("CREATE VIRTUAL TABLE with unknown tokenizer succeeded, want rejection")
			}
			if !strings.Contains(err.Error(), "no such tokenizer: stage3_nosuch") {
				t.Fatalf("error = %v, want it to contain no such tokenizer: stage3_nosuch", err)
			}
			// The attribution helper must classify this as a registration-
			// mechanism failure — the R7 label for "tokenizer never became
			// available", as opposed to a dictionary cut behaving oddly.
			if !stage3IsTokenizerErr(err) {
				t.Fatalf("classifier missed the registration signature in %q", err.Error())
			}
			harness.EmitValue(t, report.Stage3, "negative_control_error", err.Error())
			harness.EmitValue(t, report.Stage3, "negative_control_attribution", stage3AttributionRegistration)
		})
	})

	// ---- Scenario group 6: FTS5_TOKEN_COLOCATED boundary probe -------------

	t.Run("colocated_boundary_probe", func(t *testing.T) {
		s.runLayer2(t, stage3AreaColocated, "colocated_overlap_tokenizer_breaks_phrase_adjacency", func(t *testing.T) {
			// Register the experimental tokenizer on ONE pinned connection
			// (RegisterFTS5Tokenizer is per-connection; a scratch table keeps
			// the experiment off the shared chunk_fts schema).
			sc, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("pin connection: %v", err)
			}
			defer sc.Close()
			if err := sc.Raw(func(driverConn any) error {
				conn := driverConn.(*sqlite.Conn)
				return conn.RegisterFTS5Tokenizer("stage3_overlap",
					func(args []string) (sqlite.FTS5Tokenizer, error) {
						return stage3OverlapTokenizer{}, nil
					})
			}); err != nil {
				t.Fatalf("register stage3_overlap: %v", err)
			}
			if _, err := sc.ExecContext(ctx, "DROP TABLE IF EXISTS stage3_overlap_fts"); err != nil {
				t.Fatalf("drop scratch table: %v", err)
			}
			if _, err := sc.ExecContext(ctx,
				"CREATE VIRTUAL TABLE stage3_overlap_fts USING fts5(value, tokenize='stage3_overlap')"); err != nil {
				if stage3IsTokenizerErr(err) {
					s.classify(stage3AttributionRegistration)
				}
				t.Fatalf("create scratch table: %v", err)
			}
			if _, err := sc.ExecContext(ctx,
				"INSERT INTO stage3_overlap_fts(rowid, value) VALUES (1, ?)", "知识图谱应用"); err != nil {
				t.Fatalf("insert doc 1: %v", err)
			}
			if _, err := sc.ExecContext(ctx,
				"INSERT INTO stage3_overlap_fts(rowid, value) VALUES (2, ?)", "图谱应用与知识服务"); err != nil {
				t.Fatalf("insert doc 2: %v", err)
			}

			matchOverlap := func(matchExpr string) []int64 {
				t.Helper()
				rows, err := sc.QueryContext(ctx,
					"SELECT rowid FROM stage3_overlap_fts WHERE stage3_overlap_fts MATCH ?", matchExpr)
				if err != nil {
					if stage3IsTokenizerErr(err) {
						s.classify(stage3AttributionRegistration)
					}
					t.Fatalf("overlap MATCH %q: %v", matchExpr, err)
				}
				defer rows.Close()
				var out []int64
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						t.Fatalf("scan: %v", err)
					}
					out = append(out, id)
				}
				return out
			}

			// Term queries all work: the overlapping tokens are indexed (row
			// 1 = 知识图谱应用, row 2 = 图谱应用与知识服务).
			for _, tc := range []struct {
				term string
				want []int64
			}{
				{"知识", []int64{1, 2}},
				{"图谱", []int64{1, 2}},
				{"应用", []int64{1, 2}},
				{"知识图谱", []int64{1}},
			} {
				if got := matchOverlap(tc.term); !slices.Equal(got, tc.want) {
					t.Errorf("overlap MATCH %q = %v, want %v", tc.term, got, tc.want)
				}
			}

			// The tokenizer emits, for row 1: 知识[0,6) 图谱[6,12) 知识图谱[0,12)
			// 应用[12,18) — positions 0,1,2,3. The sub-word phrase INSIDE the
			// compound stays adjacent and matches…
			if got := matchOverlap(`"知识 图谱"`); !slices.Equal(got, []int64{1}) {
				t.Errorf(`overlap MATCH "知识 图谱" = %v, want [1]`, got)
			}
			// …but the phrase ACROSS the compound breaks: 图谱 sits at
			// position 1, the whole-word token at 2, 应用 at 3, so "图谱 应用"
			// is no longer adjacent in row 1 — while row 2 (no compound)
			// matches. The same text matches the jieba table (contrast below),
			// isolating the position shift as the cause.
			if got := matchOverlap(`"图谱 应用"`); !slices.Equal(got, []int64{2}) {
				t.Errorf(`overlap MATCH "图谱 应用" = %v, want [2] (adjacency across the compound must break)`, got)
			}
			// A query written in compound form matches again: the query is
			// tokenized by the same overlap tokenizer, so its tokens land on
			// positions 0..3 exactly.
			if got := matchOverlap(`"知识图谱 应用"`); !slices.Equal(got, []int64{1}) {
				t.Errorf(`overlap MATCH "知识图谱 应用" = %v, want [1]`, got)
			}

			// Contrast on the shared jieba table: identical text, identical
			// phrase, adjacency holds — the jieba cut emits no overlapping
			// extra token.
			if _, err := db.ExecContext(ctx,
				"INSERT INTO "+harness.FTSTable+"(rowid, value) VALUES (99001, ?)", "知识图谱应用"); err != nil {
				t.Fatalf("insert jieba contrast row: %v", err)
			}
			jiebaHits := func() []int64 {
				rows, err := db.QueryContext(ctx,
					"SELECT rowid FROM "+harness.FTSTable+" WHERE "+harness.FTSTable+" MATCH ?", `"图谱 应用"`)
				if err != nil {
					t.Fatalf("jieba contrast MATCH: %v", err)
				}
				defer rows.Close()
				var out []int64
				for rows.Next() {
					var id int64
					if err := rows.Scan(&id); err != nil {
						t.Fatalf("scan: %v", err)
					}
					out = append(out, id)
				}
				return out
			}()
			if !slices.Equal(jiebaHits, []int64{99001}) {
				t.Errorf(`jieba MATCH "图谱 应用" on 知识图谱应用 = %v, want [99001]`, jiebaHits)
			}
			if _, err := db.ExecContext(ctx, "DELETE FROM "+harness.FTSTable+" WHERE rowid = 99001"); err != nil {
				t.Errorf("delete contrast row: %v", err)
			}

			// The boundary itself: the Go emit callback carries no flags
			// parameter, and the driver's trampoline calls FTS5's xToken with
			// flags hardcoded to 0 (gosqlite.org@v0.14.0/fts5_tokenizer.go) —
			// record the emission with its overlapping spans to show what the
			// flag would have been needed FOR.
			var emission []string
			if err := (stage3OverlapTokenizer{}).Tokenize("知识图谱应用",
				func(token string, start, end int) error {
					emission = append(emission, fmt.Sprintf("%s[%d,%d)", token, start, end))
					return nil
				}); err != nil {
				t.Fatalf("probe tokenize: %v", err)
			}
			wantEmission := []string{"知识[0,6)", "图谱[6,12)", "知识图谱[0,12)", "应用[12,18)"}
			if !slices.Equal(emission, wantEmission) {
				t.Errorf("overlap emission = %v, want %v", emission, wantEmission)
			}

			if _, err := sc.ExecContext(ctx, "DROP TABLE stage3_overlap_fts"); err != nil {
				t.Errorf("drop scratch table: %v", err)
			}

			harness.EmitValue(t, report.Stage3, "colocated_probe_detail",
				"overlap table (compound + sub-words emitted sequentially, flags forced to 0): term queries all hit; "+
					`phrase "知识 图谱" still matches row 1 (sub-words adjacent at positions 0,1); `+
					`phrase "图谱 应用" misses row 1 and hits only row 2 (the whole-word token at position 2 breaks adjacency; `+
					`the same text matches the jieba table); phrase "知识图谱 应用" matches because the query is tokenized by the same overlap tokenizer; `+
					"emission 知识[0,6) 图谱[6,12) 知识图谱[0,12) 应用[12,18) — overlapping spans, no flag parameter to mark them colocated")
			harness.EmitValue(t, report.Stage3, "colocated_note",
				"gosqlite.org v0.14.0 cannot pass FTS5_TOKEN_COLOCATED (no flags in the Go emit callback; trampoline hardcodes xToken flags to 0), "+
					"so tokenizers that emit overlapping spans shift FTS5 positions and break phrase adjacency across the overlap; "+
					"keep custom tokenizers non-overlapping like the jieba adapter")
		})
	})

	// ---- Scenario group 7: AE1 concurrency over the pool -------------------

	t.Run("ae1_pool_concurrency", func(t *testing.T) {
		s.runLayer2(t, stage3AreaAE1, "ae1_concurrent_writes_queries_updates_deletes", func(t *testing.T) {
			const goroutines = 8
			const iterations = 3

			var (
				rowidCounter atomic.Int64
				ops          atomic.Int64
				failures     atomic.Int64
			)
			rowidCounter.Store(600000)

			// Every operation takes whatever connection the pool hands out:
			// writes through harness.WriteTx (its own pinned connection per
			// transaction), reads through the pool. Assertions are per-goroutine
			// rowids, so concurrent writers never interfere. Worker goroutines
			// may only use t.Errorf, never t.Fatalf.
			runGoroutine := func(g int) {
				for range iterations {
					rowid := rowidCounter.Add(1)
					textA := stage3AE1TextA(g)
					textB := stage3AE1TextB(g)
					digitQuery := fmt.Sprintf("文档%d", g)

					// 1. write: index the goroutine's first document.
					ops.Add(1)
					if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
						_, err := q.ExecContext(ctx,
							"INSERT INTO "+harness.FTSTable+"(rowid, value) VALUES (?, ?)", rowid, textA)
						return err
					}); err != nil {
						if stage3IsTokenizerErr(err) {
							s.classify(stage3AttributionRegistration)
						}
						t.Errorf("goroutine %d: insert: %v", g, err)
						return
					}

					// 2. read back on pool connections: term, adjacency phrase,
					// and the goroutine-private digit phrase (multi-token bareword
					// -> implicit phrase 文档+N, unique among live rows).
					ok := stage3AE1RowHits(t, db, "苹果", rowid)
					ok = stage3AE1RowHits(t, db, `"写入 苹果"`, rowid) && ok
					ok = stage3AE1OnlyRow(t, db, digitQuery, rowid) && ok
					ops.Add(3)
					if !ok {
						failures.Add(1)
					}

					// 3. write: update — the same explicit DELETE + INSERT shape
					// harness.UpdateSearchRow uses for the FTS document.
					ops.Add(1)
					if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
						if _, err := q.ExecContext(ctx, "DELETE FROM "+harness.FTSTable+" WHERE rowid = ?", rowid); err != nil {
							return err
						}
						_, err := q.ExecContext(ctx,
							"INSERT INTO "+harness.FTSTable+"(rowid, value) VALUES (?, ?)", rowid, textB)
						return err
					}); err != nil {
						if stage3IsTokenizerErr(err) {
							s.classify(stage3AttributionRegistration)
						}
						t.Errorf("goroutine %d: update: %v", g, err)
						return
					}

					// 4. read: old term cleared for this row, new term and its
					// phrase live.
					ok = !stage3AE1RowHits(t, db, "苹果", rowid)
					ok = stage3AE1RowHits(t, db, "香蕉", rowid) && ok
					ok = stage3AE1RowHits(t, db, `"更新 香蕉"`, rowid) && ok
					ok = stage3AE1OnlyRow(t, db, digitQuery, rowid) && ok
					ops.Add(4)
					if !ok {
						failures.Add(1)
					}

					// 5. write: delete the row.
					ops.Add(1)
					if err := harness.WriteTx(ctx, db.SQL(), func(q harness.DBTX) error {
						_, err := q.ExecContext(ctx, "DELETE FROM "+harness.FTSTable+" WHERE rowid = ?", rowid)
						return err
					}); err != nil {
						if stage3IsTokenizerErr(err) {
							s.classify(stage3AttributionRegistration)
						}
						t.Errorf("goroutine %d: delete: %v", g, err)
						return
					}

					// 6. read: everything about the row is gone.
					ok = !stage3AE1RowHits(t, db, "香蕉", rowid)
					ok = !stage3AE1RowHits(t, db, digitQuery, rowid) && ok
					ops.Add(2)
					if !ok {
						failures.Add(1)
					}
				}
			}

			var wg sync.WaitGroup
			for g := 1; g <= goroutines; g++ {
				wg.Add(1)
				go func(g int) {
					defer wg.Done()
					runGoroutine(g)
				}(g)
			}
			wg.Wait()

			// The explicit 4-pinned-connection cycle from the per-connection
			// probe, run at the end of the concurrent phase: the pool must still
			// hand out connections whose tokenizer registration works after the
			// churn.
			conns := make([]*sql.Conn, 4)
			for i := range conns {
				c, err := db.Conn(ctx)
				if err != nil {
					t.Fatalf("pin connection %d: %v", i, err)
				}
				conns[i] = c
				// Released even after a Fatalf, so an aborted cycle never
				// leaves every pool slot pinned.
				t.Cleanup(func() { _ = c.Close() })
			}
			for i, c := range conns {
				rowid := int64(850001 + i)
				text := stage3PerConnText(i)
				if _, err := c.ExecContext(ctx,
					"INSERT INTO "+harness.FTSTable+"(rowid, value) VALUES (?, ?)", rowid, text); err != nil {
					if stage3IsTokenizerErr(err) {
						s.classify(stage3AttributionRegistration)
					}
					t.Fatalf("pinned cycle connection %d: insert: %v", i, err)
				}
				var hits int
				if err := c.QueryRowContext(ctx,
					"SELECT count(*) FROM "+harness.FTSTable+" WHERE "+harness.FTSTable+" MATCH ?",
					"探针").Scan(&hits); err != nil {
					if stage3IsTokenizerErr(err) {
						s.classify(stage3AttributionRegistration)
					}
					t.Fatalf("pinned cycle connection %d: MATCH: %v", i, err)
				}
				if hits != 1 {
					t.Errorf("pinned cycle connection %d: hits = %d, want 1", i, hits)
				}
				if _, err := c.ExecContext(ctx, "DELETE FROM "+harness.FTSTable+" WHERE rowid = ?", rowid); err != nil {
					t.Fatalf("pinned cycle connection %d: delete: %v", i, err)
				}
				ops.Add(3)
			}
			for _, c := range conns {
				_ = c.Close()
			}
			if failed := failures.Load(); failed != 0 {
				t.Errorf("%d goroutine assertion groups failed", failed)
			}
			// Every goroutine deleted its row: only the nine remaining corpus
			// documents stay.
			if got := stage3FTSCount(t, s, ctx, db); got != len(stage3Corpus)-1 {
				t.Errorf("chunk_fts holds %d rows after AE1, want %d (corpus minus the deleted document)", got, len(stage3Corpus)-1)
			}
			harness.Emit(t, report.Stage3, "concurrent_operations", ops.Load())
			harness.Emit(t, report.Stage3, "ae1_goroutines", goroutines)
			harness.Emit(t, report.Stage3, "ae1_iterations", iterations)
		})
	})

	// ---- Stage 3 metrics (emitted exactly once) -----------------------------

	tokenizerStatus, poolStatus := report.StatusPass, report.StatusPass
	s.mu.Lock()
	if s.tokenizerLayerFailed {
		tokenizerStatus = report.StatusFail
	}
	if s.poolLayerFailed {
		poolStatus = report.StatusFail
	}
	attribution := s.attribution
	total, passed := s.total, s.passed
	s.mu.Unlock()

	// pass is unreachable by construction: the green run still carries the
	// COLOCATED boundary (the flag can never be passed) and the segmentation
	// asymmetry demonstrated above, both material constraints for callers —
	// hence limited, with the constraints named in the note metrics. A failed
	// case degrades the run to fail.
	status := report.StatusLimited
	if tokenizerStatus == report.StatusFail || poolStatus == report.StatusFail {
		status = report.StatusFail
	}

	harness.EmitValue(t, report.Stage3, report.MMode, harness.Mode())
	harness.EmitValue(t, report.Stage3, report.S3TokenizerLayerStatus, tokenizerStatus)
	harness.EmitValue(t, report.Stage3, report.S3PoolLayerStatus, poolStatus)
	harness.EmitValue(t, report.Stage3, report.S3FaultAttribution, attribution)
	harness.EmitValue(t, report.Stage3, report.S3TokenizerName, harness.TokenizerName)
	harness.EmitValue(t, report.Stage3, report.S3SegmenterDict, harness.DictEmbedded)
	harness.Emit(t, report.Stage3, report.S3PoolConnections, db.Opts.MaxOpenConns)
	harness.Emit(t, report.Stage3, report.S3DocsIndexed, len(textByID))
	harness.EmitValue(t, report.Stage3, report.S3TermQueryStatus, s.areaStatus(stage3AreaTerm))
	harness.EmitValue(t, report.Stage3, report.S3PhraseQueryStatus, s.areaStatus(stage3AreaPhrase))
	harness.EmitValue(t, report.Stage3, report.S3BM25Status, s.areaStatus(stage3AreaBM25))
	harness.EmitValue(t, report.Stage3, report.S3SnippetStatus, s.areaStatus(stage3AreaSnippet))
	harness.EmitValue(t, report.Stage3, report.S3UpdateSyncStatus, s.areaStatus(stage3AreaUpdate))
	harness.EmitValue(t, report.Stage3, report.S3DeleteSyncStatus, s.areaStatus(stage3AreaDelete))
	harness.EmitValue(t, report.Stage3, report.S3NegativeControl, s.areaStatus(stage3AreaNegative))
	harness.EmitValue(t, report.Stage3, report.S3ColocatedSupported, strconv.FormatBool(colocatedSupported))
	if bm25Measured {
		harness.EmitValue(t, report.Stage3, "bm25_top_rank",
			strconv.FormatFloat(bm25TopRank, 'f', -1, 64))
	}
	harness.EmitValue(t, report.Stage3, "segmentation_note",
		"jieba document cut and query cut must agree: 中文全文 (中文+全文) misses documents carrying 全文检索 as one token; "+
			`the plan's example phrase "知识图谱 实体关系" misses because adjacency breaks at 图谱->实体 (all four tokens exist in s3-02); `+
			"multi-token barewords are implicit phrases (知识图谱 excludes documents holding 知识/图谱 non-adjacently); "+
			"these are segmentation-layer outcomes — the queries ran without error, so they are not registration failures")
	harness.EmitValue(t, report.Stage3, "bm25_note",
		"bm25 is strictly negative only while matched documents are the minority; "+
			"a term in half the documents clamps to ~-1e-6 (FTS5 replaces non-positive idf with 1e-6); "+
			"document length is measured in tokens, so equal token counts tie exactly")
	harness.Emit(t, report.Stage3, "cases_total", total)
	harness.Emit(t, report.Stage3, "cases_passed", passed)
	harness.EmitValue(t, report.Stage3, report.MStatus, status)
}
