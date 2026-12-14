> 评估 vmikhailov/cypher-sql-go  + gosqlite：它将 sqlite-vec、FTS5、RRF 封装成 Go API,  作为 FalkorDB 做内嵌golang的替代品

**我的判断：这两个项目组合起来，技术上是成立的，而且比单独使用 graingraph 更符合你提出的架构约束。**

不过，我会给它一个明确定位：

> `cypher-sql-go` 负责图查询语言到 SQL 的转换，`gosqlite` 负责 SQLite 存储和检索能力。它们组合起来是一个轻量级 Graph Query Runtime，而不是一个完整的 Neo4j 替代品。

我分别从功能、兼容性、数据模型和项目成熟度来评估。

## **1. 两个项目的职责非常互补**

**cypher-sql-go**

图查询层

MIT · Pure Go · OpenCypher → SQLite SQL

- Cypher Parser
- AST / Semantic Analysis
- Graph Pattern Matching
- Recursive CTE 路径遍历
- SQL Compiler

  [GitHub Repository](https://github.com/vmikhailov/cypher-sql-go?utm_source=chatgpt.com)

**gosqlite**

存储与检索层

Apache-2.0 · Pure Go · SQLite Driver

- SQLite database/sql Driver
- sqlite-vec
- FTS5
- RRF
- Custom FTS5 Tokenizer

  [GitHub Repository](https://github.com/go-again/sqlite?utm_source=chatgpt.com)

**One SQLite Database**

Nodes · Edges · FTS Index · Vector Index

两者的接口边界相当清晰：

- `cypher-sql-go` 只需要一个符合 `database/sql` 的 SQLite 数据库。
- `gosqlite` 注册了 `sqlite` 和 `sqlite3` 两个 Driver 名称。
- `gosqlite/vec`、`gosqlite/fts` 都可以在 `database/sql` 基础上工作。

所以不需要修改 Cypher 编译器，就有机会直接共用同一个 `*sql.DB`。

[image](https://www.google.com/s2/favicons?domain=https://pkg.go.dev\&sz=32)

Go Packages+2



## **2. cypher-sql-go：能力不错，但要理解它不是完整图数据库**

它采用非常简单的关系模型：

```
CREATE TABLE nodes (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
);

CREATE TABLE edges (
    from_id    TEXT NOT NULL,
    to_id      TEXT NOT NULL,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
);

CREATE INDEX idx_edges_from ON edges(from_id);
CREATE INDEX idx_edges_to ON edges(to_id);
CREATE INDEX idx_edges_kind ON edges(kind);
CREATE INDEX idx_nodes_kind ON nodes(kind);
```

属性使用 JSON 保存，通过 SQLite JSON1 访问。

例如：

```
MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk)
WHERE d.id = $doc_id
RETURN d, c
```

大致转换成：

```
SELECT ...
FROM nodes d
JOIN edges e
  ON e.from_id = d.id
JOIN nodes c
  ON c.id = e.to_id
WHERE d.kind = 'Document'
  AND e.kind = 'HAS_CHUNK'
  AND d.id = :doc_id;
```

它还支持通过 Recursive CTE 实现变长路径：

```
MATCH (a:Person)-[:KNOWS*1..3]->(b:Person)
RETURN b
```

此外，项目文档列出了：

- `OPTIONAL MATCH`
- 多种关系类型匹配
- `UNWIND`
- `UNION`
- `shortestPath`
- `EXISTS`
- Pattern Comprehension
- List Comprehension
- `any/all/none/single`
- `count/collect/sum/avg/min/max`

这些能力使它不只是一个简单的 Cypher 语法转换器。

[image](https://www.google.com/s2/favicons?domain=https://github.com\&sz=32)

GitHub+1



### **但有三个重要限制**

**第一：它是只读编译器。**

这是最关键的限制。

它明确定位为 Read-only OpenCypher-to-SQL compiler，不负责执行完整的：

```
CREATE
MERGE
SET
DELETE
REMOVE
```

因此，图数据写入需要直接通过 SQL 或 Go Repository 实现，查询才走 Cypher。

我认为这个限制对你的项目未必是问题。GraphRAG 的数据通常由 ingestion pipeline 写入，查询才是主要的交互入口。

**第二：它的 Cypher 并不等于完整 Neo4j Cypher。**

尤其是：

- 变长路径默认最大深度为 10。
- 完全没有锚点的遍历有额外限制。
- 多标签、复杂类型系统和 Neo4j 特有函数不能假定完整支持。
- `kind` 是单一标签字段，不能直接等价于 Neo4j 的多标签节点模型。

这些行为需要根据你的查询集合逐项验证。

[image](https://www.google.com/s2/favicons?domain=https://github.com\&sz=32)

GitHub+1



**第三：属性查询存在 JSON 提取成本。**

比如：

```
WHERE c.status = 'active'
```

对应的 SQL 需要访问 JSON 属性。

对于频繁过滤的字段，我建议不要全部放进 JSON，而是增加真实列或者生成列及索引。例如：

```
CREATE TABLE nodes (
    id TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    status TEXT,
    properties TEXT NOT NULL
);
```

这样可以减少 JSON 提取和全表扫描。

## **3. gosqlite：这个组合里我更看好的部分**

它不只是一个 SQLite Driver，而是把三个检索能力做成了统一的 Go API。

### **3.1 向量检索：sqlite-vec**

基本用法：

```
import (
    sqlite "gosqlite.org"
    "gosqlite.org/vec"
)

db, err := sqlite.OpenWAL("graph.db")
if err != nil {
    panic(err)
}
defer db.Close()

tbl, err := vec.Create(
    ctx,
    db,
    "chunk_vectors",
    1024,
    vec.Options{
        Metric: vec.Cosine,
    },
)
```

插入和搜索：

```
err = tbl.Insert(ctx, rowID, embedding)

matches, err := tbl.KNNSlice(
    ctx,
    queryVector,
    20,
)
```

支持：

- L2
- Cosine
- Dot
- Hamming
- Binary / JSON / Int8 / Bit 编码
- Metadata 和过滤条件
- 流式 KNN 结果

底层使用 sqlite-vec。

[image](https://www.google.com/s2/favicons?domain=https://gosqlite.com\&sz=32)

gosqlite+1



这里有一个需要注意的地方：sqlite-vec 提供的是向量 KNN 检索，不应直接将它等同于 HNSW。你需要单独测试 10 万条、1024 维向量的检索耗时和内存占用。

不过 10 万条数据规模，完全值得先做实测。

### **3.2 全文检索：FTS5**

gosqlite 的 FTS API 比直接写 FTS5 SQL 更方便。

```
import "gosqlite.org/fts"

idx, err := fts.New[int64, string](
    ctx,
    db,
    "chunk_fts",
    fts.Options{},
)

err = idx.Insert(ctx, fts.Attr[int64, string]{
    Key:   1001,
    Value: "知识图谱中的实体关系抽取",
})

matches, err := idx.SearchSlice(
    ctx,
    fts.Term("知识图谱"),
    fts.WithRanking(),
)
```

它支持：

- Porter
- Unicode61
- Trigram
- BM25
- Snippet / Highlight
- Phrase / AND / OR / NOT / NEAR
- 自定义 Go Tokenizer

[image](https://www.google.com/s2/favicons?domain=https://gosqlite.com\&sz=32)

gosqlite

中文检索有扩展空间

这一点特别值得关注：它允许注册自定义 Go FTS5 Tokenizer。

因此可以考虑把 Jieba 或其他中文分词器接进来，而不是依赖 SQLite 默认的 Unicode61 分词行为。

但要区分两个概念：

- 自定义 Tokenizer 接口存在。
- 中文分词器已经作为可用实现提供。

目前文档能够证明前者，不能直接证明后者。

另外，要测试连接池下 Tokenizer 的注册行为，确保每个实际使用的 SQLite connection 都能正常使用自定义分词器。

### **3.3 RRF：混合检索**

这部分设计我认为很合理。

gosqlite 提供：

```
import "gosqlite.org/fusion"

vecHits, _ := tbl.KNNSlice(ctx, queryVector, 50)

ftsHits, _ := idx.SearchSlice(
    ctx,
    fts.Term("知识图谱"),
    fts.WithLimit(50),
)

vecKeys := make([]int64, len(vecHits))
for i, h := range vecHits {
    vecKeys[i] = h.Rowid
}

ftsKeys := make([]int64, len(ftsHits))
for i, h := range ftsHits {
    ftsKeys[i] = h.Key
}

top, err := fusion.RRF(
    [][]int64{vecKeys, ftsKeys},
    fusion.WithLimit(20),
)
```

这里 RRF 在 Go 层完成，不需要额外的 SQLite 扩展，也不需要把两种检索结果的原始分数做归一化。

[image](https://www.google.com/s2/favicons?domain=https://gosqlite.com\&sz=32)

gosqlite



这正好适合 GraphRAG：

```
       User Query
           |
      Embedding
           |
      +----+----+
      |         |
   Vector      FTS5
   Search     Search
      |         |
      +----+----+
           |
          RRF
           |
      Top-K Chunk IDs
           |
      Cypher Graph Query
           |
    Document / Chunk / Topic
           |
         Result
```

## **4. 真正需要解决的是三个模块的数据一致性**

这是我认为整个方案最值得提前设计的地方。

建议采用下面的表结构：

```
CREATE TABLE nodes (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
);

CREATE TABLE edges (
    from_id    TEXT NOT NULL,
    to_id      TEXT NOT NULL,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
);

-- 检索 ID 与图节点 ID 的映射
CREATE TABLE search_mapping (
    search_id INTEGER PRIMARY KEY,
    node_id   TEXT NOT NULL UNIQUE
);
```

然后为 Chunk 建立两份检索索引：

```
SQLite graph.db

├── nodes
├── edges
├── search_mapping
│
├── chunk_fts
│     └── FTS5
│
└── chunk_vectors
      └── sqlite-vec
```

为什么要有 `search_mapping`？

因为向量和全文检索通常更适合使用稳定的数值 ID，而图节点可以使用字符串 ID。

只要两个检索索引都能返回同一个 `search_id`，就能通过映射找到对应的图节点。

### **写入流程**

```
Create / Update Chunk
         |
         v
    SQLite Tx
         |
    +----+----+
    |         |
  nodes    search_mapping
    |         |
    +----+----+
         |
    FTS5 / Vector
         |
       Commit
```

这里要特别验证 gosqlite 的 `fts.Index` 和 `vec.Table` 的写入 API 是否能够参与调用方提供的同一个 `sql.Tx`。

目前公开的典型 API 是基于 `*sql.DB` 的，因此不能仅凭它们使用同一个数据库文件，就认定它们的写入天然具有同一事务边界。

如果 typed API 无法加入现有事务，可以考虑：

- 在同一个事务中通过原始 SQL 操作索引表。
- 使用可靠的异步索引更新队列。
- 增加定期校验和重建机制。

对 GraphRAG 来说，索引短暂不一致可能造成召回遗漏，因此需要明确一致性策略。

## **5. 项目成熟度与风险**

这里我会比功能列表更加谨慎。

| 维度   | cypher-sql-go | gosqlite           |
| ---- | ------------- | ------------------ |
| 语言   | Go            | Go                 |
| CGO  | 不需要           | 不需要                |
| 核心定位 | Cypher → SQL  | SQLite Driver + 搜索 |
| 版本情况 | v0.x          | 持续发布               |
| 主要风险 | Cypher 覆盖范围   | Driver / 扩展成熟度     |
| 维护生态 | 较小            | 较新，但功能较完整          |

`cypher-sql-go` 当前 GitHub 页面显示 59 次提交、2 Stars、0 Forks；pkg.go.dev 展示的 v0.3.4 仍未达到稳定的 v1.0。它的性能基准主要来自项目自己的报告，不能当作独立验证结果。

[image](https://www.google.com/s2/favicons?domain=https://github.com\&sz=32)

GitHub+2



`gosqlite` 的 API 设计和文档覆盖相对完整，包含 FTS、向量、RRF、连接管理和扩展机制，但它也是一个较新的 SQLite Driver，需要进行版本锁定和真实负载测试。

[image](https://www.google.com/s2/favicons?domain=https://github.com\&sz=32)

GitHub+1



## **6. 我建议的 PoC 验证顺序**

不要一开始就实现完整 GraphRAG。先验证两个项目是否能够组成稳定的底层 Runtime。

**PoC 验证清单**

0/7

**SQLite 兼容性**

用 gosqlite 创建 nodes、edges，确认 cypher-sql-go 生成的 SQL 可以直接执行。

**Cypher 覆盖**

测试 MATCH、OPTIONAL MATCH、WITH、UNWIND、变长路径、聚合、EXISTS、Pattern Comprehension。

**FTS5 中文**

接入中文 Tokenizer，测试词语切分、短语、BM25、更新与删除。

**向量检索**

建立 10 万条 1024 维向量，测试 Recall\@10、P50/P95/P99 和内存。

**混合检索**

FTS + Vector + RRF，检查 ID 映射和结果排序。

**事务一致性**

同时更新 nodes、edges、FTS、vector，模拟进程中断和失败回滚。

**性能**

测试 1-hop、2-hop、3-hop、5-hop、过滤、混合召回和并发读取。

## **最终结论**

值得做 PoC

我认为这套组合在你的 10 万节点目标下是有实际价值的。

尤其是：

- 不需要独立图数据库服务。
- 不需要 CGO。
- SQLite 是唯一持久化文件。
- Cypher 查询可以直接转换为 SQL。
- 向量、全文和 RRF 有现成 Go API。
- 中文全文检索有自定义 Tokenizer 的扩展点。

但需要牢记：它是一个**以 SQLite 为执行底座、以 Go 为编排层的组合式图查询系统**，而不是完整的 Cypher 数据库。

如果让我确定技术路线，我会先选这两个项目做 PoC，不再引入第三个图数据库。

我建议下一步直接做一个最小可运行项目：`Go + cypher-sql-go + gosqlite`，使用 `Document → Chunk → Topic` 三类节点，完整演示图写入、Cypher 查询、中文 FTS、向量召回和 RRF 混合检索。
