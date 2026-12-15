// Package harness is the shared foundation of the PoC validation stages: a
// zero-CGO WAL database with the five-store schema, the pool-wide Chinese FTS5
// tokenizer, the Document -> Chunk -> Topic fixture, and the structured metric
// emitters that feed the validation report.
//
// All commands run from poc/ with GOWORK=off so the module stays outside the
// repository's root go.work.
package harness

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/go-ego/gse"
	cyphersql "github.com/vmikhailov/cypher-sql-go"
	sqlite "gosqlite.org"
	_ "gosqlite.org/vec" // blank import: registers sqlite-vec on every new connection
)

// Driver and tokenizer names, and the embedded gse dictionary Init loads.
const (
	DriverName    = "sqlite"
	TokenizerName = "jieba"
	DictEmbedded  = "zh_s"
)

// The five stores share one SQLite file (KTD-5).
const (
	NodesTable         = "nodes"
	EdgesTable         = "edges"
	SearchMappingTable = "search_mapping"
	FTSTable           = "chunk_fts"
	FTSColumn          = "value"
	VectorsTable       = "chunk_vectors"
	VectorColumn       = "embedding"
)

// Defaults for Options.
const (
	DefaultBusyTimeout     = 5 * time.Second
	DefaultCacheSizeKiB    = 65536
	DefaultMaxOpenConns    = 4
	DefaultVectorDim       = 1024
	DefaultVectorChunkSize = 4096
)

// PromotedCol declares a node property that lives in a real, indexed nodes
// column as well as in the JSON document, so cypher-sql-go can read it through
// NodePromotedProps instead of json_extract.
type PromotedCol struct {
	// Prop is the Cypher property name; the physical column uses the same name.
	Prop string
	// Decl is the SQL column type, e.g. "TEXT".
	Decl string
}

// Options tunes Open. Start from DefaultOptions and change what a stage needs.
type Options struct {
	// BusyTimeout is applied to every physical connection through the DSN.
	BusyTimeout time.Duration
	// CacheSizeKiB is PRAGMA cache_size in KiB; <= 0 leaves SQLite's default.
	CacheSizeKiB int
	// MaxOpenConns and MaxIdleConns size the pool; idle defaults to open.
	MaxOpenConns int
	MaxIdleConns int
	// TxLock selects the BEGIN mode of BeginTx on this pool: "" (deferred),
	// "immediate" or "exclusive".
	TxLock string
	// VectorDim and VectorChunkSize shape the vec0 table.
	VectorDim       int
	VectorChunkSize int
	// Promoted lists the promoted node property columns.
	Promoted []PromotedCol
	// Synchronous overrides PRAGMA synchronous; "" leaves the driver default.
	Synchronous sqlite.Synchronous
}

// DefaultOptions returns the plan's standard configuration.
func DefaultOptions() Options {
	return Options{
		BusyTimeout:     DefaultBusyTimeout,
		CacheSizeKiB:    DefaultCacheSizeKiB,
		MaxOpenConns:    DefaultMaxOpenConns,
		VectorDim:       DefaultVectorDim,
		VectorChunkSize: DefaultVectorChunkSize,
	}
}

func (o Options) withDefaults() (Options, error) {
	if o.BusyTimeout <= 0 {
		o.BusyTimeout = DefaultBusyTimeout
	}
	if o.MaxOpenConns <= 0 {
		o.MaxOpenConns = DefaultMaxOpenConns
	}
	if o.MaxIdleConns <= 0 {
		o.MaxIdleConns = o.MaxOpenConns
	}
	if o.VectorDim <= 0 {
		o.VectorDim = DefaultVectorDim
	}
	if o.VectorChunkSize <= 0 {
		o.VectorChunkSize = DefaultVectorChunkSize
	}
	if o.TxLock != "" && o.TxLock != "deferred" && o.TxLock != "immediate" && o.TxLock != "exclusive" {
		return o, fmt.Errorf("harness: TxLock %q: want deferred, immediate or exclusive", o.TxLock)
	}
	if o.VectorChunkSize%8 != 0 {
		return o, fmt.Errorf("harness: VectorChunkSize %d must be divisible by 8", o.VectorChunkSize)
	}
	for _, p := range o.Promoted {
		if !cyphersql.IsSafeIdentifier(p.Prop) {
			return o, fmt.Errorf("harness: promoted property %q is not a safe identifier", p.Prop)
		}
		if strings.TrimSpace(p.Decl) == "" {
			return o, fmt.Errorf("harness: promoted property %q needs a column type", p.Prop)
		}
	}
	return o, nil
}

// DB is a WAL file database holding the five stores. It embeds the *sql.DB
// pool directly, so every *sql.DB method is available and a handle that was
// closed answers with an error instead of dereferencing a nil pool.
type DB struct {
	*sql.DB
	Path string
	Opts Options

	sqliteDB *sqlite.DB
	// owner is the test whose Cleanup closes the database, nil for OpenPath.
	owner testing.TB
}

// Open opens a fresh database in t.TempDir(), creates the schema and closes it
// in t.Cleanup. With no arguments it uses DefaultOptions.
func Open(t testing.TB, opts ...Options) *DB {
	t.Helper()
	o := DefaultOptions()
	if len(opts) > 0 {
		o = opts[0]
	}
	return OpenAt(t, context.Background(), filepath.Join(t.TempDir(), "poc.db"), o)
}

// OpenAt is Open for a database at an explicit path: the schema is ensured,
// the handle is closed in t.Cleanup, and t owns every later Reopen of it.
func OpenAt(t testing.TB, ctx context.Context, path string, o Options) *DB {
	t.Helper()
	db, err := OpenPath(ctx, path, o)
	if err != nil {
		t.Fatalf("harness.OpenAt %s: %v", path, err)
	}
	db.owner = t
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// OpenPath opens (creating when absent) the database at path with the schema
// in place. It is the non-test entry point for reopening persisted databases.
func OpenPath(ctx context.Context, path string, o Options) (*DB, error) {
	if err := Init(); err != nil {
		return nil, err
	}
	o, err := o.withDefaults()
	if err != nil {
		return nil, err
	}
	pragmas := sqlite.Pragmas{
		JournalMode: sqlite.JournalWAL,
		BusyTimeout: o.BusyTimeout,
		ForeignKeys: true,
		Synchronous: o.Synchronous,
	}
	if o.CacheSizeKiB > 0 {
		pragmas.CacheSize = -o.CacheSizeKiB
	}
	sdb, err := sqlite.Open(sqlite.Config{
		Path:         path,
		Pragmas:      pragmas,
		MaxOpenConns: o.MaxOpenConns,
		MaxIdleConns: o.MaxIdleConns,
		TxLock:       o.TxLock,
	})
	if err != nil {
		return nil, fmt.Errorf("harness: open %s: %w", path, err)
	}
	db := &DB{DB: sdb.DB, Path: path, Opts: o, sqliteDB: sdb}
	if err := CreateSchema(ctx, db, o); err != nil {
		_ = sdb.Close()
		return nil, err
	}
	return db, nil
}

// SQL returns the *sql.DB pool.
func (d *DB) SQL() *sql.DB { return d.DB }

// Close closes the pool. It is idempotent; the handle stays safe to call on
// afterwards and reports an error.
func (d *DB) Close() error { return d.sqliteDB.Close() }

// Reopen closes d and opens the same file again, returning the new handle. The
// old handle must not be used afterwards. The reopened database is closed by
// the test that owned d (the t passed to Open), so calling Reopen from inside a
// subtest does not close the database when that subtest ends; a database from
// OpenPath has no owner and adopts the t given here.
func (d *DB) Reopen(t testing.TB) *DB {
	t.Helper()
	path, o, owner := d.Path, d.Opts, d.owner
	if err := d.Close(); err != nil {
		t.Fatalf("harness: close before reopen: %v", err)
	}
	db, err := OpenPath(context.Background(), path, o)
	if err != nil {
		t.Fatalf("harness: reopen %s: %v", path, err)
	}
	db.owner = owner
	if owner == nil {
		owner = t
	}
	owner.Cleanup(func() { _ = db.Close() })
	return db
}

// Schema returns the cypher-sql-go schema configuration matching the DDL,
// including the promoted node properties.
func (o Options) Schema() cyphersql.SchemaConfig {
	cfg := cyphersql.DefaultSchemaConfig()
	for _, p := range o.Promoted {
		if cfg.NodePromotedProps == nil {
			cfg.NodePromotedProps = map[string]string{}
		}
		cfg.NodePromotedProps[p.Prop] = p.Prop
	}
	return cfg
}

// CreateSchema creates the five stores when absent. It is idempotent, so
// reopening a database simply re-runs it.
func CreateSchema(ctx context.Context, db DBTX, o Options) error {
	o, err := o.withDefaults()
	if err != nil {
		return err
	}
	nodeCols := []string{
		"id         TEXT PRIMARY KEY",
		"kind       TEXT NOT NULL",
		"properties TEXT NOT NULL",
	}
	var nodeIdx []string
	for _, p := range o.Promoted {
		nodeCols = append(nodeCols, p.Prop+" "+p.Decl)
		nodeIdx = append(nodeIdx, p.Prop)
	}
	stmts := []string{
		"CREATE TABLE IF NOT EXISTS " + NodesTable + " (\n\t" + strings.Join(nodeCols, ",\n\t") + "\n)",
		"CREATE TABLE IF NOT EXISTS " + EdgesTable + " (\n" +
			"\tfrom_id    TEXT NOT NULL REFERENCES " + NodesTable + "(id) ON DELETE RESTRICT,\n" +
			"\tto_id      TEXT NOT NULL REFERENCES " + NodesTable + "(id) ON DELETE RESTRICT,\n" +
			"\tkind       TEXT NOT NULL,\n" +
			"\tproperties TEXT NOT NULL\n)",
		"CREATE INDEX IF NOT EXISTS idx_edges_from_kind_to ON " + EdgesTable + "(from_id, kind, to_id)",
		"CREATE INDEX IF NOT EXISTS idx_edges_to_kind_from ON " + EdgesTable + "(to_id, kind, from_id)",
		"CREATE INDEX IF NOT EXISTS idx_nodes_kind ON " + NodesTable + "(kind" + commaJoin(nodeIdx) + ")",
		"CREATE TABLE IF NOT EXISTS " + SearchMappingTable + " (\n" +
			"\tsearch_id INTEGER PRIMARY KEY AUTOINCREMENT,\n" +
			"\tnode_id   TEXT NOT NULL UNIQUE REFERENCES " + NodesTable + "(id) ON DELETE RESTRICT\n)",
		"CREATE VIRTUAL TABLE IF NOT EXISTS " + FTSTable + " USING fts5(" + FTSColumn +
			", tokenize='" + TokenizerName + "')",
		fmt.Sprintf("CREATE VIRTUAL TABLE IF NOT EXISTS %s USING vec0(%s float[%d] distance=cosine, chunk_size=%d)",
			VectorsTable, VectorColumn, o.VectorDim, o.VectorChunkSize),
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("harness: %s: %w", firstLine(s), err)
		}
	}
	return nil
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func commaJoin(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return ", " + strings.Join(items, ", ")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// Placeholders renders n comma-separated "?" bind placeholders — the IN
// list of batched lookups.
func Placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

var (
	initOnce sync.Once
	initErr  error
	seg      *gse.Segmenter
)

// Init loads the frozen gse segmenter and installs, exactly once per process,
// the hook that registers the jieba FTS5 tokenizer on every new connection. It
// is idempotent and safe for concurrent use; OpenPath calls it for you.
func Init() error {
	initOnce.Do(func() {
		var s gse.Segmenter
		if err := s.LoadDictEmbed(DictEmbedded); err != nil {
			initErr = fmt.Errorf("harness: load gse dictionary %q: %w", DictEmbedded, err)
			return
		}
		seg = &s
		sqlite.RegisterAutoHook(func(c *sqlite.Conn) error {
			return c.RegisterFTS5Tokenizer(TokenizerName, func([]string) (sqlite.FTS5Tokenizer, error) {
				return JiebaTokenizer{}, nil
			})
		})
	})
	return initErr
}

// Segmenter returns the frozen segmenter shared by every connection. It is
// read-only after Init and nil when Init has not run.
func Segmenter() *gse.Segmenter {
	return seg
}

// JiebaTokenizer adapts gse's exact, non-overlapping segmentation to gosqlite's
// FTS5Tokenizer. Tokens carry the UTF-8 byte span of their source text so
// snippet() and highlight() point at the original document.
type JiebaTokenizer struct{}

// Tokenize implements sqlite.FTS5Tokenizer.
func (JiebaTokenizer) Tokenize(text string, emit func(token string, start, end int) error) error {
	if seg == nil {
		return errors.New("harness: jieba tokenizer used before Init")
	}
	for _, t := range rawTokens(text) {
		if !IsWordToken(t.Text) {
			continue
		}
		if err := emit(t.Text, t.Start, t.End); err != nil {
			return err
		}
	}
	return nil
}

// Token is one gse segment.
type Token struct {
	Text       string
	Start, End int // byte offsets, [Start, End)
	Pos        string
}

// Segment returns every gse segment of text, punctuation and whitespace included.
func Segment(text string) []Token {
	if seg == nil {
		return nil
	}
	return rawTokens(text)
}

// Tokenize returns the tokens the FTS5 adapter emits for text: the word
// segments of Segment, in order.
func Tokenize(text string) []Token {
	var out []Token
	for _, t := range Segment(text) {
		if IsWordToken(t.Text) {
			out = append(out, t)
		}
	}
	return out
}

func rawTokens(text string) []Token {
	ss := seg.Segment([]byte(text))
	out := make([]Token, 0, len(ss))
	for _, s := range ss {
		out = append(out, Token{Text: s.Token().Text(), Start: s.Start(), End: s.End(), Pos: s.Token().Pos()})
	}
	return out
}

// IsWordToken reports whether token carries a letter or a digit. Punctuation
// and whitespace segments are the only segments it rejects.
func IsWordToken(token string) bool {
	for _, r := range token {
		if isWordRune(r) {
			return true
		}
	}
	return false
}
