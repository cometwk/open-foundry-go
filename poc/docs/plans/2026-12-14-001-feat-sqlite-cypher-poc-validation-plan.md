---
title: SQLite Cypher + Gosqlite PoC Validation Suite - Plan
type: feat
date: 2026-12-14
topic: sqlite-cypher-poc-validation
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: ce-brainstorm
execution: code
deepened: 2026-12-14
---

# SQLite Cypher + Gosqlite PoC Validation Suite - Plan

## Goal Capsule

- **Objective:** 在独立模块 `poc/` 内构建按顺序执行的 Go 测试与基准验证套件，完成 `poc/docs/poc.md` 第 6 节的 7 项验证并产出一份包含实测指标的验证报告，为是否采用 `cypher-sql-go` + `gosqlite` 作为内嵌式图查询运行时提供 Go/No-Go 依据。
- **Product Authority:** `poc/docs/poc.md`（架构定位、表结构约束与第 6 节 7 项验证清单）及本轮需求确认结果。
- **Open Blockers:** None.
- **Execution Profile:** 独立 Go 模块 `poc/`（`CGO_ENABLED=0`），测试/基准套件驱动；先落共享底座（U1），再并行实现 Stages 1–4（U2–U5），顺序收口 Stages 5–7（U6–U8），最后通过报告生成器（U9）消费全量实测日志输出 `poc/docs/poc-validation-report.md`。
- **Stop Conditions:** 严禁修改 `poc/` 与本计划文档之外的任何仓库代码或 `go.work`；若上游库（`gosqlite.org`、`cypher-sql-go`、`gse`）在 `CGO_ENABLED=0` 下存在编译或运行时硬阻塞，须停止并上报而非静默更换第三方图数据库。
- **Tail Ownership:** 实现完成后运行快/全两档验证并生成实测报告；分支/PR 策略遵循仓库习惯与用户指令。

---

## Product Contract

Product Contract preservation: R1–R13 与 AE1–AE4 原文保持不变；原「Deferred to Planning」四问已在规划阶段解决并原地改写（见 Outstanding Questions 与 Planning Contract 各 KTD）。

### Summary

在 `poc/` 独立 Go 模块中构建一套可独立复现、按 7 阶段组织的 Go 测试与基准测试套件，系统验证 `vmikhailov/cypher-sql-go` 与 `gosqlite` 在单 SQLite 文件下的图查询、纯 Go 中文 FTS5、10 万级向量检索、RRF 混合召回、多索引事务一致性及多跳并发性能。套件执行后输出一份含实测数据与结论矩阵的验证报告存于 `poc/docs/`，用于嵌入式图运行时技术路线决策。

### Problem Frame

当前需要评估一套零独立服务、零 CGO、单 SQLite 文件持久化的内嵌 Go 图查询与混合检索运行时，以替代 FalkorDB 承担 10 万节点规模的 GraphRAG 底层存储与检索。仓库中 `extmp/graphdb/main.go` 仅验证了 `cypher-sql-go` 搭配 `modernc.org/sqlite` 的基础只读图查询，尚未验证 `gosqlite` 的驱动兼容性、`sqlite-vec` 在 10 万×1024 维下的真实耗时与内存占用、纯 Go 自定义中文 FTS5 分词器在连接池下的稳定性，以及 `nodes`/`edges`/FTS/向量跨表写入能否共享事务边界。在投入完整 GraphRAG 开发前，必须用可复现的实测证据暴露边界条件与失败模式。

### Key Decisions

- **测试/基准套件为主的交付形态：** 以 Go 测试与基准测试承载全部 7 项验证，不另建独立 `main` 演示程序，以保证每项验证可单独运行、参数可复现且基准数据可直接沉淀进报告。`poc/docs/poc.md` 提到的 `Document -> Chunk -> Topic` 场景保留为统一测试夹具。
- **中文 FTS5 直接采用纯 Go jieba 分词：** 第 3 项验证跳过最小 bigram 过渡方案，直接接入纯 Go 实现的 jieba 系词典分词器注册为自定义 FTS5 Tokenizer，零 CGO；测试须能区分“自定义 Tokenizer 注册/连接池生效失败”与“分词库切词结果缺陷”两类故障。
- **合成向量配暴力精确 KNN 作为 Recall@10 基准：** 第 4 项向量检索使用确定性种子生成的 10 万条 1024 维合成向量，并以暴力精确 KNN 计算的 Top-10 作为 ground truth，避免引入外部 embedding 服务或模型依赖。
- **注入式故障点模拟进程中断与回滚：** 第 6 项事务一致性在套件内通过可注入故障点（跨表写入中途触发中断或强制中止事务后重开校验）验证原子性与回滚恢复，不引入操作系统级子进程强杀框架。
- **严守 `poc/` 模块边界：** 全部 PoC 代码、测试夹具与验证报告仅落在 `poc/` 目录内，不接入根 `go.work`，不修改 `runtime/`、`workspace/` 或仓库内其他已有代码。

```mermaid
flowchart TB
  S1[1. SQLite 兼容性\ngosqlite + cypher-sql-go] --> S2[2. Cypher 覆盖矩阵\nMATCH/WITH/变长/聚合等]
  S1 --> S3[3. FTS5 中文\n纯 Go jieba 自定义 Tokenizer]
  S1 --> S4[4. 向量检索\n10万 x 1024维 Recall/延迟/内存]
  S3 --> S5[5. 混合检索\nFTS + Vector + RRF + search_mapping]
  S4 --> S5
  S2 --> S5
  S5 --> S6[6. 事务一致性\nnodes/edges/FTS/vec 故障注入与回滚]
  S6 --> S7[7. 综合性能\n1/2/3/5-hop 过滤 混合召回 并发读]
  S7 --> RPT[poc/docs 验证报告\n实测数据与 Go/No-Go 结论]
```

### Requirements

**模块隔离与基础数据模型**

- R1. 全部 PoC 代码、依赖与验证报告位于 `poc/` 独立 Go 模块内，零 CGO 构建且不修改 `go.work` 或仓库内 `poc/` 以外的任何文件。
- R2. 验证套件在单个 SQLite 数据库文件内建立 `nodes`、`edges` 与 `search_mapping` 三张基础表及对应 FTS5、向量索引，并以 `Document -> Chunk -> Topic` 三类节点及其关系作为核心测试夹具。
- R3. 7 项验证各自对应独立可运行的测试或基准入口，支持按清单顺序全量执行，也支持单项独立运行以便复现与排查。

**阶段 1–2：SQLite 兼容性与 Cypher 覆盖**

- R4. 阶段 1 验证使用 `gosqlite` 初始化 `nodes`、`edges` 表及写入数据后，`cypher-sql-go` 编译生成的 SQL 与绑定参数可直接在该数据库连接上执行并返回预期结果。
- R5. 阶段 2 系统测试 `MATCH`、`OPTIONAL MATCH`、`WITH`、`UNWIND`、变长路径（含多跳上限行为）、聚合函数、`EXISTS` 及 Pattern Comprehension 八类 Cypher 特性，并逐项记录通过、受限或不支持的具体现象。

**阶段 3–5：中文 FTS5、向量检索与 RRF 混合召回**

- R6. 阶段 3 将纯 Go jieba 分词器注册为 `gosqlite` 自定义 FTS5 Tokenizer，验证中文词语切分、短语查询、BM25 排序、文档更新/删除同步，以及连接池多连接场景下 Tokenizer 的可用性。
- R7. 阶段 3 的测试断言将“自定义 Tokenizer 在单连接/连接池注册与生效”和“jieba 词典分词准确度”分离报告，以定位失败根因。
- R8. 阶段 4 构建 10 万条 1024 维确定性合成向量，测量批量写入与检索阶段的 Recall@10（对比暴力精确 KNN ground truth）、查询 P50/P95/P99 延迟以及进程内存占用。
- R9. 阶段 5 贯通 FTS5 中文检索、向量 KNN 检索与 `gosqlite` RRF 融合，验证融合后的 `search_id` 经 `search_mapping` 准确映射回图节点 ID，并能无缝衔接 Cypher 图查询取回关联 `Document`/`Chunk`/`Topic` 上下文。

**阶段 6–7：事务一致性与综合性能**

- R10. 阶段 6 验证单次逻辑写入同步更新 `nodes`、`edges`、`search_mapping`、FTS5 与向量索引时的事务边界，确认 typed API 能否加入调用方持有的 `sql.Tx`（若不支持则实测并记录原始 SQL 或补偿方案的行为边界）。
- R11. 阶段 6 在多索引写入的关键中间步骤注入故障并触发回滚，验证回滚后五类存储介质状态完全一致，无孤立节点、幽灵映射或残留索引项。
- R12. 阶段 7 测量 1-hop、2-hop、3-hop、5-hop 图遍历、带属性过滤查询、端到端混合召回以及多 goroutine 并发读取的延迟分布（P50/P95/P99）与错误率。

**验证报告产出**

- R13. 全部 7 项验证完成后，在 `poc/docs/` 下产出一份基于真实运行输出的验证报告，包含 7/7 清单状态、Cypher 覆盖矩阵、各项量化指标、已暴露的限制/风险及明确的 Go/No-Go 建议。

### Acceptance Examples

- AE1. 中文 FTS5 连接池注册与故障归因
  - **Covers:** R6, R7
  - **Given:** 使用启用连接池（多连接并发）的 `gosqlite` 数据库并注册纯 Go jieba 自定义 FTS5 Tokenizer。
  - **When:** 写入中文 `Chunk` 文本，在多连接上交替执行词项查询、短语查询、内容更新和删除操作。
  - **Then:** 所有连接均可正常识别自定义 Tokenizer（无 `no such tokenizer` 错误），更新后旧词不再命中、新词命中，删除后记录清零；若任一步失败，测试输出明确区分是 Tokenizer 注册机制问题还是分词器切词行为问题。

- AE2. 10 万级向量 Recall@10 与资源度量
  - **Covers:** R8
  - **Given:** 单 SQLite 文件中已写入 10 万条 1024 维确定性合成向量，并准备固定查询向量集及其暴力精确 KNN Top-10 基准结果。
  - **When:** 执行批量 KNN 查询基准并采集耗时样本与内存统计。
  - **Then:** 输出实测 Recall@10、P50/P95/P99 查询延迟及内存占用数值，且同一随机种子下重复运行指标稳定可复现。

- AE3. 混合检索 ID 映射与图回查贯通
  - **Covers:** R2, R9
  - **Given:** 图中存在关联的 `Document -> Chunk -> Topic` 节点，每个 `Chunk` 在 `search_mapping`、FTS5 和向量表中使用一致的 `search_id`。
  - **When:** 输入同时命中关键词与语义向量的查询，先分别取向量与 FTS5 Top-K，再经 RRF 融合并将结果 ID 映射为图节点执行 Cypher 查询。
  - **Then:** 双路共同命中的 `Chunk` 排名提升符合 RRF 规律，所有返回的 `search_id` 均无丢失或错位地解析为对应 `Chunk` 及其关联 `Document`/`Topic`。

- AE4. 多索引写入中途故障注入与一致性校验
  - **Covers:** R10, R11
  - **Given:** 已存在初始一致状态的数据集，开启一次新增或更新 `Chunk`（涉及 `nodes`、`edges`、`search_mapping`、FTS5、向量表）的写入操作。
  - **When:** 在写入完成部分表/索引后于注入故障点中止流程并执行回滚，随后重新查询全部五类存储。
  - **Then:** 校验程序确认五类存储回到操作前一致状态（若 typed API 无法共享 `sql.Tx`，则明确暴露不一致点并在报告中记录替代事务方案的验证结果）。

### Success Criteria

- 7 项验证清单（`poc/docs/poc.md` 第 6 节 `0/7`）全部有对应的自动化测试/基准实现与真实运行记录，达到 `7/7` 实测覆盖（允许某项实测结果为“受限/不通过”，前提是现象、根因与规避边界被完整记录）。
- 验证报告中包含可追溯的命令与实测数据：Cypher 8 类特性逐项结果表、10 万×1024 维 Recall@10 与 P50/P95/P99 及内存数值、多索引事务边界实测结论、1/2/3/5-hop 与并发读延迟数据。
- 整个套件在关闭 CGO（`CGO_ENABLED=0`）条件下可编译并通过非预期错误校验。

### Scope Boundaries

- **不在本 PoC 范围内：** 完整 GraphRAG 业务流水线（文档切块、LLM 调用、真实 embedding 模型接入）、与 `runtime/` 或 `workspace/` 的代码集成、将 `poc/` 纳入根 `go.work`、生产级异步索引补偿队列或分布式部署方案、以及操作系统级子进程 `SIGKILL` 崩溃测试框架。
- **不引入第三套图数据库：** 按 `poc/docs/poc.md` 结论，本 PoC 仅聚焦验证 `cypher-sql-go` + `gosqlite` 组合，不横向对比 Neo4j/FalkorDB/其他嵌入式图库。

### Dependencies and Assumptions

- **外部依赖：** 依赖公开 Go 模块 `github.com/vmikhailov/cypher-sql-go`、`gosqlite`（`github.com/go-again/sqlite` / `gosqlite.org`）以及一个纯 Go、零 CGO 的 jieba 中文分词库；均需支持 `poc/go.mod` 当前声明的 Go 1.26.4 工具链环境。
- **单机资源假设：** 10 万条 1024 维 `float32` 向量原始体积约 400 MB，假设本地运行机器具备充足内存与磁盘空间承载数据构建、精确 ground truth 计算及索引加载。
- **只读 Cypher 假设：** 基于 `poc/docs/poc.md` 定位，图写入通过 SQL / Go 层执行，Cypher 仅覆盖读查询；不要求验证 `CREATE`/`MERGE`/`SET`/`DELETE` 等 Cypher 写语法。
- **FTS5 现有足迹区分：** 仓库内 `runtime/obda/planner_test.go` 及 OBDA 设计文档中已存在面向 OBDA SQLite 存储的 FTS5 引用，与本 PoC 的 `gosqlite` + GraphRAG 验证无依赖关系。

### Outstanding Questions

**Resolve Before Planning**

None.

**Deferred to Planning**（已全部在规划阶段解决）

- 纯 Go jieba 选型 → `github.com/go-ego/gse v1.3.3`（KTD-1）。
- `gosqlite` 事务边界 → 源码核验证实 `fts`/`vec` typed 写入 API 仅接受 `*sql.DB` 且分词器接口封闭；采用「原始 SQL 单 `sql.Tx` 原子路径 + typed API 边界实证」双路径（KTD-3、KTD-6，U7）。
- 10 万向量基准门控 → `POC_FULL=1` 环境变量触发全量档，默认 1k 冒烟（KTD-7）。
- 拓扑参数与报告模板 → 扇出按 `MaxPathTraversals=50000` 安全边界设计并以探顶记录截断（KTD-8，U8）；报告结构与命名由 U9 生成器固定为 `poc/docs/poc-validation-report.md`。

### Sources and Research

- `poc/docs/poc.md` — 方案评估原文、三表加双索引 schema 设计（第 4 节）、`sql.Tx` 事务边界风险点及第 6 节 7 项 PoC 验证清单。
- `poc/go.mod` — 独立 PoC 模块声明（`module github.com/openfoundry/poc`，`go 1.26.4`）。
- `extmp/graphdb/main.go` 与 `extmp/go.mod` — 仓库内既有的 `cypher-sql-go v0.3.4` + `modernc.org/sqlite` 示例，提供了 `nodes`/`edges` DDL 与 `cyphersql.Compile` 用法参考。
- `go.work` — 根工作区配置（当前仅包含 `./agent`、`./cel-evaluator`、`./extmp`、`./lib`、`./runtime`，未包含 `./poc`）。
- `CLAUDE.md` — 仓库当前约束（提示不修改 `workspace/*` 之外既有代码，支持将本 PoC 严格隔离在 `poc/` 内）。
- 上游权威源码核验：`gosqlite.org@v0.14.0`（`github.com/go-again/sqlite`）、`github.com/vmikhailov/cypher-sql-go@v0.6.0`、`github.com/go-ego/gse@v1.3.3`。

---

## Planning Contract

### Key Technical Decisions

- KTD-1. **纯 Go 中文分词库选定 `github.com/go-ego/gse v1.3.3`：** 在纯 Go jieba 系候选库中，仅 `gse` 同时满足零 CGO、Apache-2.0 许可证、近月持续维护、极简纯 Go 依赖面与内置 `//go:embed` 词典（离线运行测试无需外部词典文件）。`yanyiwu/gojieba` 强依赖 CGO 被排除，`wangbin/jiebago` 停更且无 `go.mod`，`fumiama/jieba` 为 AGPL-3.0 且拉入 `bleve`/`bbolt`。
- KTD-2. **`gse` 采用单次冻结实例 + 非重叠精确模式接入 FTS5：** `gse.Segmenter` 无内部锁，须在启动阶段通过 `sync.Once` 加载词典并冻结所有选项，之后跨连接池只读共享并通过 `-race` 验证。源码核验显示 `gosqlite.org` 的 `FTS5Tokenizer.Tokenize` 回调将 FTS5 flags 硬编码为 `0`（不暴露 `FTS5_TOKEN_COLOCATED`），重叠子词会推进内部词位并破坏短语邻接查询；因此默认采用非重叠精确切分以 UTF-8 字节起止偏移输出 token，并将“不支持同位词标记”如实记录为报告中的一项技术边界。
- KTD-3. **自定义 FTS5 Tokenizer 通过全局 `RegisterAutoHook` + 原始 FTS5 DDL 挂载：** `gosqlite.org/fts` 将 `fts.Tokenizer` 接口封闭于 4 种内置分词器，不能通过 `fts.New` 注册自定义分词器。所有连接池测试必须在首次 `OpenWAL` 前由包级初始化（`sync.Once`）调用 `sqlite.RegisterAutoHook` 向每条新物理连接注册 `jieba` 分词器并施加连接级 PRAGMA，以原始 SQL 创建标准含内容（contentful）FTS5 表（`USING fts5(..., tokenize='jieba')`，显式以 `rowid = search_id` 对齐）并用显式 `DELETE` + `INSERT`（而非 `INSERT OR REPLACE`）完成更新，确保任何单阶段 `-run` 执行与多连接并发下均不出现 `no such tokenizer` 或倒排残影。
- KTD-4. **`cypher-sql-go` 锁定最新 `v0.6.0` 并以 `NamedArgs()` 绑定参数：** 较 `extmp/go.mod` 中的 `v0.3.4`，`v0.6.0` 补齐了 `UNWIND`、`UNION`、多段 `WITH`、`shortestPath` 与 `NodePromotedProps`，直接覆盖阶段 2 与阶段 7 需求。`v0.6.0` 将 Cypher `$param` 编译为 SQLite `@param`（非 `:param` 或 `?`），统一经 `CompiledQuery.NamedArgs()` 绑定；无 `ORDER BY` 的返回行按集合断言，避免排序非确定性假失败。
- KTD-5. **`gosqlite` 锁定 vanity 模块 `gosqlite.org v0.14.0`、覆盖索引与严格引用约束：** 必须通过 `gosqlite.org`（而非 `github.com/go-again/sqlite`）导入，底层经 `modernc.org/sqlite` 实现零 CGO。所有用例均在 `t.TempDir()` 下创建独立文件库（WAL + `busy_timeout=5000` + `foreign_keys=ON` 通过 DSN 与 AutoHook 施加到每条物理连接）并在 `t.Cleanup` 关闭，禁止在连接池上使用共享 `:memory:`。DDL 声明 `edges(from_id, to_id)` 与 `search_mapping(node_id)` 的 `ON DELETE RESTRICT` 外键（禁止 `CASCADE` 导致虚拟表静默孤儿）、`search_mapping(search_id INTEGER PRIMARY KEY AUTOINCREMENT)` 防止删除后 ID 复用引发跨 Chunk 串台，并建立覆盖复合索引 `edges(from_id, kind, to_id)`、`edges(to_id, kind, from_id)` 及 `nodes(kind, <promoted_col>)`。
- KTD-6. **阶段 6 采用双路径（含 A1/A2 子路径）事务验证、`BEGIN IMMEDIATE` 与编排层故障注入：** 源码核验确认 `gosqlite.org/fts` 与 `gosqlite.org/vec` 均仅接受 `*sql.DB`（内部自启事务），无法加入调用方的 `*sql.Tx`；且 SQLite WAL 全局仅允许一个活跃写事务，`vec0` 不支持 `INSERT OR REPLACE`。因此阶段 6 拆为：（a）**Path A1（交错自锁）** 在独立短超时库（`busy_timeout=100` ms、2 连接、500 ms 上下文截止）中证明持写锁的 `*sql.Tx` 内调用 typed API 会快速触发 `SQLITE_BUSY` 自死锁；（b）**Path A2（串行事务外漂移）** 在调用方事务外顺序执行 typed 写入，实证未提交前提前可见窗口及回滚/中途失败后残留孤立索引；（c）**Path B（单 `*sql.Tx` 原始 SQL 原子路径）** 以 `BEGIN IMMEDIATE`（避免延迟事务 SHARED→RESERVED 升级绕过 `busy_timeout`）将五类存储纳入同一事务，通过 Go 写入编排层故障钩子（不注册额外 `database/sql` 驱动）覆盖 Create/Update/Delete 全链路中间故障点，并在关闭重开后执行五维一致性审计。
- KTD-7. **双档规模门控、单源指标流与防跳过报告校验：** 遵循仓库 `env + t.Skip` 惯例，以 `POC_FULL=1` 门控 10 万×1024 维向量基准与全量性能压测，默认档执行 1 千向量/小规模图冒烟以保证日常 `go test ./...` 秒级反馈。G4（`TestStage*`）作为全部 `POCMETRIC|stage|name|value` 指标的唯一权威数据源；G5（`BenchmarkStage*`）仅输出标准 Go 基准统计（不发射 `POCMETRIC`），并支持通过可选 `POC_VECTOR_DB` 复用 G4 持久化向量库避免重复构建 10 万向量；报告生成器（G6）消费 G4 日志（可选附带 G5 基准附录），若检测到任一阶段缺失全量指标或包含跳过标记则硬失败拒绝产出 Go/No-Go 结论。
- KTD-8. **向量与图性能度量口径固定化：** 阶段 4 合成向量存于单块扁平 `[]float32` 且生成时预归一化为单位向量（精确 Cosine ground truth 退化为纯点积免开方），建库与计算精确基准后显式释放内存并执行 `runtime.GC()`，分三个检查点（建库峰值 / 释放后基线 / 查询峰值）记录 `MemStats` 堆与进程 RSS；同时固定并记录 `vec0` 的 `chunk_size`、`PRAGMA cache_size`、`PRAGMA synchronous=NORMAL`（批量载入期），区分冷查询（重开后首 1–3 次）与热查询（丢弃 5 次预热后的 50–100 次采样）。阶段 7 固定全量图规模为 1,000 `Document` + 8,000 `Chunk` + 1,000 `Topic`（共 10,000 节点，5-hop 链路平均出度控制在 3–4 使路径行数远低于 `MaxPathTraversals=50000`，每次采样断言非空且无截断），建库后执行 `ANALYZE`，属性过滤固定 1%–5% 选择率并区分 Cypher 编译耗时与 SQL 执行耗时，并发压测设置 `SetMaxOpenConns >= 32` 且报告显式标明阶段 7 混合召回语料规模（8,000 向量）与阶段 4（100,000 向量）的区别，性能包统一 `-p 1` 串行隔离。
- KTD-9. **测试断言风格采用标准库 `testing`：** 对齐 `runtime/` 与 `workspace/runtime/` 惯例，仅使用 Go 标准库 `testing`，不引入 `testify` 以最小化 `poc/go.mod` 依赖面。

### High-Level Technical Design

单 SQLite 文件内五类存储对象、外部依赖边界与读写通道分工如下：

```mermaid
flowchart TB
  subgraph GoHarness[poc Go Test & Benchmark Suite - CGO_ENABLED=0]
    G[gse v1.3.3 Frozen Segmenter\nExact Non-Overlapping UTF-8 Spans]
    CS[cypher-sql-go v0.6.0\nRead-Only Compiler -> @param NamedArgs]
    FUS[gosqlite.org/fusion\nPure-Go RRF k=60]
    WR[Multi-Store Writer + Fault Hook\nDual Path: Typed API vs Single sql.Tx Raw SQL]
    RPT[poc/cmd/genreport\nPOCMETRIC Parser + Completeness Gate]
  end

  subgraph Driver[gosqlite.org v0.14.0 - WAL + busy_timeout=5s]
    AH[RegisterAutoHook -> RegisterFTS5Tokenizer jieba]
    VE[Blank Import gosqlite.org/vec -> sqlite-vec Auto Extension]
  end

  subgraph SQLiteFile[Single SQLite DB File in t.TempDir]
    N[(nodes\nid, kind, properties\n+ optional promoted col)]
    E[(edges\nfrom_id, to_id, kind, properties)]
    M[(search_mapping\nsearch_id <-> node_id)]
    F[(chunk_fts\nFTS5 tokenize=jieba)]
    V[(chunk_vectors\nvec0 float 1024 cosine)]
  end

  G --> AH
  AH --> F
  VE --> V
  CS --> N
  CS --> E
  WR --> N
  WR --> E
  WR --> M
  WR --> F
  WR --> V
  F --> FUS
  V --> FUS
  FUS --> M
  M --> CS
  GoHarness --> RPT
```

阶段 6（事务一致性与故障注入）的双路径行为边界与回滚校验流程：

```mermaid
flowchart TB
  Start[Begin Multi-Store Chunk Write\nnodes + edges + search_mapping + FTS5 + vec0] --> Split{Execution Path}

  Split -->|Path A1: Typed API\nInterleaved in Open Tx| A1[Caller tx holds WAL write lock\nTyped API on *sql.DB waits on conn 2]
  A1 --> A1E[Short busy_timeout=100ms + 500ms ctx\nAsserts Fast SQLITE_BUSY Self-Deadlock]

  Split -->|Path A2: Typed API\nSequential Outside Tx| A2[Typed FTS/vec commits on *sql.DB\nSeparate from caller tx]
  A2 --> A2E[Inject Fault / Rollback\nAsserts Premature Visibility & Orphan Drift]

  Split -->|Path B: Single sql.Tx\nBEGIN IMMEDIATE + Raw SQL| B1[Single tx: nodes/edges/search_mapping\n+ Raw FTS5 DELETE+INSERT + Raw vec0]
  B1 --> B2[Inject Fault on Create / Update / Delete\nTrigger tx.Rollback]
  B2 --> B3[Close & Reopen DB -> 5-Check Auditor\nID Bijection + FK + Live Probe + Integrity + Snapshot Diff]
```

### Output Structure

`poc/` 独立模块预期目录结构（不改动 `poc/` 以外任何代码文件）：

```text
poc/
├── go.mod
├── go.sum
├── docs/
│   ├── poc.md                          # 既有评估原文（只读参考）
│   └── poc-validation-report.md        # U9 消费全量实测输出生成的最终报告
├── internal/
│   ├── harness/
│   │   ├── db.go                       # WAL 临时库、AutoHook/gse 初始化、5 表 DDL
│   │   ├── fixture.go                  # Document -> Chunk -> Topic 夹具与确定性数据集
│   │   ├── metrics.go                  # POCMETRIC 输出、P50/P95/P99、内存与环境指纹
│   │   └── harness_test.go             # U1 底座单测
│   ├── store/
│   │   ├── writer.go                   # 双路径多索引写入器（支持故障钩子）与 5 存储一致性校验器
│   │   └── search.go                   # 原始 FTS5/vec0 查询与 RRF + Cypher 混合召回编排
│   └── report/
│       ├── parser.go                   # POCMETRIC 解析与全量完备性校验
│       ├── render.go                   # Markdown 报告渲染器与 Go/No-Go 汇总
│       └── report_test.go              # U9 解析、缺项拒签与渲染单测
├── cmd/
│   └── genreport/
│       └── main.go                     # 管道/文件日志转 poc-validation-report.md 的小型 CLI
├── stage1_compat_test.go               # U2 阶段 1：SQLite 兼容性与参数绑定
├── stage2_cypher_test.go               # U3 阶段 2：Cypher 8 类特性覆盖矩阵
├── stage3_fts_test.go                  # U4 阶段 3：纯 Go jieba FTS5 与连接池
├── stage4_vector_test.go               # U5 阶段 4：向量召回、延迟与内存（含 10 万档）
├── stage5_hybrid_test.go               # U6 阶段 5：FTS + Vector + RRF + 图回查
├── stage6_tx_test.go                   # U7 阶段 6：双路径事务一致性与故障注入
└── stage7_perf_test.go                 # U8 阶段 7：多跳、过滤对比、混合召回与并发读性能
```

### System-Wide Impact and Risks

- **依赖拉取与本地代理风险：** 本地 Go 环境配置了 `GOPROXY=https://goproxy.cn,direct`，且 `gosqlite.org` 为 vanity 域名，当前不在本机模块缓存中。缓解：U1 首步校验 `go get gosqlite.org@v0.14.0 github.com/vmikhailov/cypher-sql-go@v0.6.0 github.com/go-ego/gse@v1.3.3`，如遇代理同步延迟可按需回退直连拉取，并在 `poc/go.sum` 完整锁定校验和。
- **驱动注册与连接池污染风险：** `gosqlite.org` 注册全局驱动 `sqlite`/`sqlite3`，`RegisterAutoHook` 挂载于全局单例驱动。缓解：严禁在 `poc/go.mod` 引入其他注册同名驱动的 SQLite 库；不包自定义 `database/sql` 驱动做故障注入；所有测试通过 `sync.Once` 幂等注册全局 `jieba` AutoHook，并各自使用隔离的 `t.TempDir()` 文件库。
- **10 万×1024 维内存与 WAL 膨胀风险：** 10 万条 `float32` 向量原数据约 400 MB，加上 SQLite 页缓存、WAL 文件及精确 ground truth 内存副本，峰值内存可达 1.5–2 GB。缓解：批量提交写入（每 2000–5000 条提交一次并触发 `PRAGMA wal_checkpoint(TRUNCATE)`），单次进程内复用基准夹具，并固定查询集为 50–100 条向量。
- **操作系统级崩溃（`SIGKILL`）未覆盖残余风险：** 按头脑风暴范围，阶段 6 采用进程内注入式故障点与事务回滚/重开校验，不涵盖内核掉电或 `SIGKILL` 后的半写 WAL 回放。缓解：U9 生成的验证报告在“事务一致性结论与局限”章节显式披露该残余风险，避免误读为硬件掉电验证。
- **`extmp/` 不可作为正式代码依赖：** 仓库根 `.gitignore` 忽略 `extmp`，`extmp/graphdb/main.go` 仅作为历史 API 参考，不引用、不修改。

### Implementation Constraints and Deferred Unknowns

- **实现期探索项（不预先臆断，以实际运行结果为准）：**
  - `cypher-sql-go v0.6.0` 在 8 类特性组合（如嵌套 `OPTIONAL MATCH` + 聚合、Pattern Comprehension 与多段 `WITH` 边界场景）上的精确通过/受限清单，由 U3 实跑填充并记录实际生成 SQL 与报错信息。
  - `gosqlite.org/fts` 的 `fts.Open` 能否直接只读查询原始建表的 `tokenize='jieba'` FTS5 表，以及原始 FTS5 `bm25()` 与 `snippet()` 在 `gse` 偏移下的实测行为，由 U4 实跑验证（默认走原始 SQL `MATCH`/`bm25` 兜底，不阻塞测试）。
  - 10 万×1024 维 `sqlite-vec` 暴力扫描在当前硬件上的真实 P50/P95/P99 延迟、批量写入速率及内存水位，以及 JSON 提取 vs `NodePromotedProps` 提升列在阶段 7 中的真实加速比，均以 U5/U8 全量实测数据为准，不在计划阶段预填数值。
  - `sqlite-vec` `vec0` 在事务回滚后是否出现表锁滞留或虚拟表内部缓存残留，由 U7 关闭重开数据库后实测核验。

---

## Implementation Units

### U1. Module Dependencies, Shared SQLite Harness, and Metrics Emitter

- **Goal:** 初始化 `poc/` 独立 Go 模块依赖，并提供零 CGO 可复用的 WAL 临时数据库底座、全局 `gse` 自定义 FTS5 Tokenizer 注册钩子、五表 DDL、`Document -> Chunk -> Topic` 夹具工厂、规模门控与结构化指标输出工具。
- **Requirements:** R1, R2, R3
- **Dependencies:** None
- **Files:**
  - `poc/go.mod` (modify)
  - `poc/go.sum` (create)
  - `poc/internal/harness/db.go` (create)
  - `poc/internal/harness/fixture.go` (create)
  - `poc/internal/harness/metrics.go` (create)
  - `poc/internal/harness/harness_test.go` (create)
- **Approach:** 在 `poc/go.mod` 固定 `gosqlite.org v0.14.0`、`github.com/vmikhailov/cypher-sql-go v0.6.0`、`github.com/go-ego/gse v1.3.3`；通过 `sync.Once` 初始化单个冻结的 `*gse.Segmenter`（加载内嵌中文词典）并调用 `sqlite.RegisterAutoHook` 向每条连接注册 `jieba` FTS5 分词器（使用非重叠精确切分输出 UTF-8 字节起止位置）并施加连接级 PRAGMA（`foreign_keys=ON`、`busy_timeout=5000`），同时 blank import `gosqlite.org/vec`。提供在 `t.TempDir()` 下打开 WAL 数据库的构造器（支持按需覆盖 `busy_timeout` 与 `cache_size`，注册 `t.Cleanup` 关闭），建表函数创建带 `ON DELETE RESTRICT` 外键的 `edges`/`search_mapping`（`search_id INTEGER PRIMARY KEY AUTOINCREMENT`）、覆盖复合索引 `edges(from_id, kind, to_id)` / `edges(to_id, kind, from_id)` / `nodes(kind, <promoted_col>)`、标准含内容 FTS5（`tokenize='jieba'`）与可配 `chunk_size` 的 `vec0`（`float[dim] distance=cosine`）。实现 `POC_FULL=1` 判定函数、延迟分位数（P50/P95/P99）计算、GC 后堆与进程 RSS 采样、环境指纹收集及 `POCMETRIC|stage|name|value` 格式化输出。
- **Execution note:** 先完成 `go mod tidy` 与 `CGO_ENABLED=0` 构建冒烟，确认外部依赖与 `gse` 内嵌词典离线加载无阻塞后再展开后续阶段。
- **Patterns to follow:** 复用 `docs/plans/2026-08-21-001-feat-obda-sqlite-storage-provider-plan.md` 中的 `t.TempDir()` 文件库与 `busy_timeout=5000` 惯例，以及 `runtime/` 纯标准库 `testing` 与环境变量门控模式；参考 `extmp/graphdb/main.go` 的 `nodes`/`edges` 基础列定义。
- **Test scenarios:**
  - **Happy path:** 打开临时 WAL 数据库后校验 `PRAGMA journal_mode` 为 `wal`，并在全部并发连接池槽位（4 条物理连接）上逐一校验 `PRAGMA foreign_keys=1`、`PRAGMA busy_timeout=5000`、`jieba` 分词器与 `vec0` 模块生效，且五张表/虚拟表可装载默认 `Document -> Chunk -> Topic` 夹具。
  - **Edge cases:** 验证 `ON DELETE RESTRICT` 阻止直接删除仍被 `edges` 或 `search_mapping` 引用的节点；验证删除 `search_mapping` 记录后新增 `search_id` 单调递增不复用旧 ID；重复调用初始化函数保持幂等不 panic。
  - **Error and failure paths:** 校验 `POC_FULL` 未设置或为 `0` 时返回冒烟模式、为 `1` 时返回全量模式；分位数函数对空切片返回明确错误或零值边界保护。
  - **Integration:** 同一进程内并行开启两个不同 `t.TempDir()` 文件库，写入互不干扰且 `t.Cleanup` 后无句柄泄漏。
- **Verification:** `poc/internal/harness` 所有单测在 `CGO_ENABLED=0` 下编译并通过，且在 `-race` 竞态检查下无数据竞争，不引入任何 `poc/` 以外文件变更。

### U2. Stage 1 SQLite Compatibility and Parameter Binding Suite

- **Goal:** 验证 `gosqlite` 与 `cypher-sql-go v0.6.0` 在同一 SQLite 数据库连接上的端到端兼容性、参数绑定语义与基础图读写能力。
- **Requirements:** R3, R4
- **Dependencies:** U1
- **Files:**
  - `poc/stage1_compat_test.go` (create)
- **Approach:** 基于 U1 夹具写入 `Document -> Chunk -> Topic` 节点与关系（JSON 属性），调用 `cypher-sql-go` 编译带与不带 `$param` 的查询，记录生成的 SQL，使用 `CompiledQuery.NamedArgs()` 在 `gosqlite` 连接上执行并断言精确结果。覆盖命名参数复用（同一 `$param` 在查询多处出现）、数值/字符串/布尔/列表参数类型，以及空结果集与错误 Cypher 语法的编译期报错。输出阶段 1 的 `POCMETRIC` 记录。
- **Patterns to follow:** 借鉴 `docs/solutions/design-patterns/mysql-fulltext-search-and-eq-only-filter.md` 对重复参数绑定错位导致静默零命中的防护思路，同时断言非空结果集与精确节点 ID。
- **Test scenarios:**
  - **Happy path:** 执行 `MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk)-[:ABOUT]->(t:Topic) WHERE d.id = $doc_id RETURN d.id, c.id, t.id` 并用 `NamedArgs()` 绑定 `$doc_id`，返回全部预期三元组且记录编译后 SQL。
  - **Edge cases:** 同一 `$param` 在 `WHERE` 多个条件中重复出现时绑定值一致无错位；中文 UTF-8 属性值经 JSON 存取与过滤保持无损。
  - **Error and failure paths:** 对不合法 Cypher 语法或写子句（如 `CREATE`）验证编译器返回明确错误；对故意使用错误绑定方式（裸位置参数替代 `NamedArgs()`）记录失败现象，验证不静默吞错。
  - **Integration:** 使用 `gosqlite` 事务写入图数据后，立即可由另一连接通过 `cypher-sql-go` 编译 SQL 查到最新提交数据。
- **Verification:** 阶段 1 测试可独立执行通过并输出 `stage1` 兼容状态与参数绑定 `POCMETRIC` 记录。

### U3. Stage 2 OpenCypher Feature Coverage Matrix Suite

- **Goal:** 系统实测 8 类 OpenCypher 特性在 `cypher-sql-go v0.6.0` + `gosqlite` 下的真实支持度，产出逐项覆盖状态矩阵与已知限制证据。
- **Requirements:** R3, R5
- **Dependencies:** U1
- **Files:**
  - `poc/stage2_cypher_test.go` (create)
- **Approach:** 围绕 `Document`/`Chunk`/`Topic` 及自引用关系（如 `Topic -[:RELATED_TO]-> Topic`、菱形多路径与小环图）构建表驱动测试，逐项覆盖 8 类特性：`MATCH`（多关系类型/双向）、`OPTIONAL MATCH`、`WITH`（含多段管道与过滤）、`UNWIND`、变长路径（固定范围、无界默认上限 10、`shortestPath`、菱形路径重复度与环路防死循环）、聚合函数（`count`/`collect`/`sum`/`avg`/`min`/`max`）、`EXISTS` 与 Pattern Comprehension。同时显式验证源码已知硬限制（`*0..` 拒绝、无锚点变长路径编译报错、`MaxPathTraversals` 截断探测），对每项发射结构化覆盖结果 `POCMETRIC`（`supported` / `limited` / `unsupported` + 备注）。无 `ORDER BY` 的返回采用集合比对。
- **Patterns to follow:** 借鉴 `docs/solutions/architecture-patterns/traverse-nodes-edges-batch-hydration.md` 对菱形路径重复行语义、自引用环路与静默截断探顶的校验策略。
- **Test scenarios:**
  - **Happy path:** 8 类核心特性在标准有效查询上编译并通过 `gosqlite` 执行，结果集与手工预计算的精确集合一致。
  - **Edge cases:** 菱形图（A 经两条路径到达 D）与含环子图（`Topic -> Topic -> Topic -> Topic`）下，记录变长路径是否保留路径重复度且不死循环；`OPTIONAL MATCH` 无匹配分支时返回 `NULL` 且 `count(opt) = 0`。
  - **Error and failure paths:** 显式测试 `*0..2` 零跳下界与无任何属性/ID 锚点的变长路径，断言并记录其编译期拒绝行为；测试受控高扇出图验证 `MaxPathTraversals` 截断信号可被检测而非静默当作全量结果。
  - **Integration:** 组合 `UNWIND $chunk_ids AS cid MATCH (c:Chunk) WHERE c.id = cid OPTIONAL MATCH ...`（模拟阶段 5 混合召回后的批量图水合查询），验证整条查询链一次编译执行通过。
- **Verification:** 阶段 2 测试可独立执行通过，产出覆盖全部 8 类特性及硬限制明细的 `stage2` 矩阵指标。

### U4. Stage 3 Pure-Go Chinese FTS5 Tokenizer Suite

- **Goal:** 验证基于 `gse v1.3.3` 注册的自定义中文 FTS5 Tokenizer 在单连接与多连接池下的切词、短语、BM25 排序、增删改同步以及分层故障归因能力。
- **Requirements:** R3, R6, R7; AE1
- **Dependencies:** U1
- **Files:**
  - `poc/stage3_fts_test.go` (create)
- **Approach:** 分两层组织断言实现故障根因分离：第一层直接测试 `gse` 分词适配器本身（UTF-8 字节偏移单调合法、1–2 字中文词、专业长词如“知识图谱”“实体关系抽取”、中英混排、标点过滤）；第二层通过 `gosqlite` 多连接池（`SetMaxOpenConns(4)`）执行原始 FTS5 表建表、插入、词项检索、短语检索（`"知识图谱 实体关系"` 等）、`bm25()` 排序、`snippet()` 高亮、更新（先删旧或 `UPDATE`/重建同步）与删除同步，确保连接池内多条并发连接均无 `no such tokenizer` 错误。额外包含一项特性探测用例，实证并记录 `gosqlite` 分词回调缺少 `FTS5_TOKEN_COLOCATED` 标记这一边界。
- **Patterns to follow:** 遵循 `docs/solutions/design-patterns/mysql-fulltext-search-and-eq-only-filter.md` 对短词与静默零命中的断言原则（强制验证非空命中与有效 BM25 排序，而非仅查 `err == nil`）。
- **Test scenarios:**
  - **Happy path:** 中文语料入库后，词项查询、多词 `AND`/`OR` 与邻接短语查询均返回预期 `Chunk` 集合，且高频高相关文档的 BM25 分数排序靠前、`snippet()` 命中片段无 UTF-8 乱码截断。
  - **Edge cases:** 1–2 字短中文词（如“图”“检索”）、中英混排（如“SQLite向量检索GraphRAG”）、全角标点与空白输入均产出有效非重叠字节偏移，无越界或 panic。
  - **Error and failure paths:** 显式测试未注册分词器名建表返回 `no such tokenizer` 作为负对照，区分“注册机制失败”与“词典切词不符预期”两类断言标签。
  - **Integration (Covers AE1):** 在 4 连接连接池与 `-race` 并发下交替执行中文写入、查询、内容更新（断言旧词清零、新词命中）与删除（断言命中归零），确认连接池所有物理连接均正确生效自定义 Tokenizer。
- **Verification:** 阶段 3 测试在 `CGO_ENABLED=0` 下独立通过且通过 `-race` 并发检查，输出分词层与连接池 FTS5 层分离统计及 `FTS5_TOKEN_COLOCATED` 边界说明的 `stage3` 指标。

### U5. Stage 4 Vector KNN Recall, Latency, and Memory Suite

- **Goal:** 在单 SQLite 文件的 `sqlite-vec` 向量表上验证 10 万条 1024 维向量的批量写入、Recall@10（对比精确暴力 KNN）、P50/P95/P99 查询延迟及内存占用。
- **Requirements:** R3, R8; AE2
- **Dependencies:** U1
- **Files:**
  - `poc/stage4_vector_test.go` (create)
- **Approach:** 使用固定随机种子将归一化聚类合成向量（1024 维 `float32`；默认档 1000 条，全量档 `POC_FULL=1` 为 100000 条）存于单块扁平 `[]float32` 缓冲并在生成期预归一化为单位向量，使 50–100 条固定查询向量的精确 Cosine KNN Top-10 ground truth 退化为纯点积免开方。批量写入启用 `PRAGMA synchronous=NORMAL`、固定并记录 `vec0` `chunk_size`（如 2048–4096）与 `PRAGMA cache_size`，每批 2000 条事务提交并周期执行 `PRAGMA wal_checkpoint(TRUNCATE)`。建库与精确 ground truth 完成后**显式释放扁平语料切片并执行 `runtime.GC()`**，再关闭重开数据库分别采集冷查询（重开后首 1–3 次）与热查询（丢弃 5 次预热后 50–100 次采样）的 Recall@10（集合重叠率 + 确定性距离平票容差）与 P50/P95/P99，在建库峰值、释放后基线与查询峰值三个检查点记录 `MemStats` 堆与进程 RSS。支持将全量向量 DB 持久化到可选 `POC_VECTOR_DB` 路径供 G5 `BenchmarkStage4VectorKNN` 复用，避免重复构建 10 万向量；`BenchmarkStage4VectorKNN` 仅输出标准 Go 基准数据，不发射 `POCMETRIC`。
- **Patterns to follow:** 沿用仓库环境变量门控（`POC_FULL=1`）+ `t.Skip`/降档模式，避免默认 `go test ./...` 超时。
- **Test scenarios:**
  - **Happy path (Covers AE2):** 冒烟档（1k×1024 维）与全量档（`POC_FULL=1` 下的 100k×1024 维）均稳定计算并输出可复现的 Recall@10、写入耗时、P50/P95/P99 延迟与内存指标。
  - **Edge cases:** 同一随机种子重复运行产生完全一致的 ground truth；存在相近浮点距离的平票候选时，Recall@10 集合比对不因微小排序抖动假失败；向量更新（`UPDATE`）与删除（`DELETE`）后再次 KNN 查询反映最新向量。
  - **Error and failure paths:** 维度不匹配的向量写入或查询触发明确错误而非静默截断；向已存在 `rowid` 再次执行 `INSERT` 验证 `vec0` 报错（确认不支持 `OR REPLACE`）。
  - **Integration:** 向量表与 `nodes`/`search_mapping` 共存于同一 SQLite 文件，写入 10 万向量并关闭重开后，重新查询仍保持相同 Recall@10。
- **Verification:** 默认档秒级通过、`POC_FULL=1` 档产出完整 10 万×1024 维实测 `stage4` 指标且可重复复现。

### U6. Stage 5 Hybrid Search (FTS5 + Vector + RRF) and Graph Hydration Suite

- **Goal:** 贯通中文 FTS5、向量 KNN 与 `gosqlite.org/fusion.RRF` 混合检索，验证 `search_id -> node_id` 映射完整性及衔接 Cypher 图上下文回查。
- **Requirements:** R2, R3, R9; AE3
- **Dependencies:** U1, U2, U4, U5
- **Files:**
  - `poc/internal/store/search.go` (create)
  - `poc/stage5_hybrid_test.go` (create)
- **Approach:** 在 `poc/internal/store/search.go` 封装端到端混合召回管道：并行或顺序调用原始中文 FTS5 查询（按 `bm25()` 排序取 Top-K）与 `vec0` Cosine KNN（取 Top-K），提取按排名有序的 `search_id` 切片交给 `gosqlite.org/fusion.RRF`（`k=60`）融合，再通过 `search_mapping` 批量映射回 `Chunk` 的字符串 `node_id`，最后以 `UNWIND $chunk_ids` + `MATCH` 编译 Cypher 查询回查完整 `Document -> Chunk -> Topic` 上下文并保留 RRF 融合顺序。
- **Patterns to follow:** 严格校验 RRF 输入切片按分值排序，并对不存在于 `search_mapping` 的孤立 `search_id` 做显式计数与错误/告警上报而非静默丢弃。
- **Test scenarios:**
  - **Happy path (Covers AE3):** 构造既有关键词精准命中又有向量高相似度的双路命中 `Chunk`、仅 FTS 命中 `Chunk` 与仅向量命中 `Chunk`，验证 RRF 后双路命中排名跃升至首位，且每个融合 ID 均精准回查出关联 `Document` 与 `Topic`。
  - **Edge cases:** 覆盖 FTS 零命中（仅向量召回）、向量零命中（仅 FTS 召回）、双路均为空、双路完全无交集四类边界，验证 RRF 与图回查均正常返回不崩溃。
  - **Error and failure paths:** 人工构造一条缺少 `search_mapping` 对应记录的孤立 `search_id`，验证映射层显式捕获并报告不一致计数，不发生下标错位或静默数据丢失。
  - **Integration:** 对已存在的 `Chunk` 更新文本与向量后重新执行混合召回，确认新排名与 Cypher 回查出的最新节点属性一致。
- **Verification:** 阶段 5 测试独立运行通过，验证 `AE3` 与全部边界用例并输出 `stage5` 映射精度与排序校验指标。

### U7. Stage 6 Multi-Index Transaction Consistency and Fault Injection Suite

- **Goal:** 实证 `gosqlite` typed API 的事务边界，并验证单 `*sql.Tx` 原始 SQL 路径下五类存储同步写入在注入故障点回滚后的完全一致性。
- **Requirements:** R3, R10, R11; AE4
- **Dependencies:** U1, U4, U5
- **Files:**
  - `poc/internal/store/writer.go` (create)
  - `poc/stage6_tx_test.go` (create)
- **Approach:** 在 `poc/internal/store/writer.go` 实现（1）五维一致性审计器，关闭重开 DB 后逐项核查：对称 ID 双射与 `kind='Chunk'` 校验、无悬空 `edges` 与 `PRAGMA foreign_key_check` 为空、FTS5 文本与 `vec0` 向量字节一致性加实时 `MATCH`/KNN 探针确认已回滚/删除条目不可搜、FTS5 `integrity-check` 与 `PRAGMA integrity_check` 通过、以及事务前与回滚后全量快照比对；（2）支持在五个写入步骤任意间隙注入错误的写入器，覆盖三条子路径：
  - **Path A1（交错自锁实证）：** 使用独立短超时文件库（`busy_timeout=100` ms、2 连接、500 ms 上下文截止），在调用方持写锁的 `*sql.Tx` 内调用 typed `vec.Table`/`fts.Index`（`*sql.DB`），快速复现并断言 `SQLITE_BUSY` 自死锁，避免无谓 5 秒阻塞。
  - **Path A2（串行事务外漂移实证）：** 在调用方事务外顺序执行 typed 写入，验证提交前另一只读连接可观测到提前落盘的索引，以及回滚调用方 `tx`（与反向“先提交图再在索引步失败”）后审计器检出残留孤立索引并归类为“预期的 typed API 事务边界限制”。
  - **Path B（单 `*sql.Tx` 原始 SQL 原子路径）：** 以 `BEGIN IMMEDIATE`（消除读改写场景下延迟事务升级锁绕过 `busy_timeout` 的问题）在同一 `*sql.Tx` 内执行 `nodes`、`edges`、`search_mapping`、标准 contentful FTS5（显式 `DELETE` + `INSERT`）与原始 `vec0`（实测验证事务内 `UPDATE` 与 `DELETE`+`INSERT` 语义，向量经 `vec.Binary.Encode` + `vec_f32(?)`），对 **Create、Update、Delete** 三类操作逐一在各中间步骤注入故障并回滚，关闭重开 DB 运行五维审计器断言零漂移。
- **Execution note:** 先写五维一致性审计器与 Path B Create/Update/Delete 故障矩阵测试，确认能捕获人为制造的漂移后再验证原子回滚。
- **Patterns to follow:** 遵循 `docs/solutions/design-patterns/mysql-port-divergence-of-active-unique-index.md` 对实测 DB 不变量的做法，以及 `docs/solutions/architecture-patterns/go-runtime-mysql-obda-pipeline.md` 避免全局 `sql.Register` 驱动污染的原则（故障注入在 Go 写入编排层完成，不注册额外驱动）。
- **Test scenarios:**
  - **Happy path:** Path B 单 `BEGIN IMMEDIATE` 事务完整执行新增 `Chunk`、更新 `Chunk`（文本+向量同步改写）与删除 `Chunk` 并提交，关闭重开 DB 后五维审计全部通过且新旧检索与图查询一致。
  - **Edge cases:** Path B 覆盖 Create/Update/Delete 全部中间故障点回滚并重开 DB，五维审计确认全量快照精确还原且无 FTS5/vec0 幽灵命中。
  - **Error and failure paths (Covers AE4):** Path A1 在 500 ms 内稳定断言 `SQLITE_BUSY` 自死锁；Path A2 在回滚或反向中途失败后，审计器检出孤立索引行并归类为 typed API 事务边界；违反 `search_mapping.node_id` 唯一约束或 `ON DELETE RESTRICT` 外键约束时，Path B 事务整笔回滚无半写残留。
  - **Integration:** 在读改写并发更新冲突下（两连接同时读 `search_id` 后改写同一/相邻 `Chunk`），验证 `BEGIN IMMEDIATE` + WAL + `busy_timeout=5000` 正常排队完成或显式报错且五存储零漂移。
- **Verification:** 阶段 6 测试独立运行通过，产出 Path A 边界实证与 Path B 全故障点零漂移的 `stage6` 结构化指标。

### U8. Stage 7 Multi-Hop, Filter, Hybrid Recall, and Concurrency Performance Suite

- **Goal:** 测量 1/2/3/5-hop 图遍历、JSON 提取 vs 提升列属性过滤、端到端混合召回以及多 goroutine 并发读（含读写并发）的延迟分布与错误率。
- **Requirements:** R3, R12
- **Dependencies:** U1, U3, U6
- **Files:**
  - `poc/stage7_perf_test.go` (create)
- **Approach:** 在独立 `t.TempDir()` 文件库内构建确定性图性能数据集并在批量写入后执行 `ANALYZE`：全量档 `POC_FULL=1` 固定为 1,000 `Document` + 8,000 `Chunk`（含 FTS5 与 8,000 条 1024 维向量）+ 1,000 `Topic`（共 10,000 节点，5-hop `Topic` 关系链平均出度控制在 3–4 使 5-hop 路径行数稳定低于 2,000 且远小于 `MaxPathTraversals=50000`，使用固定锚点 ID；冒烟档按 1/10 缩比）。每类查询先做预热再采集至少 100 组定时样本，输出 P50/P95/P99、QPS 与错误率：（1）1/2/3/5-hop 锚定遍历（分别记录 Cypher 编译耗时与 SQL 执行耗时，并校验无截断）；（2）属性过滤对比——在固定 1%–5% 选择率下对比 `json_extract` 与 `NodePromotedProps` 索引列过滤，捕获 `EXPLAIN QUERY PLAN` 差异；（3）端到端混合召回（明确记录 8,000 向量语料规模，区别于阶段 4 的 100,000 向量独立扫描）；（4）8/16/32 goroutine 并发只读及读多写少压测（`SetMaxOpenConns >= 32`，固定写事务节奏与 `BEGIN IMMEDIATE`，避免 Go 连接池排队掩盖 SQLite WAL 锁竞争）。`BenchmarkStage7*` 仅作补充基准输出，不发射 `POCMETRIC`，测试包以 `-p 1` 串行隔离。
- **Patterns to follow:** 复用 U1 的延迟分位数统计与 `POC_FULL=1` 门控；沿用 `CONCEPTS.md` 的溢出探顶思想检测 `MaxPathTraversals` 截断，禁止将截断查询混入正常延迟样本。
- **Test scenarios:**
  - **Happy path:** 1/2/3/5-hop、属性过滤、混合召回与并发读全部返回非空合法结果集，错误率为 0，并完整输出 P50/P95/P99 与吞吐 `stage7` 指标。
  - **Edge cases:** 5-hop 遍历显式核对返回行数小于 `MaxPathTraversals` 上限（无静默截断）；高并发 32 goroutine 读测试在 `-race` 下无数据竞争、无 `no such tokenizer` 错误。
  - **Error and failure paths:** 在读多写少并发压测中统计任何 `SQLITE_BUSY`/锁超时错误率并如实记入指标，不吞错误。
  - **Integration:** 属性过滤对照用例采集并输出 `json_extract` 与 `NodePromotedProps` 两条查询的 `EXPLAIN QUERY PLAN` 文本与延迟对比数据。
- **Verification:** 阶段 7 测试与基准可独立运行，默认档快速完成、`POC_FULL=1` 档产出全部 `stage7` 量化指标。

### U9. Structured Metric Aggregator and Validation Report Generation

- **Goal:** 构建纯 Go 指标解析与报告生成工具，消费全量 `POC_FULL=1` 实跑日志生成 `poc/docs/poc-validation-report.md`，以硬门控防止不完整或含跳过项的日志误产出 Go/No-Go 结论。
- **Requirements:** R1, R13
- **Dependencies:** U2, U3, U4, U5, U6, U7, U8
- **Files:**
  - `poc/internal/report/parser.go` (create)
  - `poc/internal/report/render.go` (create)
  - `poc/internal/report/report_test.go` (create)
  - `poc/cmd/genreport/main.go` (create)
  - `poc/docs/poc-validation-report.md` (create during full execution)
- **Approach:** `parser.go` 逐行解析 G4 `go test -v` 日志中的 `POCMETRIC|stage|name|value` 及环境指纹记录（单源权威指标流），校验 7 个阶段（`stage1`–`stage7`）全部存在且均标明为全量模式（若检测到任一阶段缺失、`SKIP` 标记或冒烟档数据，直接返回非零错误并列出缺失阶段），并支持可选读入 G5 基准日志附加为标准 Go 基准附录。`render.go` 按固定章节渲染 `poc/docs/poc-validation-report.md`：运行环境与复现命令、7/7 验证清单总览表、阶段 2 Cypher 8 类特性覆盖矩阵、阶段 3 中文分词与 `FTS5_TOKEN_COLOCATED` 边界、阶段 4 10 万×1024 维冷/热 Recall@10/延迟/三阶段内存表、阶段 5 RRF 混合召回结论、阶段 6 Path A1/A2/B 事务边界与 `SIGKILL` 未覆盖残余风险披露、阶段 7 多跳/提升列过滤对比/混合召回（显式标注语料规模）/并发读性能表、可选 G5 基准附录，以及依据实测数据汇总的 Go/No-Go 决策建议。`cmd/genreport/main.go` 提供薄 CLI 入口（`-in` 必填、`-bench-in` 可选、`-out` 输出路径）。
- **Patterns to follow:** 纯标准库实现（零额外依赖），报告中所有路径保持仓库相对路径，与 `poc/docs/poc.md` 术语一致。
- **Test scenarios:**
  - **Happy path:** 喂入包含全部 7 阶段全量 `POCMETRIC` 的模拟测试日志，解析成功并渲染出结构完整、包含所有必需表格与章节的 Markdown 报告。
  - **Edge cases:** 日志中混杂普通 `go test` 输出、`t.Log` 调试信息或重复运行记录时，解析器准确提取指标不误报。
  - **Error and failure paths:** 喂入缺少 `stage4` 全量指标、包含 `--- SKIP:` 或处于冒烟模式（`mode=smoke`）的日志时，解析器硬失败返回明确错误并拒绝生成最终报告。
  - **Integration:** 将实际执行 `POC_FULL=1` 全量验证套件产生的完整日志导入 `poc/cmd/genreport`，生成真实数据填充的 `poc/docs/poc-validation-report.md` 并核对 7/7 指标非空。
- **Verification:** `poc/internal/report` 单测通过，且由真实 `POC_FULL=1` 运行日志生成的 `poc/docs/poc-validation-report.md` 完整覆盖 R13 所需全部数据与 Go/No-Go 结论。

---

## Verification Contract

全部命令均在 `poc/` 目录、关闭 CGO 环境下独立运行，不修改仓库其他模块。

| Gate | Command | Scope / Applicability | Expected Signal |
|---|---|---|---|
| G1. 零 CGO 编译与日常冒烟 | `cd poc && CGO_ENABLED=0 go test -count=1 -v ./...` | 全量单元（U1–U9，默认小规模冒烟档） | 零 CGO 编译并通过全部测试（0 FAIL），无任何 C 编译器依赖 |
| G2. 并发竞态校验 | `cd poc && go test -race -count=1 ./...` | U1–U9（默认冒烟档；Go `-race` 依赖 TSan 运行时，不加 `CGO_ENABLED=0`） | 全部测试通过（0 FAIL），`gse` 共享实例与连接池并发无数据竞争 |
| G3. 单阶段独立复现 | `cd poc && CGO_ENABLED=0 go test -count=1 -v -run TestStage<N> .` | 阶段 1–7 任意单项（U2–U8） | 任意单阶段无需前置测试即可独立跑通并输出对应 `POCMETRIC` |
| G4. 全量 10 万向量与性能实测（权威指标源） | `cd poc && CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db go test -p 1 -count=1 -timeout 30m -v ./... \| tee /tmp/poc-full.log` | 完整 7 阶段含 10 万×1024 维与多跳并发（U1–U9） | 0 FAIL、0 SKIP，完整采集 `stage1`–`stage7` 权威 `POCMETRIC` 并持久化向量库供 G5 复用 |
| G5. 向量与图性能基准采样（可选附录） | `cd poc && CGO_ENABLED=0 POC_FULL=1 POC_VECTOR_DB=/tmp/poc-vec-100k.db go test -p 1 -run '^$' -bench 'BenchmarkStage(4\|7)' -benchmem -count=1 . \| tee /tmp/poc-bench.log` | U5, U8 | 复用已建向量库输出稳定 `ns/op`、`B/op`、`allocs/op`（不发射 `POCMETRIC`） |
| G6. 验证报告生成与完整性门控 | `cd poc && CGO_ENABLED=0 go run ./cmd/genreport -in /tmp/poc-full.log -bench-in /tmp/poc-bench.log -out docs/poc-validation-report.md` | U9 | 退出码 0，生成含 7/7 实测数据、基准附录与 Go/No-Go 结论的 `poc/docs/poc-validation-report.md` |
| G7. 仓库边界审计 | `git status --short` | 全局（R1） | 除 `poc/` 与本计划文档外，无任何 `go.work`、`runtime/`、`workspace/` 或其他文件被改动 |

---

## Definition of Done

- **全局完成标准：**
  - U1–U9 全部实现并满足各自 `Test scenarios` 与 `Verification` 要求。
  - 验证契约 G1–G7 全部通过，且 `poc/docs/poc-validation-report.md` 由真实 `POC_FULL=1` 全量实测日志生成（非占位符、非冒烟数据）。
  - `poc/docs/poc-validation-report.md` 明确记录：7/7 阶段结果、Cypher 8 类特性实测矩阵、纯 Go `gse` 中文分词与 `FTS5_TOKEN_COLOCATED` 限制、10 万×1024 维 Recall@10 与 P50/P95/P99 及内存、RRF 混合召回与 ID 映射、双路径事务边界与 `SIGKILL` 未覆盖残余风险、1/2/3/5-hop 与 JSON 提取 vs 提升列过滤及并发读数据，以及最终 Go/No-Go 建议。
  - 变更严格隔离在 `poc/`（及本计划文件），未触碰 `go.work`、`workspace/`、`runtime/` 或其他无关文件。
  - **收尾清理：** 执行过程中产生的临时实验代码、未采纳的备选分词/驱动尝试、遗留调试输出与临时测试数据库文件均已彻底清理，diff 仅保留最终干净代码、测试与报告。

