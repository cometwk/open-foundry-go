# SQLite Cypher + Gosqlite PoC 验证报告

本文档由 `poc/cmd/genreport` 从 `POC_FULL=1` 全量日志生成，请勿手工修改。全部数字与结论取自日志中的 `POCMETRIC|stage|name|value` 指标行；生成前已通过完整性闸门：7/7 阶段齐全且均为 `mode=full`、没有 `--- SKIP:` / `--- FAIL:`、各阶段必需指标无缺失。

- 执行计划：`poc/docs/plans/2026-12-14-001-feat-sqlite-cypher-poc-validation-plan.md`
- 验证清单：`poc/docs/poc.md` 的 7 项待验证问题
- 被测组件：cypher-sql-go v0.6.0、gosqlite.org v0.14.0（SQLite 3.53.3、sqlite-vec v0.1.9）、modernc.org/sqlite v1.54.0、gse v1.3.3；全程 `CGO_ENABLED=0`，纯 Go 构建。

## 1. 运行环境与复现命令

环境指纹由测试进程在运行时采集（`POCMETRIC|env|…`）：

| 项 | 值 |
| --- | --- |
| 操作系统 / 架构 | darwin / arm64 |
| CPU | Apple M4 Pro，14 逻辑核 |
| 内存 | 48 GB |
| Go | go1.26.4（`cgo_enabled=false`，`race_enabled=false`） |
| SQLite | 3.53.3 |
| sqlite-vec | v0.1.9 |
| gosqlite.org | v0.14.0 |
| modernc.org/sqlite | v1.54.0 |
| cypher-sql-go | v0.6.0 |
| gse | v1.3.3 |
| 运行档（`mode`） | full |

复现命令（在 `poc/` 目录下执行；`GOWORK=off` 让独立模块脱离仓库根的 `go.work`）：

```sh
GOWORK=off CGO_ENABLED=0 go test -count=1 -v ./...                                               # G1 冒烟档，7 个阶段
GOWORK=off go test -race -count=1 ./...                                                          # G2 竞态检测
GOWORK=off CGO_ENABLED=0 go test -count=1 -v -run 'TestStage<N>' .                                # G3 单阶段，N = 1..7
GOWORK=off CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db \
  go test -p 1 -count=1 -timeout 30m -v ./... | tee /tmp/poc-full.log                             # G4 全量档（本报告的数据来源）
GOWORK=off CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db \
  go test -p 1 -run '^$' -bench 'BenchmarkStage(4|7)' -benchmem -count=1 . | tee /tmp/poc-bench.log  # G5 基准
GOWORK=off CGO_ENABLED=0 go run ./cmd/genreport \
  -in /tmp/poc-full.log -bench-in /tmp/poc-bench.log -out docs/poc-validation-report.md           # G6 生成本文档
```

## 2. 验证清单总览（7/7）

七个阶段与 `poc/docs/poc.md` 的 7 项验证清单一一对应。结论取各阶段的 `status`：`pass` = 通过，`limited` = 可用但有明确限制，`fail` = 失败。

| # | 验证项 | 阶段 | 结论 | 关键数据 | 通过 / 总数 |
| --- | --- | --- | --- | --- | --- |
| 1 | SQLite 兼容性 | stage1 | 通过（`pass`） | 兼容性通过；参数绑定通过；参数种类 string,int,float,bool,list-json,null | 30 / 30 条查询 |
| 2 | Cypher 覆盖 | stage2 | 受限（`limited`） | 支持 4 / 受限 4 / 不支持 0 类 | 57 / 57 |
| 3 | FTS5 中文 | stage3 | 受限（`limited`） | 分词层通过；连接池层通过；`FTS5_TOKEN_COLOCATED` 否 | 23 / 23 |
| 4 | 向量检索 | stage4 | 通过（`pass`） | 100,000 × 1024 维；Recall@10 冷 1.0000 / 热 1.0000；热 P50 208.460 ms | — |
| 5 | 混合检索 | stage5 | 通过（`pass`） | 双路命中排第 1；ID 映射 415 / 415，精度 1.0000 | 10 / 10 |
| 6 | 事务一致性 | stage6 | 通过（`pass`） | 类型化 API 不可加入（`not_joinable`）；Path B 故障注入 13 / 13；零漂移 是 | 8 / 8 |
| 7 | 性能 | stage7 | 通过（`pass`） | 10,000 节点 / 28,000 边 / 8,000 向量；1 跳 P50 0.116 ms；提升列过滤快 32.39×；混合召回 P50 24.957 ms | 10 / 10 |

## 3. 阶段 1：SQLite 兼容性与参数绑定

结论：通过（`pass`）。在 `CGO_ENABLED=0` 的 modernc.org/sqlite 驱动上执行 cypher-sql-go 编译出的 SQL，逐类验证参数绑定，并确认编译期错误与事务可见性。

| 检查点 | 结论 / 实测 |
| --- | --- |
| SQLite 兼容性（`compat_status`） | 通过（`pass`） |
| 参数绑定（`param_binding_status`） | 通过（`pass`） |
| 通过的查询 | 30 / 30 条 |
| 已验证的参数种类（`param_kinds`） | string,int,float,bool,list-json,null |
| 事务可见性（`tx_visibility_status`） | pass: committed WriteTx data visible on a different pooled connection via compiled Cypher SQL |
| UTF-8 文本（`utf8_status`） | pass: Chinese property stored via JSON and read via json_extract round-trips losslessly |

绑定与编译边界：

- 实参互换（`param_binding_swap_note`）：swapped named values at the call site return zero rows silently; no driver or compiler error
- 数值类型（`param_kind_numeric_note`）：numeric binds compare by SQLite value across storage classes: float64(42) matched the JSON integer 42
- NULL（`param_kind_null_note`）：null bind executes without error but silently matches zero rows (SQL NULL comparison); use Cypher IS NULL to test for absent properties
- 类型不匹配（`param_kind_type_mismatch_note`）：bind value of the wrong Go type (string vs integer JSON) silently returns zero rows; SQLite storage classes never compare equal across TEXT/INTEGER
- 把切片直接绑定为列表参数（`list_bind_slice_error`）：sql: converting argument with name "ids" type: unsupported type []string, a slice of string
- 缺失命名实参（`positional_bind_error`）：missing named argument "v"
- 写子句 `CREATE`，应在编译期被拒绝（`compile_error_create`）：parse error at 1:1 (token Identifier): expected RETURN clause, got Identifier
- 写子句 `DELETE`，应在编译期被拒绝（`compile_error_delete`）：parse error at 1:17 (token Identifier): expected RETURN clause, got Identifier
- 语法错误，应在编译期被拒绝（`compile_error_syntax`）：parse error at 1:16 (token Number): expected ), got Number

## 4. 阶段 2：Cypher 8 类特性覆盖矩阵

结论：受限（`limited`）。8 类特性中 4 类支持、4 类受限、0 类不支持；用例 57 / 57 通过。每类的结论来自实际编译并执行的用例，右列是观察到的编译器行为。

| 特性 | 结论 | 实测现象 |
| --- | --- | --- |
| MATCH（多标签、无向、入边、菱形 2 跳） | 支持（`supported`） | multi-type [:A\|B], undirected -, incoming <- and diamond 2-hop compile to JOIN SQL and return exact hand-computed sets; middle nodes of a diamond keep row multiplicity (kg->db via graphdb and via vec returns 2 rows) |
| OPTIONAL MATCH | 受限（`limited`） | compiles to LEFT JOIN with the optional WHERE folded into the ON clause; no-match yields NULL-extended rows and count()=0, but a filtered OPTIONAL MATCH null-extends once per pre-filter row (doc:kg, 3 chunks, 0 archived -> 3 NULL rows), unlike Neo4j's single NULL row per outer row |
| WITH（投影、过滤、聚合） | 受限（`limited`） | single WITH aggregation + WHERE compiles to GROUP BY/HAVING and WITH project+filter+MATCH works, but filtering an aggregate alias in a second WITH stage compiles the aggregate into WHERE and SQLite rejects it: misuse of aggregate: COUNT() |
| UNWIND | 受限（`limited`） | UNWIND compiles to CROSS JOIN json_each; bare UNWIND and filters in a top-level WHERE or WITH clause work (alias.value), but the canonical UNWIND alias referenced from a MATCH WHERE or inline {id: alias} compiles to a bare alias column and fails: no such column: cid (the compiler registers unwind aliases only after MATCH clauses are processed) |
| 变长路径（可变长度关系） | 受限（`limited`） | fixed ranges, one-sided ranges, incoming, undirected and unbounded * execute with exact edge-simple path semantics and cycles terminate via the trail check; but unbounded * silently stops at depth 10, only inline {id:...} properties anchor (a match-level WHERE is ignored for anchoring), and RETURN of the path variable fails: no such column: _r1 |
| 聚合（count、collect、sum、avg、min、max） | 支持（`supported`） | count, collect, sum, avg, min, max and count(DISTINCT) return exact values; collect over an empty group returns [] JSON text; avg comes back REAL, count/sum/min/max INTEGER |
| EXISTS | 支持（`supported`） | EXISTS((a)-[:R]->(b)), bare path predicates and NOT EXISTS compile to correlated EXISTS subqueries with exact results |
| 模式推导（pattern comprehension） | 支持（`supported`） | [(a)-[:R]->(b) \| expr] compiles to a correlated json_group_array scalar subquery returning JSON text; zero matches return [] (not NULL); the caller must unmarshal the JSON text |

编译器硬限制（不属于 8 类特性，但直接决定可用性）：

| 限制 | 结论 | 实测 |
| --- | --- | --- |
| `*0..`（下界为 0 的变长路径） | 编译期拒绝（`rejected`） | 0-hop variable-length relationships (*0..) are not yet supported |
| 未锚定的变长路径 | 编译期拒绝（`rejected`） | variable-length traversal requires an anchored start or target node with property filters (e.g. {id: ...} or WHERE x.name = ...) to prevent full-graph traversal; node label alone (e.g. :Person) is not selective enough |
| `MaxPathTraversals` 截断 | 检测到静默截断（`detected`） | cap applied as (SELECT * FROM _vlN LIMIT cap) around the recursive CTE before the join; fan-out probe: 84 full paths, cap 20 -> exactly 20 rows (BFS prefix, deep rows silently dropped, no error or marker); detection requires re-running with a larger or disabled cap and comparing; a caller holding only the capped result cannot tell it apart from a complete one |

- 变长路径默认最大深度（`varlen_default_max_depth`）：10
- shortestPath 与 `RETURN p`（`shortestpath_note`）：shortestPath compiles to a min-depth recursive CTE; length(p) returns one row per minimum-depth path (diamond kg->db: two rows of length 2, no dedupe); an unreachable target returns zero rows; projecting the path object itself (RETURN p) fails at execution: no such column: _r1

## 5. 阶段 3：中文分词与 `FTS5_TOKEN_COLOCATED` 边界

结论：受限（`limited`）。验证拆成两层以便定位故障：分词层只经过 gse 适配器，连接池层经过 FTS5 与连接池。故障归属：无故障；用例 23 / 23。

| 检查点 | 结论 / 实测 |
| --- | --- |
| 分词层：gse 适配器，不经过 SQLite（`tokenizer_layer_status`） | 通过（`pass`） |
| 连接池层：FTS5 经连接池（`pool_layer_status`） | 通过（`pass`） |
| 分词器 / 词典 | jieba / zh_s |
| 连接池大小 / 探测到的物理连接 | 4 / 4 |
| 索引文档数（`docs_indexed`） | 10 |

| 能力 | 结论 |
| --- | --- |
| 词条查询 | 通过（`pass`） |
| 短语查询 | 通过（`pass`） |
| BM25 排序 | 通过（`pass`） |
| snippet | 通过（`pass`） |
| 更新后索引同步 | 通过（`pass`） |
| 删除后索引同步 | 通过（`pass`） |
| 负向对照：未注册的分词器被拒绝 | 通过（`pass`） |
| 能传入 `FTS5_TOKEN_COLOCATED`（`colocated_flag_supported`） | 否（`false`） |

**`FTS5_TOKEN_COLOCATED` 边界**：gosqlite.org 的自定义分词回调无法为 token 附加 FTS5 标志位。产生重叠片段的分词器会改变 token 位置，破坏重叠处的短语邻接；落地约束是自定义中文分词器必须保持非重叠（本 PoC 的 jieba 适配器即如此）。

分词与排序边界：

- 分词边界（`segmentation_note`）：jieba document cut and query cut must agree: 中文全文 (中文+全文) misses documents carrying 全文检索 as one token; the plan's example phrase "知识图谱 实体关系" misses because adjacency breaks at 图谱->实体 (all four tokens exist in s3-02); multi-token barewords are implicit phrases (知识图谱 excludes documents holding 知识/图谱 non-adjacently); these are segmentation-layer outcomes — the queries ran without error, so they are not registration failures
- 未命中的查询及归属（`segmentation_miss_query`）：中文全文:0_hits:attribution=segmentation
- BM25（`bm25_note`）：bm25 is strictly negative only while matched documents are the minority; a term in half the documents clamps to ~-1e-6 (FTS5 replaces non-positive idf with 1e-6); document length is measured in tokens, so equal token counts tie exactly
- 最高 BM25 得分（`bm25_top_rank`）：-0.9158974782000349
- gosqlite.org 类型化 FTS 接口打开同一库（`fts_typed_open_status`）：open_and_search_ok

负向对照与重叠 token 探针：

- 未注册分词器的报错（`negative_control_error`）：SQL logic error: no such tokenizer: stage3_nosuch (1)
- 故障归属（`negative_control_attribution`）：registration
- 重叠 token 探针（`colocated_probe_detail`）：overlap table (compound + sub-words emitted sequentially, flags forced to 0): term queries all hit; phrase "知识 图谱" still matches row 1 (sub-words adjacent at positions 0,1); phrase "图谱 应用" misses row 1 and hits only row 2 (the whole-word token at position 2 breaks adjacency; the same text matches the jieba table); phrase "知识图谱 应用" matches because the query is tokenized by the same overlap tokenizer; emission 知识[0,6) 图谱[6,12) 知识图谱[0,12) 应用[12,18) — overlapping spans, no flag parameter to mark them colocated
- 结论（`colocated_note`）：gosqlite.org v0.14.0 cannot pass FTS5_TOKEN_COLOCATED (no flags in the Go emit callback; trampoline hardcodes xToken flags to 0), so tokenizers that emit overlapping spans shift FTS5 positions and break phrase adjacency across the overlap; keep custom tokenizers non-overlapping like the jieba adapter

连接池并发（写、查、改、删混合）：300 次操作，8 个 goroutine 各 3 轮。

## 6. 阶段 4：100,000 × 1024 维向量 KNN：冷/热 Recall@10、延迟与三阶段内存

结论：通过（`pass`）。向量由固定种子生成的聚簇语料加噪声构成，真值由暴力计算得出，再与 vec0 的 KNN 结果比对。冷态是重开数据库后的首批查询，热态是预热之后的查询。

### 6.1 数据集与写入

| 项 | 值 |
| --- | --- |
| 向量总数 / 维度 | 100,000 / 1024 |
| 查询数（`query_count`） | 100 |
| 随机种子（`seed`） | 20261214 |
| 语料 | 64 个簇，噪声 0.35 |
| 分块大小（`chunk_size`） | 4096 |
| `cache_size_kib` / `synchronous` | 65536 / NORMAL |
| 真值计算耗时 | 0.943 s（14 个 worker） |
| 写入耗时 | 17.303 s，50 个批次，10 次 checkpoint |
| 写入速率（`write_rate_per_sec`） | 5,779.4 条/秒 |
| 库大小（`db_size_mb`） | 402.6 MB |
| 落库位置（`persisted_db`） | /tmp/poc-vec-100k.db（`db_path_tier=persisted`） |
| 丢弃的预热样本（`warmup_discarded`） | 5 |

### 6.2 Recall@10 与延迟

| 指标 | 冷态（重开后的首批查询） | 热态（预热后） |
| --- | --- | --- |
| Recall@10 | 1.0000 | 1.0000 |
| P50（ms） | 215.007 | 208.460 |
| P95（ms） | 215.691 | 212.362 |
| P99（ms） | 215.691 | 214.080 |
| 样本数 | 3 | 92 |

### 6.3 三阶段内存

Go 堆分配取自 `runtime.MemStats`，RSS 取自进程占用；检查点依次是构建峰值、释放语料后的基线、查询峰值。

| 检查点 | Go 堆分配（MB） | 进程 RSS（MB） |
| --- | --- | --- |
| 构建峰值 | 495.3 | 1055.9 |
| 释放语料后的基线 | 87.2 | 1056.0 |
| 查询峰值 | 88.3 | 914.3 |

全程 RSS 峰值：1072.1 MB。

### 6.4 校验

| 检查点 | 结论 / 实测 |
| --- | --- |
| 同种子复现真值（`repeatability_status`） | 通过（`pass`） |
| 更新与删除后的召回（`update_delete_status`） | 通过（`pass`） |
| 错误路径（`error_paths_status`） | 通过（`pass`） |
| 事务内的 KNN（`knn_in_transaction_status`） | 通过（`pass`） |
| vec0 距离与真值的最大偏差（`knn_distance_check`） | 0.000000103 |
| 存在并列第 10 名的查询数（`queries_with_ties`） | 0（相对容差 `1e-06`） |

## 7. 阶段 5：RRF 混合召回与 ID 映射

结论：通过（`pass`）。两路召回（FTS5 关键词、vec0 向量）各取前 2 条，按 RRF 融合（`k=60`，得分为各路 `1/(k+名次)` 之和），再把搜索 ID 映射为图节点并回表取上下文；用例 10 / 10 通过。

| 项 | 值 |
| --- | --- |
| 语料 | 8 个语料块；扩容验证 2,000 块 × 20 个查询 |
| 每路召回深度（`top_k_per_route`） | 2 |
| RRF 常数（`rrf_k`） | 60 |
| FTS 查询形态（`fts_query_mode`） | quoted_tokens_implicit_and |

### 7.1 融合结果

| 指标 | 值 |
| --- | --- |
| 同时被两路命中的块在融合结果中的名次（`dual_hit_rank`） | 1 |
| 它的融合得分（`dual_hit_score`） | 0.032258 |
| 它在 FTS 路 / 向量路的名次 | 2 / 2 |
| 仅 FTS 命中的块在融合结果中的名次 | 2 |
| 仅向量命中的块在融合结果中的名次 | 3 |
| RRF 公式校验（`rrf_formula_check`） | 通过（`pass`） |
| 结果与输入顺序无关（`input_order_validation_status`） | 通过（`pass`） |

按 RRF 公式用两路名次复算双路命中得分：1/(60+2) + 1/(60+2) = 0.032258（实测 `0.032258`）。

### 7.2 搜索 ID → 图节点映射与孤儿

| 指标 | 值 |
| --- | --- |
| 映射总数 / 解析成功（`mapping_total` / `mapping_resolved`） | 415 / 415 |
| 映射精度（`mapping_precision`） | 1.0000 |
| 注入 / 检测到的孤儿（`orphans_injected` / `orphans_detected`） | 1 / 1 |
| 孤儿以错误上报（`orphan_error_reported`） | 通过（`pass`） |
| 回表取上下文（`hydration_status`） | 通过（`pass`） |
| 更新后重建索引（`update_reindex_status`） | 通过（`pass`） |
| 边界用例通过 / 总数 | 4 / 4 |

### 7.3 图回表（hydration）

采用的 Cypher 形态：`in_list`。

```cypher
MATCH (c:Chunk) WHERE c.id IN $chunk_ids OPTIONAL MATCH (d:Document)-[:HAS_CHUNK]->(c) OPTIONAL MATCH (c)-[:ABOUT]->(t:Topic) RETURN c.id, d.id, d.title, c.text, c.status, collect(t.id) AS topics, collect(t.name) AS topic_names
```

- 形态选择说明（`hydration_shape_note`）：WHERE c.id IN $chunk_ids drives the plan from the nodes PK over the id list with covering-index LEFT JOINs; the plan's literal UNWIND form scans the whole Document->Chunk pattern (SEARCH d USING INDEX idx_nodes_kind) and cross-joins json_each as the innermost loop; both return identical rows on the fixture list, but only shape E's OPTIONAL MATCH keeps a Document-less chunk (NULL document columns) — the inner-join shape silently drops it

实际执行计划（`hydration_plan_used`）：

```text
SEARCH c USING INDEX sqlite_autoindex_nodes_1 (id=?)
LIST SUBQUERY 1
SCAN json_each VIRTUAL TABLE INDEX 1:
SEARCH _r1 USING COVERING INDEX idx_edges_to_kind_from (to_id=? AND kind=?) LEFT-JOIN
SEARCH d USING INDEX sqlite_autoindex_nodes_1 (id=?) LEFT-JOIN
SEARCH _r2 USING COVERING INDEX idx_edges_from_kind_to (from_id=? AND kind=?) LEFT-JOIN
SEARCH t USING INDEX sqlite_autoindex_nodes_1 (id=?) LEFT-JOIN
USE TEMP B-TREE FOR GROUP BY
```

计划中字面 UNWIND 形态的执行计划（`hydration_plan_unwind`）：

```text
SEARCH d USING INDEX idx_nodes_kind (kind=?)
SEARCH _r1 USING COVERING INDEX idx_edges_from_kind_to (from_id=? AND kind=?)
SEARCH c USING INDEX sqlite_autoindex_nodes_1 (id=?)
SEARCH _r2 USING COVERING INDEX idx_edges_from_kind_to (from_id=? AND kind=?) LEFT-JOIN
SEARCH t USING INDEX sqlite_autoindex_nodes_1 (id=?) LEFT-JOIN
SCAN cid VIRTUAL TABLE INDEX 1:
USE TEMP B-TREE FOR GROUP BY
```

边界说明：

- FTS 查询表达式（`fts_query_note`）：the store derives the FTS5 MATCH expression from harness.Tokenize as double-quoted, space-joined tokens ("向量" "检索" for 向量检索): quoted tokens form an implicit AND, while the raw multi-token bareword would be an implicit PHRASE demanding adjacency; a query without word tokens skips the FTS route (an empty expression is an fts5 syntax error)
- 同分排序（`tie_break_note`）：fusion.RRF breaks exact score ties on fmt.Sprint(key) compared as a string: the AE3 single-route tie at 1/61 resolves search_id 2 (fts-only) before 3 (vec-only), and in general 10 sorts before 9 — the suite asserts the observed order

## 8. 阶段 6：事务边界与残余风险

结论：通过（`pass`）。图节点、边、搜索映射、FTS5、vec0 五个存储必须在一个事务内同进同退；一致性由审计器判定——事务前后比对快照，并在事务内的每一步之后注入故障验证回滚。用例 8 / 8 通过。

**类型化 API 的事务边界**：不可加入调用方的 `*sql.Tx`。

### 8.1 Path A：gosqlite.org 类型化 API（`fts.Index` / `vec.Table`）

| 路径 | 检查点 | 实测 |
| --- | --- | --- |
| A1：调用方事务持有写锁，再用类型化 API 写入 | 状态（`path_a1_status`） | 复现自锁（`self_deadlock_reproduced`） |
|  | 类型化写入的驱动报错（`path_a1_error`） | database is locked (5) (SQLITE_BUSY) |
|  | 耗时（`path_a1_elapsed_ms`） | 105 ms |
|  | 其中 FTS 写入：报错 / 耗时 | database is locked (5) (SQLITE_BUSY) / 106 ms |
|  | 延迟事务 + 陈旧快照：类型化写入 / 调用方事务的报错 | typed=<nil> caller=database is locked (517) |
|  | 单连接连接池：报错 | context deadline exceeded \| tx.Rollback: sql: transaction has already been committed or rolled back |
| A2：类型化写入落在调用方事务之外，调用方事务随后回滚 | 状态（`path_a2_status`） | 检测到漂移（`drift_detected`） |
|  | 残留的孤儿索引行（`path_a2_orphan_rows`） | 3 |
|  | 归类（`path_a2_classification`） | expected typed API transaction boundary: typed writes commit independently of the caller's *sql.Tx |

### 8.2 Path B：原生 SQL 写入单条 `BEGIN IMMEDIATE` 事务

| 操作 | 事务内步骤（`path_b_steps_*`） | 故障注入通过 / 总数 |
| --- | --- | --- |
| 创建 | chunk_node → graph_edges → mapping → fts → vector | 5 / 5 |
| 更新 | node_properties → fts → vector | 3 / 3 |
| 删除 | fts → vector → mapping → edges_delete → node_delete | 5 / 5 |
| 合计 | — | 13 / 13 |

| 检查点 | 结论 / 实测 |
| --- | --- |
| 回滚后零漂移（`path_b_zero_drift`） | 是（`true`） |
| 审计器能发现故意注入的漂移（`auditor_status`） | 通过（`pass`） |
| 约束冲突后回滚（`constraint_rollback_status`） | 通过（`pass`） |
| 事务开始方式（`path_b_begin_mode`） | immediate |
| 第二个写者排队等锁（`path_b_begin_lock_status` / `_ms`） | pass / 105 ms |
| 并发读改写（`concurrent_rmw_status`） | 通过（`pass`） |
| 读改写冲突次数（`concurrent_rmw_conflicts`） | 1 |
| 写者排队时长（`concurrent_rmw_queued_ms`） | 239 ms |

- 事务内的 vec0 写入（`path_b_in_tx_vec0_note`）：in-tx UPDATE and DELETE+INSERT visible to same-tx KNN at rank 1 (distance 0); rollback restores the pre-tx bytes
- 等待超过 busy_timeout 的写者报错（`concurrent_rmw_timeout_error`）：store: begin update: database is locked (5) (SQLITE_BUSY)

### 8.3 残余风险：`SIGKILL` 与断电未覆盖

本阶段的回滚验证全部通过**事务内故障注入**完成：错误返回后由 Go 代码回滚事务。进程被 `SIGKILL`、崩溃或断电时没有机会执行回滚，只能依赖 SQLite 的 WAL 崩溃恢复——这条路径不在本 PoC 的覆盖范围内，未做验证。落地前需要补 kill -9 注入测试：在写入事务提交前后各杀一次进程，重开后用同一个审计器检查五个存储的一致性。

## 9. 阶段 7：多跳、过滤对比、混合召回与并发

结论：通过（`pass`）。在一个确定性 SQLite 文件上测量嵌入式中图运行时会走到的读路径：批量构建后执行 `ANALYZE`，预热之后每个查询类采集 100 个样本；用例 10 / 10 通过。

### 9.1 数据集

| 项 | 值 |
| --- | --- |
| 节点 / 边 / 向量 | 10,000 / 28,000 / 8,000 |
| Document / Chunk / Topic | 1,000 / 8,000 / 1,000 |
| 每个主题的 RELATED_TO 出度（`topic_out_degree`） | 4 |
| 构建耗时（`build_seconds`） | 1.684 s |
| 每个查询的样本数（`samples_per_query`） | 100 |
| 连接池上限（`max_open_conns`） | 32 |
| 并发阶段每个 goroutine 的操作数（`per_goroutine_ops`） | 12 |
| 写者的提交节奏（`write_cadence_ms`） | 25 ms |

构建完成后执行 `wal_checkpoint(TRUNCATE)`：busy=0，WAL 中 0 帧，已回填 0 帧（`build_wal_*`）。

### 9.2 多跳遍历（1 / 2 / 3 / 5 跳）

从锚点 `topic:0000` 沿 RELATED_TO 关系遍历主题图，每个主题指向后续 4 个主题。每个样本的返回行数必须是 出度^跳数（保留路径多重性），并且与关闭 `MaxPathTraversals` 上限后的重跑一致——否则结果被截断时不会有任何报错。编译耗时与 SQL 执行耗时分开记录。

| 跳数 | 返回行数 | 结果被截断 | 编译 P50（µs） | 执行 P50（ms） | 执行 P95（ms） | 执行 P99（ms） | QPS | 样本 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 跳 | 4 | 否（`false`） | 7.5 | 0.116 | 0.130 | 0.135 | 8438.70 | 100 |
| 2 跳 | 16 | 否（`false`） | 7.2 | 0.137 | 0.191 | 0.252 | 6923.71 | 100 |
| 3 跳 | 64 | 否（`false`） | 7.4 | 0.247 | 0.276 | 0.319 | 4014.47 | 100 |
| 5 跳 | 1,024 | 否（`false`） | 7.4 | 2.954 | 3.128 | 3.206 | 337.24 | 100 |

5 跳 `RETURN DISTINCT b.id` 的不同端点数：16。

### 9.3 过滤对比：`json_extract` 对比提升列

`WHERE c.tier = 'gold'` 命中 243 行，选择率 0.0304。默认 schema 把属性留在 JSON 里（`json_extract`）；提升列（`NodePromotedProps`）把属性物化为带索引的物理列。两种写法必须返回同一组 ID。

| 方案 | P50（ms） | P95（ms） | P99（ms） | 样本 |
| --- | --- | --- | --- | --- |
| `json_extract` | 3.293 | 3.486 | 3.520 | 100 |
| 提升列 | 0.102 | 0.122 | 0.169 | 100 |

P50 提速 **32.39×**（`filter_speedup_p50`）。

`json_extract` 的执行计划（`filter_json_plan`）：

```text
SCAN c
```

提升列的执行计划（`filter_promoted_plan`）：

```text
SEARCH c USING INDEX idx_nodes_kind (kind=? AND tier=?)
```

### 9.4 混合召回（端到端）

阶段 5 的 `store.Search` 流水线端到端：FTS5 与 vec0 两路召回、RRF 融合、ID 映射、图回表。**语料规模：阶段 7 的 8,000 条向量，而阶段 4 是 100,000 条，两者不可直接比较。**（`hybrid_scale_note`：hybrid recall runs over the 8000-vector stage 7 corpus, not stage 4's standalone vector corpus）

| 指标 | 值 |
| --- | --- |
| P50 / P95 / P99（ms） | 24.957 / 25.561 / 25.964 |
| 吞吐（`hybrid_qps`） | 39.98 |
| 其中 KNN P50 / FTS P50（ms） | 17.969 / 6.660 |
| 样本数 | 100 |
| 构建后 WAL 仍驻留全部页面时（checkpoint 之前）的 P50 / P95 / P99（ms） | 25.056 / 25.760 / 28.345 |

截断 checkpoint 前后的串行延迟基本相同（25.056 ms 对 24.957 ms）：WAL 驻留本身不增加单个读者的成本，上面这一行只是 9.6 节的参照值。

### 9.5 并发：只读与读写混合

8 / 16 / 32 个 goroutine 在上限 32 连接的连接池上并发执行混合检索。读写混合阶段另有一个写者，按 25 ms 的节奏在 `BEGIN IMMEDIATE` 事务里更新同一个块；阶段结束后校验各存储的行数不变，且该块的状态是完整的旧值或新值。每个 goroutine 执行 12 次操作。

| 阶段 | P50（ms） | P95（ms） | P99（ms） | QPS | 吞吐倍数 | 样本 | 错误率 | busy 错误 | 写事务：总数 / 失败 / busy |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 只读 ×8 | 81.942 | 136.377 | 136.855 | 100.20 | 2.51 | 96 | 0.0000 | 0 | — |
| 只读 ×16 | 224.220 | 274.971 | 284.829 | 80.84 | 2.02 | 192 | 0.0000 | 0 | — |
| 只读 ×32 | 454.195 | 560.687 | 569.212 | 77.55 | 1.94 | 384 | 0.0000 | 0 | — |
| 读写 ×8 | 66.383 | 126.821 | 127.012 | 106.63 | — | 96 | 0.0000 | 0 | 36 / 0 / 0 |
| 读写 ×16 | 214.126 | 300.739 | 303.474 | 82.62 | — | 192 | 0.0000 | 0 | 92 / 0 / 0 |
| 读写 ×32 | 927.509 | 5107.747 | 5275.051 | 17.08 | — | 384 | 0.0000 | 0 | 560 / 0 / 0 |
| 读写 ×32（截断 checkpoint 之后） | 391.964 | 553.788 | 562.293 | 81.67 | — | 384 | 0.0000 | 0 | 179 / 0 / 0 |

吞吐倍数是并发 QPS 相对串行混合检索（`hybrid_qps` = 39.98）的比值：读路径不随核数线性扩展，峰值出现在 8 个读者时，为 2.51×。

### 9.6 WAL 增长对读延迟的影响

一个固定连接持续做 KNN 查询，另一个连接持有更早的快照（使 WAL 无法重启），写入连接不断提交同一个块。下表是自上次 WAL 重置以来不同提交数下的单读者 KNN P50；最后执行 `wal_checkpoint(TRUNCATE)` 再测一次。

| 提交数 | 单读者 KNN P50（ms） | WAL busy | WAL 帧 |
| --- | --- | --- | --- |
| 0 | 18.929 | — | — |
| 250 | 24.543 | 0 | 4,172 |
| 500 | 27.096 | 0 | 6,607 |
| 1,000 | 36.039 | 0 | 11,482 |

读延迟随提交数单调上升：从 0 次提交时的 18.929 ms 到 1,000 次提交时的 36.039 ms，最慢是最初的 1.90 倍（`wal_growth_slowdown_factor`）；`wal_checkpoint(TRUNCATE)` 之后回到 18.521 ms。

同样的 32 读写混合阶段在截断 checkpoint 之后重跑：P50 391.964 ms、P95 553.788 ms（checkpoint 之前是 927.509 ms / 5107.747 ms）。

## 10. 限制与风险

- **Cypher 只在受限范围内可用**：4 类特性受限（optional_match、with、unwind、varlen_path）；写操作在编译期被拒绝。超出范围的查询要么编译失败，要么语义与 Neo4j 不同（见第 4 节矩阵）。
- **自定义中文分词器必须非重叠**：gosqlite.org 能否传入 `FTS5_TOKEN_COLOCATED` = false，重叠片段会破坏短语查询（见第 5 节）。
- **写入必须走 Path B**：gosqlite.org 类型化 API（`fts.Index` / `vec.Table`）不加入调用方的 `*sql.Tx`，五个存储的一致写入只能在单条 `BEGIN IMMEDIATE` 事务里用原生 SQL（含 vec0 虚拟表）完成（见第 8 节）。
- **图回表 Cypher 采用 `in_list` 形态**（按主键列表驱动，保留没有文档的块），而不是计划里字面的 UNWIND 形态（见 7.3 节）。
- **向量规模成本**：100,000 × 1024 维，热态 P50 208.460 ms / P99 214.080 ms，批量写入 5,779.4 条/秒，库大小 402.6 MB。
- **读路径吞吐有上限**：并发只读的峰值是串行的 2.51×（8 个读者）；需要吞吐时按这个倍数做容量规划（见 9.5 节）。
- **读写混跑要配合 checkpoint**：读延迟随两次 WAL 重置之间的写入提交数上升，最多 1.90×；`wal_checkpoint(TRUNCATE)` 后恢复（见 9.6 节）。
- **崩溃恢复未验证**：进程被 `SIGKILL` 或断电时的 WAL 崩溃恢复不在本 PoC 覆盖范围内，落地前补 kill -9 注入测试（见 8.3 节）。
- **变长路径的结果可能被静默截断**：`MaxPathTraversals` 超限时不报错也不打标记，本次探测的结论是“检测到静默截断”；调用方无法区分截断的结果和完整的结果，只能调大或关闭上限后重跑比对。
- **阶段 7 的混合召回只覆盖 8,000 条向量**，而阶段 4 是 100,000 条；KNN 成本随语料增长，这里的延迟不能外推到更大的语料。
- **Recall 真值里的并列**：真值由暴力计算得出；相对容差 `1e-06` 下有 0 个查询存在并列第 10 名。
- **测量局限**：全部数字来自单台 Apple M4 Pro（14 逻辑核）上的一次全量运行，不代表生产硬件；延迟分位数来自每个查询类 100 个样本；内存数字包含 Go 测试进程自身。

## 11. Go / No-Go 决策建议：Go（有条件）

判定规则由 `internal/report` 写死，输入全部来自日志：

- **阻断项**（任一成立即 No-Go）：某阶段 `status=fail`；阶段 4 冷或热 Recall@10 < 0.95；阶段 6 `path_b_zero_drift` 不为 `true` 或 `concurrent_rmw_status=fail`；阶段 5 `mapping_precision` < 1；阶段 7 某个跳数的返回行数与关闭上限后的重跑不一致（`hop<N>_truncated=true`）；任一并发只读阶段出现错误（`read<N>_error_rate>0`）。
- 没有阻断项时给出 Go，并把下列实测限制作为落地条件。

本次全量运行**没有触发任何阻断项**。

落地条件：第 10 节列出的全部限制与风险。其中前 8 条来自实测，是落地方案必须逐条回应的约束、成本和待补验证项；其余是测量本身的局限。

## 附录 A：Go 基准（G5，`-benchmem`）

基准不输出 `POCMETRIC` 指标，只用来交叉印证阶段 4 / 7 的延迟：`testing.B` 自行选择迭代次数，报告的是每次操作的平均耗时，而不是分位数。

| 基准 | 迭代次数 | 耗时 / 次操作 | 分配字节 / 次操作 | 分配次数 / 次操作 |
| --- | --- | --- | --- | --- |
| `BenchmarkStage4VectorKNN` | 5 | 213.383 ms | 5,368 B | 50 |
| `BenchmarkStage7Hop/H1` | 9,716 | 118.46 µs | 688 B | 31 |
| `BenchmarkStage7Hop/H2` | 8,386 | 142.13 µs | 1,264 B | 79 |
| `BenchmarkStage7Hop/H3` | 4,738 | 256.02 µs | 3,567 B | 271 |
| `BenchmarkStage7Hop/H5` | 406 | 2.950 ms | 49,648 B | 4,111 |
| `BenchmarkStage7Filter/JSON` | 369 | 3.260 ms | 21,376 B | 991 |
| `BenchmarkStage7Filter/Promoted` | 10,000 | 104.57 µs | 21,376 B | 991 |
| `BenchmarkStage7HybridSearch` | 46 | 25.156 ms | 53,651 B | 1,154 |
