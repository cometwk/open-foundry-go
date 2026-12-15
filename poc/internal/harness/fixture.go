package harness

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"strings"
)

// Node kinds and relationship types of the Document -> Chunk -> Topic fixture.
const (
	KindDocument = "Document"
	KindChunk    = "Chunk"
	KindTopic    = "Topic"

	RelHasChunk  = "HAS_CHUNK"
	RelAbout     = "ABOUT"
	RelRelatedTo = "RELATED_TO"

	PropText   = "text"
	PropTitle  = "title"
	PropName   = "name"
	PropStatus = "status"
)

// DBTX is the read/write surface shared by *sql.DB, *sql.Conn and *sql.Tx, so
// every helper below runs on a pool or inside a caller's transaction.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Node and Edge are rows of the graph tables.
type Node struct {
	ID    string
	Kind  string
	Props map[string]any
}

type Edge struct {
	From, To, Kind string
	Props          map[string]any
}

type Graph struct {
	Nodes []Node
	Edges []Edge
}

// Topic, Document and Chunk describe the fixture at the business level;
// LoadFixture turns them into graph rows plus the two search indexes.
type Topic struct {
	ID, Name string
}

type Chunk struct {
	ID     string
	Text   string
	Topics []string
	Status string
	// Vector overrides the derived HashVector of Text when non-nil.
	Vector []float32
}

type Document struct {
	ID, Title string
	Chunks    []Chunk
}

// TopicLink is a RELATED_TO edge between topics.
type TopicLink struct{ From, To string }

type FixtureData struct {
	Topics    []Topic
	Documents []Document
	Related   []TopicLink
}

// Fixture returns the canonical Document -> Chunk -> Topic graph. Its
// RELATED_TO edges contain a diamond (kg -> graphdb -> db, kg -> vec -> db)
// and a cycle (kg -> graphdb -> db -> tx -> kg) for the path tests.
func Fixture() FixtureData {
	return FixtureData{
		Topics: []Topic{
			{"topic:kg", "知识图谱"},
			{"topic:graphdb", "图数据库"},
			{"topic:vec", "向量检索"},
			{"topic:db", "数据库"},
			{"topic:tx", "事务一致性"},
		},
		Documents: []Document{
			{"doc:kg", "知识图谱入门", []Chunk{
				{"chunk:kg-1", "知识图谱用节点和边表示实体之间的关系，图数据库负责存储和查询这些关系。", []string{"topic:kg", "topic:graphdb"}, "active", nil},
				{"chunk:kg-2", "实体关系抽取是从文本中构建知识图谱的关键步骤。", []string{"topic:kg"}, "draft", nil},
			}},
			{"doc:vec", "SQLite 向量检索指南", []Chunk{
				{"chunk:vec-1", "向量检索通过嵌入模型把文本转换成向量，再用余弦相似度找最近的邻居。", []string{"topic:vec"}, "active", nil},
				{"chunk:vec-2", "SQLite 的 vec0 虚拟表支持 KNN 查询，召回率取决于向量规模和维度。", []string{"topic:vec", "topic:db"}, "active", nil},
			}},
			{"doc:tx", "数据库事务一致性", []Chunk{
				{"chunk:tx-1", "事务把多次写入合并为一个原子操作，失败时整体回滚，数据库不会留下半写状态。", []string{"topic:tx", "topic:db"}, "active", nil},
				{"chunk:tx-2", "全文索引和向量索引必须与主表共享同一个事务边界，否则回滚后会残留孤立索引。", []string{"topic:tx"}, "draft", nil},
			}},
		},
		Related: []TopicLink{
			{"topic:kg", "topic:graphdb"},
			{"topic:kg", "topic:vec"},
			{"topic:graphdb", "topic:db"},
			{"topic:vec", "topic:db"},
			{"topic:db", "topic:tx"},
			{"topic:tx", "topic:kg"},
		},
	}
}

// Graph renders the fixture's nodes and edges.
func (f FixtureData) Graph() Graph {
	var g Graph
	for _, t := range f.Topics {
		g.Nodes = append(g.Nodes, Node{ID: t.ID, Kind: KindTopic, Props: map[string]any{PropName: t.Name}})
	}
	for _, d := range f.Documents {
		g.Nodes = append(g.Nodes, Node{ID: d.ID, Kind: KindDocument, Props: map[string]any{PropTitle: d.Title}})
		for _, c := range d.Chunks {
			g.Nodes = append(g.Nodes, Node{ID: c.ID, Kind: KindChunk, Props: map[string]any{PropText: c.Text, PropStatus: c.Status}})
			g.Edges = append(g.Edges, Edge{From: d.ID, To: c.ID, Kind: RelHasChunk})
			for _, t := range c.Topics {
				g.Edges = append(g.Edges, Edge{From: c.ID, To: t, Kind: RelAbout})
			}
		}
	}
	for _, l := range f.Related {
		g.Edges = append(g.Edges, Edge{From: l.From, To: l.To, Kind: RelRelatedTo})
	}
	return g
}

// Chunks lists every chunk of the fixture in document order.
func (f FixtureData) Chunks() []Chunk {
	var out []Chunk
	for _, d := range f.Documents {
		out = append(out, d.Chunks...)
	}
	return out
}

// LoadFixture writes the whole fixture — graph tables, search_mapping, FTS5
// and vec0 — in one BEGIN IMMEDIATE transaction.
func LoadFixture(ctx context.Context, db *DB, f FixtureData) error {
	if err := Init(); err != nil {
		return err
	}
	return WriteTx(ctx, db.SQL(), func(q DBTX) error {
		g := f.Graph()
		for _, n := range g.Nodes {
			if err := InsertNode(ctx, q, db.Opts, n); err != nil {
				return err
			}
		}
		for _, e := range g.Edges {
			if err := InsertEdge(ctx, q, e); err != nil {
				return err
			}
		}
		for _, c := range f.Chunks() {
			vec := c.Vector
			if vec == nil {
				vec = HashVector(c.Text, db.Opts.VectorDim)
			}
			if _, err := InsertSearchRow(ctx, q, c.ID, c.Text, vec); err != nil {
				return fmt.Errorf("index chunk %s: %w", c.ID, err)
			}
		}
		return nil
	})
}

// WriteTx runs fn inside a BEGIN IMMEDIATE transaction on one pinned
// connection. An error from fn rolls the transaction back and is returned; fn
// must not open another transaction on db.
func WriteTx(ctx context.Context, db *sql.DB, fn func(DBTX) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}
	if err := fn(conn); err != nil {
		if _, rbErr := conn.ExecContext(ctx, "ROLLBACK"); rbErr != nil {
			return errors.Join(err, rbErr)
		}
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// InsertNode writes one nodes row. Promoted properties are copied into their
// physical columns; absent ones are stored as NULL.
func InsertNode(ctx context.Context, q DBTX, o Options, n Node) error {
	props := n.Props
	if props == nil {
		props = map[string]any{}
	}
	doc, err := json.Marshal(props)
	if err != nil {
		return fmt.Errorf("node %s: marshal properties: %w", n.ID, err)
	}
	cols := []string{"id", "kind", "properties"}
	args := []any{n.ID, n.Kind, string(doc)}
	for _, p := range o.Promoted {
		v, ok := props[p.Prop]
		if !ok {
			v = nil
		}
		cols = append(cols, p.Prop)
		args = append(args, v)
	}
	_, err = q.ExecContext(ctx,
		"INSERT INTO "+NodesTable+" ("+strings.Join(cols, ", ")+") VALUES ("+Placeholders(len(cols))+")", args...)
	if err != nil {
		return fmt.Errorf("node %s: %w", n.ID, err)
	}
	return nil
}

// InsertEdge writes one edges row.
func InsertEdge(ctx context.Context, q DBTX, e Edge) error {
	props := e.Props
	if props == nil {
		props = map[string]any{}
	}
	doc, err := json.Marshal(props)
	if err != nil {
		return fmt.Errorf("edge %s-[%s]->%s: marshal properties: %w", e.From, e.Kind, e.To, err)
	}
	_, err = q.ExecContext(ctx, "INSERT INTO "+EdgesTable+" (from_id, to_id, kind, properties) VALUES (?, ?, ?, ?)",
		e.From, e.To, e.Kind, string(doc))
	if err != nil {
		return fmt.Errorf("edge %s-[%s]->%s: %w", e.From, e.Kind, e.To, err)
	}
	return nil
}

// Search-row statements. FTS5 updates are an explicit DELETE + INSERT and
// vec0 values travel as packed little-endian float32 through vec_f32.
const (
	insertMappingSQL = "INSERT INTO " + SearchMappingTable + "(node_id) VALUES (?)"
	insertFTSSQL     = "INSERT INTO " + FTSTable + "(rowid, " + FTSColumn + ") VALUES (?, ?)"
	deleteFTSSQL     = "DELETE FROM " + FTSTable + " WHERE rowid = ?"
	insertVectorSQL  = "INSERT INTO " + VectorsTable + "(rowid, " + VectorColumn + ") VALUES (?, vec_f32(?))"
	updateVectorSQL  = "UPDATE " + VectorsTable + " SET " + VectorColumn + " = vec_f32(?) WHERE rowid = ?"
	deleteVectorSQL  = "DELETE FROM " + VectorsTable + " WHERE rowid = ?"
	deleteMappingSQL = "DELETE FROM " + SearchMappingTable + " WHERE search_id = ?"
)

// InsertSearchRow allocates a search_id for nodeID and writes its FTS5 and
// vec0 rows with rowid = search_id, all inside q's transaction.
func InsertSearchRow(ctx context.Context, q DBTX, nodeID, text string, vec []float32) (int64, error) {
	res, err := q.ExecContext(ctx, insertMappingSQL, nodeID)
	if err != nil {
		return 0, fmt.Errorf("search_mapping %s: %w", nodeID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("search_mapping %s: last insert id: %w", nodeID, err)
	}
	if _, err := q.ExecContext(ctx, insertFTSSQL, id, text); err != nil {
		return 0, fmt.Errorf("%s row %d: %w", FTSTable, id, err)
	}
	if _, err := q.ExecContext(ctx, insertVectorSQL, id, EncodeVector(vec)); err != nil {
		return 0, fmt.Errorf("%s row %d: %w", VectorsTable, id, err)
	}
	return id, nil
}

// UpdateSearchRow replaces the FTS5 document and the vector of searchID and
// reports how many vector rows the update touched.
func UpdateSearchRow(ctx context.Context, q DBTX, searchID int64, text string, vec []float32) (vectorRows int64, err error) {
	if _, err := q.ExecContext(ctx, deleteFTSSQL, searchID); err != nil {
		return 0, fmt.Errorf("%s row %d: %w", FTSTable, searchID, err)
	}
	if _, err := q.ExecContext(ctx, insertFTSSQL, searchID, text); err != nil {
		return 0, fmt.Errorf("%s row %d: %w", FTSTable, searchID, err)
	}
	res, err := q.ExecContext(ctx, updateVectorSQL, EncodeVector(vec), searchID)
	if err != nil {
		return 0, fmt.Errorf("%s row %d: %w", VectorsTable, searchID, err)
	}
	return res.RowsAffected()
}

// DeleteSearchRow removes the FTS5, vec0 and search_mapping rows of searchID.
func DeleteSearchRow(ctx context.Context, q DBTX, searchID int64) error {
	if _, err := q.ExecContext(ctx, deleteFTSSQL, searchID); err != nil {
		return fmt.Errorf("%s row %d: %w", FTSTable, searchID, err)
	}
	if _, err := q.ExecContext(ctx, deleteVectorSQL, searchID); err != nil {
		return fmt.Errorf("%s row %d: %w", VectorsTable, searchID, err)
	}
	if _, err := q.ExecContext(ctx, deleteMappingSQL, searchID); err != nil {
		return fmt.Errorf("%s row %d: %w", SearchMappingTable, searchID, err)
	}
	return nil
}

// SearchID returns the search_id mapped to nodeID.
func SearchID(ctx context.Context, q DBTX, nodeID string) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, "SELECT search_id FROM "+SearchMappingTable+" WHERE node_id = ?", nodeID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("no search_mapping row for node %s", nodeID)
	}
	return id, err
}

// FTSSearch returns the rowids (search_ids) matching the FTS5 MATCH
// expression, best BM25 rank first, at most limit of them.
func FTSSearch(ctx context.Context, q DBTX, matchExpr string, limit int) ([]int64, error) {
	rows, err := q.QueryContext(ctx, "SELECT rowid FROM "+FTSTable+" WHERE "+FTSTable+
		" MATCH ? ORDER BY bm25("+FTSTable+") LIMIT ?", matchExpr, limit)
	if err != nil {
		return nil, fmt.Errorf("%s MATCH %q: %w", FTSTable, matchExpr, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// VectorKNN returns the k nearest rowids (search_ids) of query by cosine
// distance. On the pinned sqlite-vec it also runs inside an explicit
// transaction, where it observes rows written but not yet committed by that
// same transaction (stage 4 pins this behavior).
func VectorKNN(ctx context.Context, q DBTX, query []float32, k int) ([]int64, error) {
	rows, err := q.QueryContext(ctx, "SELECT rowid FROM "+VectorsTable+" WHERE "+VectorColumn+
		" MATCH vec_f32(?) ORDER BY distance LIMIT ?", EncodeVector(query), k)
	if err != nil {
		return nil, fmt.Errorf("%s KNN: %w", VectorsTable, err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// EncodeVectorInto packs v into dst (reallocated when too small) as the
// little-endian float32 blob vec_f32() reads; a nil dst allocates. Reusing
// one buffer across a bulk load keeps 4KB-per-row garbage off the GC.
func EncodeVectorInto(dst []byte, v []float32) []byte {
	if len(dst) < 4*len(v) {
		dst = make([]byte, 4*len(v))
	}
	b := dst[:4*len(v)]
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return b
}

// EncodeVector packs v as the little-endian float32 blob vec_f32() reads.
func EncodeVector(v []float32) []byte {
	return EncodeVectorInto(nil, v)
}

// Normalize scales v to unit length in place. A zero vector becomes e0.
func Normalize(v []float32) {
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		v[0] = 1
		return
	}
	s := float32(1 / math.Sqrt(norm))
	for i := range v {
		v[i] *= s
	}
}

// HashVector derives a deterministic unit vector from the word tokens of text:
// each token adds one unit to the dimension its FNV-1a hash selects. Chunks
// that share words are close in cosine space without an embedding model.
func HashVector(text string, dim int) []float32 {
	v := make([]float32, dim)
	for _, t := range Tokenize(text) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(t.Text))
		v[h.Sum64()%uint64(dim)]++
	}
	Normalize(v)
	return v
}

// AxisVector returns the dim-dimensional unit vector along axis idx. As a
// stored row its self-distance 0 pins KNN rank 1 exactly, which write probes
// rely on; never use it as a KNN probe against hash-vector rows, whose
// neighbor order has an arbitrary tie-break.
func AxisVector(dim, idx int) []float32 {
	v := make([]float32, dim)
	v[idx] = 1
	return v
}

// NewRand returns the deterministic source the synthetic datasets share.
func NewRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed))
}

// UnitVector returns a Gaussian unit vector drawn from rnd, uniform on the
// sphere of dim dimensions.
func UnitVector(rnd *rand.Rand, dim int) []float32 {
	v := make([]float32, dim)
	for i := range v {
		v[i] = float32(rnd.NormFloat64())
	}
	Normalize(v)
	return v
}
