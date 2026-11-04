# CEL Evaluator 设计文档（由代码反推）

> 依据 `main.go`、`evaluator/evaluator.go`、`proto/cel_service.proto`、`Dockerfile` 及测试用例反推整理。

## 1. 定位与目标

本服务是 Open Foundry 平台的**权威 CEL（Common Expression Language）求值运行时**，以 gRPC sidecar 形式独立部署。规范（Spec v2 §5.2.4）要求 CEL 求值必须由单一权威运行时执行，以避免多个宿主语言各自内嵌 CEL 实现导致语义漂移；本服务即该权威实现。

核心职责：

1. 接收 CEL 表达式 + 变量集（+ 可选类型环境），编译并求值，返回结果；
2. 提供 Open Foundry 领域自定义函数（链接检查、角色/权限判断、ISO 8601 时长、JSON Schema 校验）；
3. 将平台本体类型系统（ODL）映射到 CEL 类型系统（§5.2.3）；
4. 支持批量求值，减少一个动作（action）包含多条前置条件/后置效果时的网络往返。

设计上的关键取舍：**每次请求重新编译表达式**（`env.Compile` → `env.Program` → `prg.Eval`），不做跨请求的 AST/程序缓存。这换取了实现的简单性和无状态性——服务可水平扩展，代价是每次请求都付编译成本。对于 MVP 阶段动作前置条件这类低频调用是可接受的。

## 2. 系统上下文

```
┌──────────────┐   CEL_EVALUATOR_URL   ┌───────────────────┐
│ 主应用 :4000  │ ─────────────────────▶│                   │
│ (Node.js)    │                        │  cel-evaluator    │
├──────────────┤   CEL_EVALUATOR_URL   │  gRPC :50051      │
│ 动作执行器    │ ─────────────────────▶│  (Go sidecar)     │
│ :4002        │                        │                   │
└──────────────┘                        └───────────────────┘
```

- 部署上（docker-compose / Helm），主应用与 action-executor 通过 `CEL_EVALUATOR_URL=cel-evaluator:50051` 调用本服务，并 `depends_on` 它启动。
- 同仓库的 Go `runtime` 模块（`runtime/cel/eval.go`）直接以**库形式** import `evaluator` 包做进程内求值——同一份求值逻辑既可 sidecar 部署也可嵌入式使用，这是"权威运行时"的双形态交付。

## 3. 代码结构

| 文件 | 职责 |
|---|---|
| `main.go` | gRPC server 装配：端口监听、服务注册、健康检查、优雅停机 |
| `evaluator/evaluator.go` | 核心包：CEL 环境构建、自定义函数库、ODL 类型映射、proto↔原生值转换 |
| `proto/cel_service.proto` | gRPC 契约（`cel.CelEvaluator` 服务），`struct.proto` 承载动态类型值 |
| `evaluator/evaluator_test.go` | 单测，同时充当规范行为的可执行样例（spec 示例表达式均在测试中） |
| `Dockerfile` | 多阶段构建 + 安全加固 |

依赖仅四个直接库：`cel-go`（CEL 实现）、`jsonschema/v6`（inline schema 校验）、`grpc`、`protobuf`。

## 4. gRPC 接口设计

```
service cel.CelEvaluator {
  rpc Evaluate(EvalRequest) returns (EvalResponse);
  rpc EvaluateBatch(BatchEvalRequest) returns (BatchEvalResponse);
}
```

**EvalRequest** 三要素：

- `expression`：CEL 表达式字符串；
- `variables`：`map<string, google.protobuf.Value>`——变量按名索引，值用 proto `Value` 表达（即 JSON 数据模型：null/bool/number/string/list/struct），实现**传输层动态类型**；
- `type_env`：`TypeEnv`（`repeated TypeEntry{name, cel_type}`），可选的变量类型声明，供 CEL 编译期类型检查。

**EvalResponse**：`result`（proto Value）+ `error`（字符串）。注意错误以**响应字段**而非 gRPC status 返回——编译/求值失败属于业务结果而非 RPC 失败，调用方无需处理 RPC 错误分支。

**EvaluateBatch**：多条表达式共享同一 `variables` 和 `type_env`，一次往返完成。每条表达式得到独立的 `BatchEvalResult{expression, result, error}`，**单条失败不中断批次**（如编译错误仅标记该条）。只有环境构建失败才会让整个 RPC 失败。设计动机：一个 action 的多个 precondition 属于同一变量上下文，合并请求既省网络开销，也保证所有前置条件在同一份数据快照上判定。

## 5. 求值流程

```
Evaluate(expr, vars, typeEnv)
  │
  ├─ typeEnv 非空 ──▶ envWithTypes: baseEnv.Extend(为每个 entry 声明 cel.Variable)
  │                    （ODL 类型名经 odlTypeToCEL 转换）
  └─ typeEnv 为空 ──▶ envWithDynVars: 把 vars 中每个 key 声明为 cel.DynType
                       （无类型路径：action executor 直接传解析后的对象，不做类型声明）
  │
  ├─ env.Compile(expr)      ── 编译错误 → 返回
  ├─ env.Program(ast)       ── 程序构建错误 → 返回
  ├─ prg.Eval(activation)   ── 运行时错误 → 返回
  └─ refValToProto(val)     ── CEL 值 → proto Value
```

**双模式环境构建**是核心设计：

- **有类型模式**：调用方（通常从 ODL 本体推导）提供类型环境，CEL 能做编译期类型检查；
- **无类型（dyn）模式**：所有变量声明为 `dyn`，跳过类型检查换取灵活性——测试用例显示 action executor 的实际使用即为此模式（`bed` 这类可空参数也建议声明为 dyn 以允许 `== null` 比较）。

两种模式都从同一个 `baseEnv` 派生（`Extend`），保证自定义函数集合在所有路径下可用。批量求值复用同一个 env 和 activation，仅循环 compile→program→eval。

## 6. 基础环境与自定义函数库（Spec §5.2.1）

`baseEnv` = CEL 标准库（**排除** stdlib 的 `duration()`）+ `openFoundryLib`：

| 函数 | 签名 | 语义 | 实现要点 |
|---|---|---|---|
| `has_link` | `(dyn, string) → bool` | 对象是否存在指定类型的活跃链接 | 在对象的 `_links` map 中查找该 linkType 键；对象以 map 表示，链接附在 `_links` 字段 |
| `count_links` | `(dyn, string) → int` | 统计指定类型链接数 | `_links[linkType]` 为列表则取 Size()，存在但非列表记 1，缺失记 0 |
| `hasRole` | `dyn.hasRole(string) → bool` | actor 是否拥有某角色 | 遍历 actor 的 `roles` 字符串列表做相等比较；注册为**成员函数**（receiver 语法） |
| `hasPermission` | `dyn.hasPermission(string, string) → bool` | actor 是否对某资源有某权限 | 遍历 `permissions` 列表（每项为 `{permission, resource}` map），双字段精确匹配 |
| `duration` | `(string) → Duration` | 解析时长 | **替换 stdlib**：先按 ISO 8601（`P[nD][T[nH][nM][nS]]`）解析，失败则回退 Go 风格（`2h`/`30m`）。排除 stdlib 版本是为了满足规范要求的 ISO 8601 语法（如 `PT2H`、`P1D`） |
| `validateJsonSchema` | `(dyn, string) → bool` | 数据是否符合 JSON Schema | 见 §8 |

实现细节上，领域函数都建立在 `extractField` 之上——通过 `traits.Mapper.Find` / `traits.Indexer.Get` 对动态值做字段提取，因为 ODL 对象统一以 CEL map 呈现（属性访问用点号语法）。角色/权限判断是**对传入数据的简单断言**（信任调用方已解析出 `roles`/`permissions`），服务自身不做鉴权查询——保持求值器纯函数化、无外部依赖。

## 7. ODL → CEL 类型映射（Spec §5.2.3）

| ODL 类型 | CEL 类型 | 说明 |
|---|---|---|
| String | `string` | |
| Int | `int` | |
| Float | `double` | |
| Boolean | `bool` | |
| DateTime | `google.protobuf.Timestamp` | `timestamp` 同义 |
| Duration | `google.protobuf.Duration` | |
| Date | `string` | ISO 8601 字符串表示 |
| Enum | `string` | 按枚举值名比较 |
| ObjectType | `map<string, dyn>` | 显式 "map" 时；点号属性访问 |
| 其他/未知 | `dyn` | 兜底，允许动态属性访问 |

映射函数 `odlTypeToCEL` 大小写不敏感，未知类型一律 `dyn`——**宁可放弃类型检查也不拒绝求值**，与无类型模式的设计哲学一致。

## 8. validateJsonSchema 的两段式设计

`validateJsonSchema(data, schema)` 按 schema 参数形态分两路：

- **Inline schema**（以 `{` 开头的 JSON 文本）：真实校验。流程为 CEL 值 → Go 原生值 → JSON round-trip → `jsonschema/v6` 编译 + 校验，返回 bool。用于 typed envelope（如 `params.valueSchema`）的强制约束。
- **URI 引用**（如 `urn:json-schema:my-domain/temperature-v1`）：**打日志警告并放行返回 true**。schema registry 尚未建成，属 MVP 后置项；放行而非报错是为了不阻塞现有调用方。

## 9. 数据转换层

进出两端都需要转换，且都体现"JSON 数据模型为准"的约定：

- **入口** `protoVarsToActivation`：`map[string, proto.Value]` 递归转 Go 原生（struct→map、list→[]any、number→float64），作为 CEL activation。注意 JSON 数字统一为 float64——测试注释明确：声明变量须用 `double` 而非 `int`（`x = 42.0` 配 `int` 声明会类型不符）。
- **出口** `refValToProto`：CEL 结果 → proto Value，带特殊序列化规则：
  - `int64` → Number（数值统一 number）；
  - `Duration` → 字符串（`2h0m0s`，Go Duration.String 格式）；
  - `Timestamp` → RFC3339Nano 字符串；
  - 复杂类型走 `structpb.NewValue` 兜底，再不行则 `fmt.Sprintf` 字符串化——**结果永远可返回，不因类型而失败**。

## 10. 服务生命周期与运维

- **端口**：默认 50051，`CEL_PORT` 环境变量可覆盖。
- **健康检查**：注册标准 `grpc.health.v1`，对 `cel.CelEvaluator` 服务名报 SERVING；容器配套 `grpc-health-probe` 二进制做 K8s/Docker 探活。
- **优雅停机**：SIGINT/SIGTERM → 先将健康状态置 NOT_SERVING（摘除流量）→ `GracefulStop()` 等待在途请求完成。
- **版本可观测**：构建时注入 `GIT_REVISION`（截断 8 位）打印在启动日志，并写入镜像 OCI label。

## 11. 部署与安全（Dockerfile 设计）

- **多阶段构建**：builder 中编译出静态二进制（`CGO_ENABLED=0`），运行镜像只含二进制，不带 Go 工具链（曾因整目录拷贝 `/usr/local/go` 膨胀 ~400MB）。
- **依赖供应链控制**（两处刻意的非惯用做法）：
  1. Go 基镜像**钉死 patch 版本**（1.25.12，覆盖已知 CVE），禁止浮动 tag；
  2. `grpc-health-probe` 不用 `go install pkg@version`（那会按工具自身 go.mod 固化带漏洞的传递依赖且无法覆盖），而是在临时 module 中显式 `go get` 与主程序一致的 patched grpc 版本，由 MVS 统一解析。
- **最小权限**：alpine 3.20 运行时，非 root 用户 `cel`（uid 1000），仅附加 ca-certificates。

## 12. 已知限制与演进方向（从代码注释/STUB 反推）

1. **无表达式缓存**：每请求重编译；高频调用场景需要加 compile/program 缓存（以表达式+类型环境为键）。
2. **无并发原语**：Evaluator 只持有不可变 baseEnv，本身线程安全，但也没有超时/资源限制——恶意或失控表达式（如超长循环）无防护，gRPC 层亦未配置 deadline 强制。
3. **URI schema 校验是 STUB**：等待 schema registry 落地后实现真实的按 URI 解析。
4. **has_link/count_links 只看存在性**：不区分链接的 active/inactive 状态（规范语义为"活跃链接"，实现仅检查键存在）。
5. **ISO 8601 时长为子集实现**：仅支持 `P[nD]T[nH][nM][nS]`，不支持周（W）、月（M）、年（Y）及小数分量。
6. **单值求值错误只返回字符串**：无结构化错误（位置、错误码），调用方难以给用户精确定位表达式问题。

## 13. 测试策略

测试不只是回归防护，还是**规范的执行样例**：spec 中的示例表达式（`patient.status == 'ACTIVE'`、`patient.currentWard != null && ...` 的空值短路、admit-patient.yaml 的三条真实 precondition）全部落为用例；`duration()` 有 ISO 8601 变体矩阵；`validateJsonSchema` 覆盖 URI 放行/inline 合法/inline 违规/类型不匹配四路径；批量求值含"单条编译错误不拖垮整批"的用例。新增行为应延续此模式：先以测试固化 spec 条款，再实现。
