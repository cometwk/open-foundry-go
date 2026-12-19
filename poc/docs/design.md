# SQLite Cypher + Gosqlite PoC 设计说明

> 本文描述 `poc/` 验证套件的设计：它验证什么、怎样组织、关键取舍及其依据。
>
> - 需求与验证清单：[poc.md](poc.md)
> - 执行计划：[plans/2026-12-14-001-feat-sqlite-cypher-poc-validation-plan.md](plans/2026-12-14-001-feat-sqlite-cypher-poc-validation-plan.md)
> - 实测结果与 Go/No-Go 建议：[poc-validation-report.md](poc-validation-report.md)（由 `cmd/genreport` 从真实日志生成，请勿手工修改）

## 1. 定位

`poc/` 是一个独立的 Go 模块，用一套可复现的测试回答一个问题：**`cypher-sql-go`（Cypher → SQL 编译器）加 `gosqlite.org`（纯 Go 的 SQLite 驱动，内含 FTS5、sqlite-vec 与 RRF）能否充当嵌入式图查询运行时**，从而不需要独立的图数据库服务。

它不是产品代码，也不是一个图数据库：

- **被测对象是固定版本的第三方库**：cypher-sql-go v0.6.0、gosqlite.org v0.14.0（modernc.org/sqlite v1.54.0、sqlite-vec v0.1.9）、gse v1.3.3。套件做的事只有四步：编译 Cypher、执行 SQL、断言结果、记录指标。
- **`internal/store` 是参考实现**，不是要交付的库。它把“库具备的能力”组织成“可运行的流水线”——混合检索与一致写入——让验证落在真实用法上，不追求生产完备。
- **产出是一份报告**。所有数字进入一份由日志生成的验证报告，其中包含数据推导的 Go/No-Go 建议。

## 2. 目标与约束

验证清单共 7 项（见 [poc.md](poc.md) 第 6 节）：SQLite 兼容性、Cypher 覆盖、FTS5 中文、向量检索、混合检索、事务一致性、性能。

硬约束贯穿整个设计：

| 约束 | 含义 |
| --- | --- |
| 纯 Go | 全程 `CGO_ENABLED=0`，唯一例外是竞态检测（`go test -race`） |
| 独立模块 | `poc/` 有自己的 `go.mod`，所有命令带 `GOWORK=off`，不进入仓库根的 `go.work` |
| 只用标准库测试 | `testing` + `go test -v`，不引入 testify 等框架，测试输出即数据通道 |
| 版本锁定 | 不做 `go get` / `go mod tidy`；遇到硬阻塞就停下报告，不换用其他图数据库 |
| 可复现 | 数据由固定种子生成，环境指纹随指标一起记录，报告附完整复现命令 |
| 不外溢 | 不修改 `poc/` 之外的任何文件 |

## 3. 总体架构

```
 go test -v ──(POCMETRIC 行)──> cmd/genreport ──> docs/poc-validation-report.md
      │                              │
      │                      internal/report     解析 / 闸门 / 渲染 / Go-No-Go
      ▼
 stage1 … stage7                 package poc：七个验证阶段 + G5 基准
      │
      +-- internal/store         参考实现：Search 混合检索、Write 一致写入、Audit 审计器
      |
      +-- internal/harness       DB 生命周期、五存储 schema、jieba 分词器、fixture、指标发射
                |
                v  database/sql
      gosqlite.org v0.14.0  ->  modernc.org/sqlite v1.54.0（SQLite 3.53.3，纯 Go）
        |-- gosqlite.org/vec     sqlite-vec v0.1.9（vec0 虚拟表）
        |-- gosqlite.org/fts     FTS5 与自定义分词器
        `-- gosqlite.org/fusion  RRF
      cypher-sql-go v0.6.0       Cypher -> SQL，只读编译器
      github.com/go-ego/gse v1.3.3  jieba 分词，内嵌 zh_s 词典
```

分层是单向的：阶段测试依赖 `store` 与 `harness`，`store` 依赖 `harness`，`harness` 依赖被测库。`report` 只依赖标准库，是指标的唯一消费者，不接触数据库。

### 3.1 目录与文件职责

| 路径 | 职责 |
| --- | --- |
| `stage<N>_<主题>_test.go` | 七个验证阶段，各自可单独运行（`-run 'TestStage<N>'`） |
| `helpers_test.go` | 阶段间共享的测试辅助（编译包装、数值格式化） |
| `internal/harness/db.go` | 打开/关闭/重开数据库、五存储 DDL、分词器注册 |
| `internal/harness/fixture.go` | `Document -> Chunk -> Topic` 基准图、行写入与检索单元、向量工具 |
| `internal/harness/metrics.go` | 运行档位、`POCMETRIC` 发射、环境指纹、分位数、内存采样 |
| `internal/harness/host_*.go`、`build_*.go` | 按 GOOS 与构建标签提供 RSS/内存/CPU 信息及 CGO、race 常量 |
| `internal/store/search.go` | 读侧：两路召回、RRF 融合、ID 映射、图回表 |
| `internal/store/writer.go` | 写侧：单事务五存储写入与故障注入钩子；五维度审计器 |
| `internal/report/metric.go` | 指标词汇表：阶段名、状态值、各阶段指标名、`Required(stage)` |
| `internal/report/parser.go` | 解析 `go test -v` 日志与基准日志，完整性闸门 |
| `internal/report/render.go` | 渲染中文报告，推导 Go/No-Go |
| `cmd/genreport/main.go` | 命令行入口：闸门不过则退出码 1 且不写文件 |
| `docs/` | 需求、计划、本设计说明、生成的验证报告 |

## 4. 关键设计决策

| 决策 | 理由 | 依据 |
| --- | --- | --- |
| 五个存储放进同一个 SQLite 文件 | 图、映射、全文、向量共用一个事务边界与一个持久化文件，是“替代图数据库”这个目标的核心 | `harness.CreateSchema` |
| 用整数 `search_id` 作为统一的连接键 | 全文与向量索引适合稳定的数值 rowid，图节点用字符串 ID；两路召回都返回同一个 `search_id`，经 `search_mapping` 找到节点 | `search_mapping` 表 |
| 写入用原生 SQL，不用 `fts.Index` / `vec.Table` | 类型化 API 只接受 `*sql.DB`，每次写入自己开事务，不加入调用方的事务：在已持写锁的事务里会自锁，在事务外提交则回滚后残留孤儿索引 | 阶段 6，`store/writer.go` 包注释 |
| 读侧每一步只持有连接执行自己的语句 | 一次 `Search` 最多占调用方连接池的一个连接，才能在阶段 7 的并发读者下度量 | `store/search.go` 包注释 |
| 回表 Cypher 用 `WHERE c.id IN $chunk_ids`，不用计划里的字面 `UNWIND` | `IN` 列表形态从节点主键驱动执行计划（覆盖索引 LEFT JOIN）；字面 `UNWIND` 形态把 `json_each` 放在最内层，扫描整个 Document → Chunk 模式，且内连接会静默丢掉没有文档的块 | 阶段 5 对比了两份 `EXPLAIN QUERY PLAN` |
| 指标以 `t.Log` 写进测试输出，报告只读日志 | 测试输出是 `go test` 唯一可靠的产出通道；日志成为唯一数据源，报告里每个数字都能追溯到一行指标 | 第 7 节 |
| 报告生成前先过完整性闸门 | 缺阶段、冒烟档、SKIP/FAIL、缺必需指标时拒绝生成，避免从不完整的运行得出结论 | `report.(*Log).Gate` |
| 同一份代码，两个规模档 | 冒烟档约 10 秒跑完，供日常验证；全量档达到计划规定的规模；`harness.Scale(smoke, full)` 是唯一的分叉点 | `harness.Scale` |
| 每个断言编码一次探查得到的观察 | 第三方库的行为靠 scratch 探针先观察，再写成断言，并把结论记在文件头；断言失败即意味着上游行为漂移 | 各阶段文件头注释 |
| 中文分词器在进程级注册一次 | gosqlite 没有连接池级的注册点；`sqlite.RegisterAutoHook` 让每个新连接都注册 `jieba` 分词器 | `harness.Init` |
| 分词器只发射非重叠的词 token | gosqlite.org v0.14.0 无法传入 `FTS5_TOKEN_COLOCATED`，重叠 token 会打乱位置、破坏短语邻接 | 阶段 3 的重叠探针 |
| 计时窗口内只做进程内的堆采样 | macOS 上取 RSS 要 fork `ps`；把它移到 checkpoint 边界后，阶段 4 的写入计时窗口里不再包含约 3 秒的采样开销 | `stage4MemPeak` |
| 数据库句柄有明确的归属测试 | 在子测试里 `Reopen` 不能让数据库随子测试结束而关闭 | `harness.(*DB).Reopen` |

## 5. 数据模型

五个存储共用一个文件。未提升的节点属性留在 JSON 文档里，由 cypher-sql-go 用 `json_extract` 读取；`Options.Promoted` 声明的属性另有真实的带索引列。

```sql
CREATE TABLE nodes (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
    -- 提升列按 Options.Promoted 追加，例如 tier TEXT
);
CREATE TABLE edges (
    from_id    TEXT NOT NULL REFERENCES nodes(id) ON DELETE RESTRICT,
    to_id      TEXT NOT NULL REFERENCES nodes(id) ON DELETE RESTRICT,
    kind       TEXT NOT NULL,
    properties TEXT NOT NULL
);
CREATE INDEX idx_edges_from_kind_to ON edges(from_id, kind, to_id);
CREATE INDEX idx_edges_to_kind_from ON edges(to_id, kind, from_id);
CREATE INDEX idx_nodes_kind ON nodes(kind, tier);          -- 后缀为提升列

CREATE TABLE search_mapping (
    search_id INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id   TEXT NOT NULL UNIQUE REFERENCES nodes(id) ON DELETE RESTRICT
);
CREATE VIRTUAL TABLE chunk_fts     USING fts5(value, tokenize='jieba');
CREATE VIRTUAL TABLE chunk_vectors USING vec0(embedding float[1024] distance=cosine, chunk_size=4096);
```

设计要点：

- **`search_id` 三处同一**：`chunk_fts` 的 rowid、`chunk_vectors` 的 rowid 与 `search_mapping` 的主键是同一个整数。审计器的第一维度就检查这三者的集合相等。
- **外键全部 `ON DELETE RESTRICT`**：删除必须按顺序显式进行，漏删任何一张表都会被数据库拒绝，而不是静默留下孤儿行。
- **边索引按方向成对**：`(from_id, kind, to_id)` 与 `(to_id, kind, from_id)` 都是覆盖索引，正向与反向遍历、`LEFT JOIN` 都不用回表。
- **`idx_nodes_kind(kind, 提升列…)`**：把高频过滤属性提升为列后，过滤查询从全表扫描变为索引查找（阶段 7 实测 P50 快约 30 倍）。

基准图 `harness.Fixture()` 是 `Document -> Chunk -> Topic` 三类节点，边有 `HAS_CHUNK`、`ABOUT`、`RELATED_TO` 三种；`RELATED_TO` 里特意放了一个菱形和一个环，供路径类断言使用。

## 6. harness 层

### 6.1 数据库生命周期

| 入口 | 用途 | 谁负责关闭 |
| --- | --- | --- |
| `Open(t, opts…)` | 在 `t.TempDir()` 新建库并建好 schema | 传入的 `t`，通过 `t.Cleanup` |
| `OpenAt(t, ctx, path, o)` | 在显式路径打开（用于落库、重开场景） | 传入的 `t`；它也是之后 `Reopen` 的归属测试 |
| `OpenPath(ctx, path, o)` | 非测试入口，重新打开已持久化的库 | 调用方 |
| `(*DB).Reopen(t)` | 关闭后重新打开同一个文件 | 原归属测试；从子测试里调用也不会随子测试结束而关闭 |
| `(*DB).Close()` | 关闭连接池，幂等；关闭后的句柄调用返回错误而不是空指针 | — |

`Open` 时通过 DSN 对每个物理连接应用：WAL 模式、`busy_timeout`、`foreign_keys=ON`、`synchronous`、`cache_size`。`Options` 的默认值：`busy_timeout` 5 秒、每连接 64 MiB 页缓存、连接池 4 个连接、向量 1024 维、`chunk_size` 4096。`TxLock` 决定 `BeginTx` 发出哪种 `BEGIN`；阶段 6、7 用 `immediate`，消除延迟事务升级锁的窗口。

### 6.2 查询面 `DBTX`

`harness.DBTX` 是 `*sql.DB`、`*sql.Conn`、`*sql.Tx` 共同满足的最小接口（`ExecContext`、`QueryContext`、`QueryRowContext`）。所有辅助函数和 `store` 的每一步都接收 `DBTX`，因此同一段代码可以跑在连接池、钉住的物理连接或调用方的事务上。

### 6.3 中文分词

`Init()` 进程内只执行一次：加载 gse 的内嵌 `zh_s` 词典，并通过 `sqlite.RegisterAutoHook` 让之后每个新连接都注册名为 `jieba` 的 FTS5 分词器。`JiebaTokenizer` 把 gse 的分词结果适配到 gosqlite 的回调接口，只发射含字母或数字的 token，并带上原文的 UTF-8 字节区间，使 `snippet()` / `highlight()` 能指回原文。

### 6.4 指标发射

- `harness.Emit(t, stage, name, value)` 把一条指标写成一行 `POCMETRIC|stage|name|value`，值折叠为单行。
- `harness.EmitEnv` 记录环境指纹（阶段名 `env`）：操作系统、架构、CPU 型号与核数、内存、Go 版本、CGO/race 开关、SQLite 与 sqlite-vec 版本、各依赖版本、运行档位。
- `harness.Percentiles` 用最近秩法计算 P50/P95/P99；`Latency.EmitPercentiles` 按 `<prefix>_p50_ms` 等固定后缀命名。
- `harness.SampleMem` 读取堆分配、当前 RSS 与 RSS 峰值；RSS 在 macOS 上来自 `ps`，在 Linux 上来自 `/proc/self/statm`。

## 7. store 层：读侧

`store.Search` 是端到端的混合检索流水线：

```
 Request{Query, Vector}
   |
   | 1. matchExpr：harness.Tokenize 分词，每个 token 加双引号后用空格连接
   |    （引号 token 之间是隐式 AND；裸的多 token 串是隐式 PHRASE，会要求邻接）
   |    没有词 token 时跳过 FTS 路
   |
   +--> FTSRoute    MATCH ... ORDER BY bm25() 升序，取 TopK
   +--> VectorRoute vec0 余弦 KNN，按 distance 升序，取 TopK
   |
   | 2. Fuse：fusion.RRF，score = sum(1 / (k + rank))，k 默认 60
   |    调用前自行校验：每路按名次有序、无重复 id（fusion.RRF 不做校验）
   |
   | 3. Limit 截断
   |
   | 4. MapIDs：search_id -> node_id（按 500 个一批拼 IN 列表）
   |    查不到的 id 记为孤儿
   |
   | 5. Hydrate：一条编译一次的 Cypher 取回 Document -> Chunk -> Topic 上下文
   |    在 Go 侧恢复融合顺序
   v
 []Hit + *Report + *OrphanError
```

返回值约定：

- `Hit` 带真实的融合名次与得分、两路各自的名次（不在该路则为 0）以及回表上下文。
- `Report` 是这次调用的计数遥测：两路命中数、融合数、映射总数与解析数、孤儿列表。
- **孤儿不被静默丢弃**：没有映射行的 `search_id` 不进入 `Hit`，但仍占着名次，并被放进 `*OrphanError` 随结果一起返回，由调用方用 `errors.As` 判断是否致命。

## 8. store 层：写侧与审计

### 8.1 一致写入 `store.Write`

一次 `Write` 只开一个 `*sql.Tx`，按操作分步执行原生 SQL，任何一步出错（包括钩子拒绝、约束冲突、SQL 失败）都整体回滚：

| 操作 | 事务内的步骤（依次） |
| --- | --- |
| 创建 | `chunk_node -> graph_edges -> mapping -> fts -> vector` |
| 更新 | `node_properties -> fts -> vector` |
| 删除 | `fts -> vector -> mapping -> edges_delete -> node_delete` |

`Hook` 在每一步之前被调用，可返回错误模拟故障，这是阶段 6 做 13 次故障注入的入口。因为 vec0 对不存在的 rowid 做 `UPDATE` / `DELETE` 是静默空操作，写入器对删除路径和向量更新都检查 `RowsAffected` 必须恰好为 1。

### 8.2 审计器 `store.Audit`

审计器独立于写入器，直接读数据库，从五个维度判断五个存储是否一致：

| 维度 | 检查内容 |
| --- | --- |
| 1 双射 | `search_mapping`、`chunk_fts`、`chunk_vectors` 三者的 `search_id` 集合相等，并与 `kind='Chunk'` 的节点一一对应 |
| 2 边 | `PRAGMA foreign_key_check` 为空，边的两个端点都存在 |
| 3 内容 | 每行文本与向量字节符合预期；实时的 `MATCH` 与 KNN 探针（预期行必须排第一）；调用方给的否定探针 |
| 4 完整性 | FTS5 的 `integrity-check` 命令与 `PRAGMA integrity_check` |
| 5 快照 | 操作前后的五存储快照（排序后的行加 SHA-256 摘要）完全相等 |

查询本身的失败作为错误返回；语义上的违例收集在 `Findings` 里。阶段 6 先用故意注入的漂移证明审计器能发现问题，再用它给 Path B 背书。

## 9. 指标协议与报告

### 9.1 线格式

```
POCMETRIC|<stage>|<name>|<value>
```

- `stage` 取 `env` 或 `stage1` … `stage7`；`value` 允许包含 `|`，解析时只按前两个分隔符切分。
- 每个阶段都发 `mode`（`full` / `smoke`）与 `status`（`pass` / `limited` / `fail`）。
- `report/metric.go` 是词汇表：`S1…S7` 常量是指标名，`Required(stage)` 列出全量日志必须包含的指标名。

### 9.2 完整性闸门

`genreport` 在渲染之前运行 `(*Log).Gate()`。以下任一情况都使它列出全部问题、以退出码 1 退出，并且不写文件：某个阶段没有任何指标；某个阶段不是 `mode=full`；日志里有 `--- SKIP:` 或 `--- FAIL:`；缺少 `Required` 中的任何指标。重复出现的指标取最后一个值。

### 9.3 报告与 Go/No-Go

报告的全部数字取自日志，固定章节依次是：运行环境与复现命令、7/7 清单总览、七个阶段各一节、限制与风险、Go/No-Go 建议、可选的 G5 基准附录。

Go/No-Go 由 `(*Log).Decide` 按写死的规则从数据推导，规则本身也印在报告里：

- **阻断项**（任一成立即 No-Go）：某阶段 `status=fail`；阶段 4 冷或热 Recall@10 < 0.95；阶段 6 `path_b_zero_drift` 不为 `true` 或 `concurrent_rmw_status=fail`；阶段 5 `mapping_precision` < 1；阶段 7 某个跳数的结果被截断；任一并发只读阶段出现错误。
- 没有阻断项则给出 **Go（有条件）**，条件是报告第 10 节列出的实测约束。

## 10. 七个验证阶段

| 阶段 | 验证项 | 入口测试 | 做法 |
| --- | --- | --- | --- |
| 1 | SQLite 兼容性 | `TestStage1CompatAndParamBinding` | cypher-sql-go 编译出的 SQL 在纯 Go 驱动上执行；逐类验证参数绑定（string、int、float、bool、list-json、null）与编译期错误 |
| 2 | Cypher 覆盖 | `TestStage2CypherCoverageMatrix` | 8 类特性各写成一组用例，结论为 supported / limited / unsupported，附观察到的编译器行为；另测三条硬限制 |
| 3 | FTS5 中文 | `TestStage3ChineseFTS5Tokenizer` | 拆成分词层（只经 gse 适配器）与连接池层（经 FTS5），用负向对照定位故障归属 |
| 4 | 向量检索 | `TestStage4VectorRecallLatencyMemory` 等四个测试 | 合成聚簇语料，暴力计算精确真值，比对 Recall@10；测冷/热延迟与三检查点内存 |
| 5 | 混合检索 | `TestStage5HybridSearch` | `store.Search` 端到端：融合名次、公式复算、映射精度、孤儿、回表形态 |
| 6 | 事务一致性 | `TestStage6TransactionConsistency` | 类型化 API 的事务边界（Path A1/A2）与原生 SQL 单事务（Path B）对照，加故障注入与审计 |
| 7 | 性能 | `TestStage7Performance` | 多跳、过滤对比、混合召回、并发读与读写、WAL 增长，另附 G5 基准 |

几个阶段的专门设计：

**阶段 2 —— 覆盖矩阵与硬限制。** 8 类特性为 MATCH、OPTIONAL MATCH、WITH、UNWIND、变长路径、聚合、EXISTS、模式推导。每类的结论来自实际编译并执行的用例，`<feature>_note` 记录现象。硬限制单独成表：`*0..` 与未锚定的变长路径被编译期拒绝；`MaxPathTraversals` 超限时静默截断（上限作为 `LIMIT` 加在递归 CTE 上、在连接之前生效），套件用“关闭上限重跑并比较行数”来检测。

**阶段 3 —— 两层拆分。** 先只经过 gse 适配器验证分词，再经过连接池验证 FTS5，于是空结果可以归因：未注册的分词器报错属于注册层，分词不匹配属于分词层。负向对照（故意使用未注册的分词器名）必须被拒绝。重叠 token 探针证明：产生重叠片段的分词器会让重叠处的短语查询失配，因此落地约束是自定义分词器必须非重叠。

**阶段 4 —— 精确真值与两档规模。** 语料是 64 个簇加高斯噪声的 1024 维单位向量，查询用同一配方、不同的种子。真值由暴力计算得出并多 worker 并行；同一种子重算一遍要求逐位相同。写入按每批 2000 行、`BEGIN IMMEDIATE` 事务进行，每 5 批做一次 `wal_checkpoint(TRUNCATE)`。冷态是重开数据库后的前 3 个查询，热态在 5 次预热之后。内存取三个检查点：构建峰值、释放语料后的基线、查询峰值，各有堆分配与 RSS 两个数。

**阶段 6 —— 三条路径对照。** A1：调用方事务已持写锁，再用类型化 API 写入，结果是自锁（`SQLITE_BUSY`）；A2：类型化写入落在调用方事务之外，调用方回滚后留下 3 行孤儿索引；B：原生 SQL 单事务，13 次故障注入（创建 5、更新 3、删除 5）后快照零漂移。结论直接决定了第 4 节“写入用原生 SQL”的决策。

**阶段 7 —— 先固定数据，再分查询类度量。** 数据集在一个事务里构建，批量载入后执行 `ANALYZE`。每个主题链接到后续 4 个主题，所以 h 跳的返回行数恰好是 4^h，便于发现截断。每个查询类预热后采 100 个样本。并发阶段用 8/16/32 个 goroutine 跑混合检索，读写混合阶段另有一个写者按 25 ms 的节奏更新同一个块；阶段结束后校验各存储行数不变且该块的状态完整。WAL 增长探针让一个连接持有旧快照以阻止 WAL 重启，记录单读者 KNN 延迟随提交数的变化，以及 `wal_checkpoint(TRUNCATE)` 之后的恢复值。

### 10.1 规模档位

| 项 | 冒烟档（默认） | 全量档（`POC_FULL=1`） |
| --- | --- | --- |
| 阶段 4 向量数 / 查询数 / 簇数 | 1,000 / 50 / 16 | 100,000 / 100 / 64 |
| 阶段 5 扩容验证 | 60 块 × 5 个查询 | 2,000 块 × 20 个查询 |
| 阶段 7 文档 / 块 / 主题 | 100 / 800 / 100 | 1,000 / 8,000 / 1,000 |
| 阶段 7 每查询类样本数 | 30 | 100 |
| 阶段 7 每个 goroutine 的操作数 | 4 | 12 |
| 阶段 7 WAL 增长步长（累计提交数） | 100 / 200 / 400 | 250 / 500 / 1,000 |
| 整模块耗时 | 约 10 秒 | 约 100 秒 |

## 11. 门禁与复现

所有命令在 `poc/` 目录下执行。

| 门禁 | 命令 | 通过标准 |
| --- | --- | --- |
| G1 冒烟 | `GOWORK=off CGO_ENABLED=0 go test -count=1 -v ./...` | 全部 `ok` |
| G2 竞态 | `GOWORK=off go test -race -count=1 ./...` | 无数据竞争 |
| G3 单阶段 | `GOWORK=off CGO_ENABLED=0 go test -count=1 -v -run 'TestStage<N>' .` | 该阶段 PASS |
| G4 全量 | `GOWORK=off CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db go test -p 1 -count=1 -timeout 30m -v ./... \| tee /tmp/poc-full.log` | 退出码 0，无 SKIP / FAIL，七阶段 `mode=full` |
| G5 基准 | `GOWORK=off CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db go test -p 1 -run '^$' -bench 'BenchmarkStage(4\|7)' -benchmem -count=1 . \| tee /tmp/poc-bench.log` | 正常结束 |
| G6 报告 | `GOWORK=off CGO_ENABLED=0 go run ./cmd/genreport -in /tmp/poc-full.log -bench-in /tmp/poc-bench.log -out docs/poc-validation-report.md` | 退出码 0 |
| G7 边界 | `git status --short` | 改动只出现在 `poc/` |

`-p 1` 让包串行执行，避免其他阶段与性能阶段争用 CPU。G5 的基准只输出标准的 `go test -bench` 行，不发射 `POCMETRIC`，在报告里作为附录，用来交叉印证 G4 的延迟。

## 12. 测试编写约定

- 阶段文件都在 `package poc`，包级标识符以 `stage<N>` 为前缀，避免七个文件互相冲突。
- 入口测试命名 `TestStage<N>…`，基准命名 `BenchmarkStage<N>…`。
- **不使用 `t.Skip`**：未执行的验证等同于没做，闸门也会拒绝带 SKIP 的日志。
- 每个入口测试自成一体：自己开库、自己载入数据、自己清理，可按 G3 单独运行。
- 钉住的连接（`db.Conn`）既显式关闭也登记 `t.Cleanup`，保证 `Fatalf` 之后不会占满连接池。
- 子测试返回前 goroutine 必须全部退出；goroutine 内只用 `t.Errorf`，不调用 `t.Fatalf`。
- 所有 `*sql.Rows` 都要关闭；遗留的行会占住连接池。
- 每个阶段结束时发 `mode` 与 `status`；带用例计数的阶段另发 `cases_total` 与 `cases_passed`（阶段 1 是 `queries_total` 与 `queries_passed`），供总览表与闸门使用。指标名一律引用 `report` 包里的常量。

## 13. 与计划的偏离及未覆盖范围

- **回表形态**：计划写的是字面 `UNWIND`，实现改用 `IN` 列表（理由见第 4 节）。两种形态的执行计划都已记录在验证报告 7.3 节。
- **崩溃恢复未验证**：清单第 6 项要求“模拟进程中断”。套件覆盖的是事务内故障注入后的回滚；进程被 `SIGKILL` 或断电时的 WAL 崩溃恢复不在覆盖范围内，落地前需补 `kill -9` 注入测试。
- **混合召回的语料规模**：阶段 7 的混合召回跑在 8,000 条向量上，阶段 4 的 10 万条是独立的向量库；两者的延迟不可直接比较，也不能外推。
- **性能数字来自单机**：全部数字来自一台 Apple M4 Pro（14 逻辑核）上的一次全量运行。
- **静态检查**：仓库没有配置 lint，套件以 `go vet` 与 `gofmt` 为准。

## 14. 若要落地：从验证结论导出的约束

验证报告第 10、11 节给出完整的落地条件，这里列出对设计影响最大的几条：

1. **写入只走 Path B**：五个存储的一致写入必须在一条 `BEGIN IMMEDIATE` 事务里用原生 SQL 完成，不使用 `fts.Index` / `vec.Table` 的写方法。
2. **自定义中文分词器必须非重叠**。
3. **Cypher 只用于只读查询**，且限定在阶段 2 验证过的范围内；变长路径要设锚点，并对 `MaxPathTraversals` 的静默截断做防护（关闭上限或重跑比对）。
4. **高频过滤的属性提升为带索引的列**。
5. **读写混跑要配合定期的 `wal_checkpoint(TRUNCATE)`**：读延迟随两次 WAL 重置之间的写入提交数上升。
6. **容量按读路径吞吐峰值规划**：并发只读的吞吐不随核数线性增长。
7. **回表查询按 ID 列表驱动**，并用 `OPTIONAL MATCH` 保留没有文档的块。
