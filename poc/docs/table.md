# 表设计：CreateSchema 与 InsertNode / InsertEdge

> 依据 `poc/internal/harness/db.go`（`CreateSchema`、`Options`）和 `poc/internal/harness/fixture.go`（`InsertNode`、`InsertEdge`）。整体架构见 [design.md](design.md)。
>
> 文中的数据库行为——错误码、约束结果、实际建出的索引、编译后的 SQL——都是在套件的默认配置下实测得到的，原始记录在第 10 节。

## 1. 概览

`CreateSchema` 在一个 SQLite 文件里建五张表：图的两张普通行表 `nodes`、`edges`，以及检索侧的 `search_mapping`（普通行表）、`chunk_fts`（FTS5 虚拟表）、`chunk_vectors`（vec0 虚拟表）。`InsertNode` 与 `InsertEdge` 负责向图的两张表写行。

```
nodes(id) <── edges.from_id, edges.to_id       外键，ON DELETE RESTRICT
nodes(id) <── search_mapping.node_id           外键 + UNIQUE

search_mapping.search_id  =  chunk_fts.rowid  =  chunk_vectors.rowid
```

| 表 | 类型 | 作用 | 约束 | 索引 |
| --- | --- | --- | --- | --- |
| `nodes` | 行表 | 节点：标签与 JSON 属性，可带提升列 | `id` 主键 | 主键的自动唯一索引；`idx_nodes_kind` |
| `edges` | 行表 | 有向边 | 两个外键；没有主键 | `idx_edges_from_kind_to`、`idx_edges_to_kind_from` |
| `search_mapping` | 行表 | `search_id` 与节点 ID 的映射 | `search_id` 主键；`node_id` 唯一且是外键 | `node_id` 的自动唯一索引（主键本身就是 rowid，不另建索引） |
| `chunk_fts` | FTS5 虚拟表 | 全文索引 | — | FTS5 内部的倒排索引 |
| `chunk_vectors` | vec0 虚拟表 | 向量索引（余弦距离） | — | vec0 内部；KNN 是分块扫描，不是 ANN 索引 |

## 2. CreateSchema

```go
func CreateSchema(ctx context.Context, db DBTX, o Options) error
```

- `OpenPath` 每次打开数据库（包括重开）都会调用它；所有语句都带 `IF NOT EXISTS`，所以是幂等的。
- 随 `Options` 变化的有三处：提升列（`Promoted`）、向量维度（`VectorDim`）、`chunk_size`（`VectorChunkSize`）。
- 语句逐条执行，失败时返回 `harness: <语句首行>: <驱动错误>`。
- 调用之前 `OpenPath` 已执行 `Init()` 注册分词器，因为建 `chunk_fts` 时必须能解析 `tokenize='jieba'`。

以 `Promoted = [{Prop: "tier", Decl: "TEXT"}]` 为例，建出的结构如下：

```sql
CREATE TABLE IF NOT EXISTS nodes (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL,
    tier       TEXT                                -- 提升列，按 Options.Promoted 追加
);
CREATE TABLE IF NOT EXISTS edges (
    from_id    TEXT NOT NULL REFERENCES nodes(id) ON DELETE RESTRICT,
    to_id      TEXT NOT NULL REFERENCES nodes(id) ON DELETE RESTRICT,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_edges_from_kind_to ON edges(from_id, kind, to_id);
CREATE INDEX IF NOT EXISTS idx_edges_to_kind_from ON edges(to_id, kind, from_id);
CREATE INDEX IF NOT EXISTS idx_nodes_kind ON nodes(kind, tier);   -- 没有提升列时只有 (kind)

CREATE TABLE IF NOT EXISTS search_mapping (
    search_id INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id   TEXT NOT NULL UNIQUE REFERENCES nodes(id) ON DELETE RESTRICT
);
CREATE VIRTUAL TABLE IF NOT EXISTS chunk_fts     USING fts5(value, tokenize='jieba');
CREATE VIRTUAL TABLE IF NOT EXISTS chunk_vectors USING vec0(embedding float[1024] distance=cosine, chunk_size=4096);
```

### 2.1 与 cypher-sql-go 的对应关系

cypher-sql-go 是只读编译器，它生成的 SQL 直接使用固定的表名和列名。`CreateSchema` 的命名与它的 `DefaultSchemaConfig()` 逐项一致，这是“编译出的 SQL 能直接执行”的前提：

| `SchemaConfig` 字段 | 默认值 | 含义 |
| --- | --- | --- |
| `NodesTable` / `NodeIDCol` | `nodes` / `id` | 节点表 / 节点 ID |
| `NodeKindCol` / `NodePropsCol` | `kind` / `properties` | 标签 / JSON 属性文档 |
| `EdgesTable` / `EdgeFromCol` / `EdgeToCol` | `edges` / `from_id` / `to_id` | 边表 / 起点 / 终点 |
| `EdgeKindCol` / `EdgePropsCol` | `kind` / `properties` | 关系类型 / JSON 属性文档 |
| `NodePromotedProps` | 空 | `Options.Schema()` 按 `Options.Promoted` 填充，属性名映射到同名的物理列 |

下面是一条从 Document 经 Chunk 到 Topic 的两跳查询实际编译出的 SQL：

```sql
SELECT d.id AS "d.id", c.id AS "c.id", t.id AS "t.id"
FROM nodes d
JOIN edges _r1 ON _r1.from_id = d.id AND _r1.kind = 'HAS_CHUNK'
JOIN nodes c   ON c.id = _r1.to_id AND c.kind = 'Chunk'
JOIN edges _r2 ON _r2.from_id = c.id AND _r2.kind = 'ABOUT'
JOIN nodes t   ON t.id = _r2.to_id AND t.kind = 'Topic'
WHERE d.kind = 'Document' AND (d.id = @doc_id)
```

这段 SQL 决定了 `nodes` 和 `edges` 的索引设计：

- 标签编译成 `kind = '标签'` 的等值条件，所以 `idx_nodes_kind` 的第一列是 `kind`。
- 每一段关系都与 `edges` 做一次 JOIN，条件是 `from_id = 上游节点.id AND kind = '关系类型'`，再用 `to_id` 去连下一个 `nodes`。这正好对应覆盖索引 `(from_id, kind, to_id)`：整条边从索引里就能取到，不用回表。反方向遍历对应 `(to_id, kind, from_id)`——阶段 5 的回表查询从 Chunk 反查 Document，执行计划里用的就是 `idx_edges_to_kind_from (to_id=? AND kind=?)`。
- 节点 ID 的等值条件走主键索引。

属性的读取方式取决于是否提升（实测的编译结果）：

```sql
-- 未提升的属性
json_extract(t.properties, '$.name') = @name

-- tier 已提升，且用 Options.Schema() 编译
c.tier = 'gold'
```

## 3. nodes 表

| 列 | 类型 | 约束 | 说明 |
| --- | --- | --- | --- |
| `id` | TEXT | PRIMARY KEY | 节点 ID，字符串，例如 `doc:kg`、`chunk:kg-1`、`topic:kg` |
| `kind` | TEXT | NOT NULL | 节点标签。一个节点只有一个标签，不等价于 Neo4j 的多标签节点 |
| `properties` | TEXT | NOT NULL | JSON 文档，全部属性都在这里；没有属性时是 `{}` |
| 提升列 | 由 `PromotedCol.Decl` 决定 | 可空 | 某个属性的真实列，与 JSON 里的同名属性双写；节点没有这个属性时为 NULL |

- `nodes` 是普通的 rowid 表，不是 `WITHOUT ROWID`：`id` 的主键约束体现为自动唯一索引 `sqlite_autoindex_nodes_1`，表另有一个隐式 rowid。
- 重复的 `id` 会被拒绝：`UNIQUE constraint failed: nodes.id (1555)`。

### 3.1 提升列

未提升的属性只能经 `json_extract` 从 JSON 文档里读，过滤时要扫描该标签下的全部节点。把高频过滤的属性声明为提升列后，它有了真实的带索引的列：

- **声明**：`Options.Promoted = []PromotedCol{{Prop: "tier", Decl: "TEXT"}}`。`Prop` 是 Cypher 属性名，同时也是物理列名；`Decl` 是列的类型声明。
- **写入**：`InsertNode` 把属性同时写进 JSON 文档和提升列（见第 6 节）。
- **索引**：`idx_nodes_kind(kind, 提升列…)`，一个复合索引覆盖全部提升列，按声明顺序排列。
- **读取**：编译时传入 `Options.Schema()`（它填充 `NodePromotedProps`），编译器才会直接引用列；用默认配置编译仍然读 JSON。
- **效果**（阶段 7 实测，8,000 个块、3% 选择率）：`json_extract` 是 `SCAN c`，P50 3.293 ms；提升列是 `SEARCH c USING INDEX idx_nodes_kind (kind=? AND tier=?)`，P50 0.102 ms，快 32.4 倍。
- **校验**：`Prop` 会被拼进每一条 INSERT 的列名，所以 `Open` 时用 cypher-sql-go 的 `IsSafeIdentifier` 校验它（只允许字母、数字、下划线，且不以数字开头）。`Decl` 只检查非空，然后原样写进 DDL。
- **范围**：只有节点有提升列。cypher-sql-go 也支持边属性提升（`EdgePromotedProps`），但 harness 没有暴露。

## 4. edges 表

| 列 | 类型 | 约束 | 说明 |
| --- | --- | --- | --- |
| `from_id` | TEXT | NOT NULL；外键指向 `nodes(id)`，`ON DELETE RESTRICT` | 起点节点 ID |
| `to_id` | TEXT | 同上 | 终点节点 ID |
| `kind` | TEXT | NOT NULL | 关系类型，例如 `HAS_CHUNK`、`ABOUT`、`RELATED_TO` |
| `properties` | TEXT | NOT NULL | JSON 文档；没有属性时是 `{}` |

设计要点：

- **没有主键，也没有唯一约束。** 平行边和自环都是合法数据（实测三条完全相同的 `a-[R]->a` 全部插入成功）。这是有意的：Cypher 的路径匹配保留行的多重性（菱形的中间节点要返回两行），套件需要能验证这一点。
- **方向是显式存储的。** 正向遍历按 `from_id` 查，反向和无向遍历要按 `to_id` 反查，所以两个方向各有一个覆盖索引。
- **外键在两个方向上都生效。** 端点不存在时插入失败：`FOREIGN KEY constraint failed (787)`；删除仍被边引用的节点也失败：`FOREIGN KEY constraint failed (1811)`。前提是每个连接都开启了外键检查——`OpenPath` 通过 DSN 对每个物理连接设置 `foreign_keys=ON`。

## 5. 检索侧的三张表

这三张表不由 `InsertNode` / `InsertEdge` 写入，这里只说明它们与图表的关系。

| 表 | 设计要点 | 写入函数 |
| --- | --- | --- |
| `search_mapping` | `search_id` 是自增主键；`node_id` 唯一，所以一个节点最多有一个检索行；`node_id` 外键指向 `nodes(id)` | `InsertSearchRow`、`DeleteSearchRow` |
| `chunk_fts` | `fts5(value, tokenize='jieba')`；rowid 就是 `search_id` | 插入 `(rowid, value)`；更新是显式的 DELETE + INSERT |
| `chunk_vectors` | `vec0(embedding float[1024] distance=cosine, chunk_size=4096)`；rowid 就是 `search_id` | 插入 `(rowid, embedding) VALUES (?, vec_f32(?))` |

`InsertSearchRow(ctx, q, nodeID, text, vec)` 在 `q` 所在的事务内依次写入映射行（取得自增的 `search_id`）、FTS 行和向量行，后两者的 rowid 都用这个 `search_id`。

## 6. InsertNode

```go
func InsertNode(ctx context.Context, q DBTX, o Options, n Node) error
```

生成的 SQL 有两种形态：

```sql
-- 没有 Promoted
INSERT INTO nodes (id, kind, properties) VALUES (?, ?, ?)

-- Promoted = [{tier TEXT}]
INSERT INTO nodes (id, kind, properties, tier) VALUES (?, ?, ?, ?)
```

执行步骤：

1. `Props` 为 nil 时当作空映射。
2. 用 `json.Marshal` 把整个属性映射序列化成 `properties`。键按字典序排列（实测 `{"n":1,"tier":"gold"}`）；遇到无法序列化的值时返回 `node <id>: marshal properties: …`。
3. 列清单从 `id, kind, properties` 开始，按 `o.Promoted` 的声明顺序追加每个提升列。
4. 所有值都作为绑定参数：`n.ID`、`n.Kind`、JSON 文本，然后是各提升列的值。提升列的值取 `Props[p.Prop]`，节点没有这个属性时绑定 NULL。
5. 用 `harness.Placeholders(len(cols))` 生成占位符并执行；失败时把驱动错误包成 `node <id>: …`。

设计要点：

- **值与标识符分离。** 所有值都走绑定参数；拼进 SQL 文本的只有表名常量和提升列名，而提升列名在打开数据库时已经校验过。
- **事务边界由调用方决定。** `q` 是 `DBTX`，连接池、钉住的连接、事务都满足这个接口，同一个函数可以在任何一种上面执行。
- **纯 INSERT，不做 upsert。** 重复的 ID 直接失败，由调用方决定怎么处理。
- **双写只发生在插入时。** 之后的更新不会同步提升列，见第 9 节。

## 7. InsertEdge

```go
func InsertEdge(ctx context.Context, q DBTX, e Edge) error
```

```sql
INSERT INTO edges (from_id, to_id, kind, properties) VALUES (?, ?, ?, ?)
```

执行步骤：

1. `Props` 为 nil 时当作空映射。
2. 序列化成 `properties`；失败时返回 `edge <from>-[<kind>]-><to>: marshal properties: …`。
3. 绑定四个值并执行；失败时把驱动错误包成 `edge <from>-[<kind>]-><to>: …`。

设计要点：

- **不需要 `Options`**，因为边没有提升列。
- **端点必须已经存在**（在同一事务的可见范围内），否则外键报错（787）。因此调用方要先写完全部节点，再写边。
- **不检查重复**，平行边是合法数据。

## 8. 两者的配合：写入顺序与事务

`LoadFixture` 把基准图写进一个全新的库，顺序和事务如下：

```
WriteTx：一条 BEGIN IMMEDIATE，跑在一个钉住的连接上
  1. 全部节点      InsertNode
  2. 全部边        InsertEdge
  3. 全部检索行    InsertSearchRow（映射 + FTS + 向量）
COMMIT；任何一步出错则 ROLLBACK
```

先节点后边是外键的要求；放在一条事务里是为了不留下一半的基准图。

`store.CreateChunk` 在调用方的 `*sql.Tx` 里复用这两个函数：先用 `InsertNode` 写块节点，再对 `in.DocumentID` 和 `in.Topics` 里的每个主题各调用一次 `InsertEdge`，然后写入检索行。每一步之前都有一个故障注入钩子，供阶段 6 使用。除此之外，各阶段测试都用这两个函数搭建自己的小图。

## 9. 注意事项

1. **更新不会同步提升列。** `InsertNode` 会双写，但 `store.UpdateChunk` 只执行 `UPDATE nodes SET properties = ? WHERE id = ?`。如果被更新的属性恰好是提升列，JSON 文档里是新值，列里还是插入时的旧值，用 `NodePromotedProps` 编译的查询会读到旧值。套件里提升列 `tier` 从不更新，所以没有触发这个问题；需要更新提升属性时必须同时更新该列。
2. **JSON 与提升列之间没有数据库级的一致性保证。** 没有触发器或 CHECK 约束，一致性完全依靠写入代码。
3. **删除顺序由 RESTRICT 决定。** 必须按“索引行 → `search_mapping` → 边 → 节点”的顺序删，反过来会被数据库拒绝（1811）。`store.DeleteChunk` 就是按这个顺序执行的。
4. **重开时不校验既有结构。** 所有语句都是 `IF NOT EXISTS`：用不同的 `VectorDim`、`chunk_size` 或提升列去重开一个已有的库，已有的表保持原样，既不报错也不迁移。
5. **`chunk_fts` 依赖分词器先注册。** 表定义里写着 `tokenize='jieba'`；阶段 3 的负向对照表明，未注册的分词器名会报 `no such tokenizer`。所以 `OpenPath` 先调用 `Init()`，并让之后每个新连接都注册这个分词器。
6. **与 [poc.md](poc.md) 里提议的 DDL 的差异。** 外键加了 `ON DELETE RESTRICT`；边上的三个单列索引换成两个复合覆盖索引；`idx_nodes_kind` 带上了提升列；`search_mapping.search_id` 用了 `AUTOINCREMENT`。

相关测试：`TestLoadFixture_WritesConsistentStores` 与 `TestSchema_RestrictsDeletesAndKeepsSearchIDsMonotonic`（`internal/harness/harness_test.go`）覆盖写入与删除约束；阶段 1、2 验证编译出的 SQL 能在这些表上执行并返回正确结果；阶段 6 验证约束冲突时的事务回滚。

## 10. 实测记录

用 `Promoted = [{tier TEXT}]` 打开一个新库，结果如下：

| 操作 | 结果 |
| --- | --- |
| `PRAGMA table_info(nodes)` | `id TEXT pk`、`kind TEXT notnull`、`properties TEXT notnull`、`tier TEXT`（可空） |
| 实际建出的索引 | `nodes`：`sqlite_autoindex_nodes_1`、`idx_nodes_kind(kind, tier)`；`edges`：`idx_edges_from_kind_to`、`idx_edges_to_kind_from`；`search_mapping`：`sqlite_autoindex_search_mapping_1` |
| 插入节点 `{tier: "gold", n: 1}` | `properties = {"n":1,"tier":"gold"}`，`tier = gold` |
| 插入没有 `tier` 的节点 | `properties = {}`，`tier = NULL` |
| 重复插入同一个节点 ID | 失败：`node a: constraint failed: UNIQUE constraint failed: nodes.id (1555)` |
| 插入端点不存在的边 | 失败：`edge a-[R]->zzz: constraint failed: FOREIGN KEY constraint failed (787)` |
| 插入自环、三条相同的平行边 | 全部成功 |
| 删除仍被边引用的节点 | 失败：`constraint failed: FOREIGN KEY constraint failed (1811)` |
| 插入带属性的边 | `properties = {"w":0.5}`；没有属性时是 `{}` |
