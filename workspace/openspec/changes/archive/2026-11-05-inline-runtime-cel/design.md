## Context

旧的 `../runtime/cel` 只有 `Eval(expr, vars) (any, error)`。它在进程内调用 `../cel-evaluator/evaluator`，再把 `map[string]any` 转成 `structpb.Value`。gRPC 服务、proto 和 `EvaluateBatch` 留在 sidecar 里。`workspace/runtime` 的模块路径已是 `github.com/openfoundry/runtime`，`spi.ErrCelEval` 与 `IsSystemField` 已在本模块。`docs/spec-5.2.md` 规定权威求值器是进程内 cel-go。

约束：只改 `workspace/` 以内的代码。`../cel-evaluator` 与 `../runtime` 不改，本模块里也还没有 action 调用方。

## Goals / Non-Goals

**Goals:**

- 在 `runtime/cel` 用 cel-go 实现 `Eval`，公开签名与旧包一致。
- 满足 `docs/spec-5.2.md` 的变量、函数、`Int`/`Float` 映射，以及 `now + duration(...)`。
- 编译与运行失败可被 `errors.Is(..., spi.ErrCelEval)` 识别。
- 去掉对 `github.com/openfoundry/cel-evaluator`、gRPC 和 protobuf Value 的依赖。

**Non-Goals:**

- 不移植 gRPC server、健康检查、proto、`EvaluateBatch`、`TypeEnv`。
- 不实现 ODL 编译期 CEL 检查（§5.2.2 的编译器职责，`runtime/odl` 另案）。
- 不区分 link 的活跃与非活跃。`has_link` / `count_links` 只看 `_links` 里该类型是否存在。
- 不给表达式做跨调用缓存，不改 `../runtime` 里现有的 action 调用方。
- 不把已经是 RFC3339 字符串的字段猜成 Timestamp。

## Decisions

### 1. 一个包，原生值进 cel-go

`runtime/cel` 直接构建 cel-go 环境：标准库去掉自带的 `duration()`，再加上 Open Foundry 函数。`Eval` 把 `map[string]any` 规范化后作为 activation，结果转回 Go 值。

不保留 `structpb` 往返。整数保持整数，浮点为 float64。这样符合 §5.2.3 的 `Int → int`、`Float → double`。

### 2. 只剥离七个系统字段，`_links` 保留

对 `map[string]any` 与 `spi.OntologyObject` 递归处理：

- `spi.IsSystemField` 为真的键去掉。
- `_id` 在去掉之后，若业务字段里还没有 `id`，则写成 `id`。
- 其余键保留，包括 `_links` 以及链接端点字段。
- 值为 `nil` 的业务字段保留为 CEL null，键不删。§5.2.2 的 `currentWard != null` 依赖这个键存在且值为 null。

旧适配层还会丢掉所有 `_` 前缀键，并丢掉 nil。前者会让 `has_link` 永远看不到 `_links`，后者会把「值为 null」变成「键缺失」，点号访问变成运行时错误。这次按 §5.2 收敛，不沿用那两层。

`has_link` / `count_links` 仍读 `_links[linkType]`：列表取其长度，存在但不是列表计 1，缺失计 0。规范写的是活跃 link；这次不增加 active 标记判断。

### 3. 时间用 CEL Timestamp，时长用 Duration

`time.Time`（含 `spi.DateTime`）以 Timestamp 进入环境，结果里的 Timestamp 以 `time.Time` 返回。`duration()` 先解析 ISO 8601 子集 `P[nD]T[nH][nM][nS]`，失败再按 Go duration 解析，结果以 `time.Duration` 返回。

`now + duration('PT2H')` 因此成立。调用方把 `now` 作为 `time.Time` 传入。已经是字符串的 RFC3339 保持字符串，由准备变量的一方按字段类型转换。

### 4. 无类型环境

每个变量声明为 `dyn`。不接受、也不推断 ODL `TypeEnv`。自定义函数注册在这个基础环境上。

### 5. 错误与单例

求值器以 `sync.Once` 初始化一次。初始化、编译、运行失败都包装为 `fmt.Errorf("%w: ...", spi.ErrCelEval)`。表达式能求出值但结果不是 `true`，不是 `ErrCelEval`；那是调用方的 precondition 判断。

### 6. 保留 validateJsonSchema

§5.2.1 的函数表没有它，旧求值器有，而且不是 RPC。一并迁入：schema 文本以 `{` 开头时做 inline JSON Schema 校验；其余字符串视为 URI，返回 true。依赖 `github.com/santhosh-tekuri/jsonschema/v6`。cel-go 使用本模块已有的 `cel.dev/cel-go` v0.33.2，不再引入旧路径 `github.com/google/cel-go` v0.27.0。

## Risks / Trade-offs

- [规范写「活跃 link」，实现只看 `_links` 键是否存在] → 行为写进本变更的 spec，不把 `docs/spec-5.2.md` 的「活跃」改弱。以后有 link 状态再补。
- [存储对象上的 DateTime 多为 RFC3339 字符串，dyn 环境无法逐字段提升为 Timestamp] → `Eval` 只转换 `time.Time`。action 迁入时自行把 `now` 和已知 DateTime 字段做成 `time.Time`。
- [与旧适配层相比，整数不再变成 float64，时间不再变成字符串] → 本模块尚无调用方。测试按 §5.2 与本设计锁定新行为。
- [每次 `Eval` 都编译] → 与旧求值器相同。调用量上来再加缓存，不在这次做。

## Migration Plan

新增 `runtime/cel` 与对应测试，更新 `runtime/go.mod`。不改 `workspace/` 以外的文件，没有部署切换。回退时删掉该包并收回 go.mod 里的新依赖。

## Open Questions

无。系统字段只剥 `IsSystemField` 的七个，`_links` 保留，活跃状态的缺口保持旧实现。
