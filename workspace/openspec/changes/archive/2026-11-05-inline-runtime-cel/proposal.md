## Why

`runtime/cel` 的求值逻辑还留在 `../cel-evaluator` 里，接口按 gRPC 的 protobuf Value 塑形。规范 §5.2.4 已改为进程内 cel-go 作为唯一权威求值器。这次把求值器折进 `workspace/runtime/cel`，去掉 RPC，并去掉对 `../cel-evaluator` 的依赖。

## What Changes

- 在 `runtime/cel` 提供与旧包相同的签名：`Eval(expr string, vars map[string]any) (any, error)`。
- 进程内用 cel-go 实现 §5.2.1 的变量环境与函数：`has_link`、`count_links`、`hasRole`、`hasPermission`、`duration`。
- 变量按 Go 原类型进入 CEL：`Int` 保持整数，`Float` 为 double。`time.Time` 作为 Timestamp，`duration()` 的结果作为 Duration。
- 对象 map 只剥离 `spi.IsSystemField` 的七个字段，并把 `_id` 另存为 `id`。`_links` 保留，供 `has_link` / `count_links` 读取。
- 编译失败与运行失败包装 `spi.ErrCelEval`。
- 不移植 gRPC 服务、proto 契约、`EvaluateBatch` 与 `TypeEnv`。不修改 `workspace/` 以外的代码。

## Capabilities

### New Capabilities

- `cel-eval`: 进程内 CEL 求值，覆盖 §5.2 的表达式环境、类型映射、自定义函数与错误哨兵

### Modified Capabilities

## Impact

- 新增 `runtime/cel`。`runtime/go.mod` 增加 `cel-go`；inline JSON Schema 校验若随旧求值器保留，再增加 `jsonschema`。
- 公开 import 路径为 `github.com/openfoundry/runtime/cel`。错误哨兵使用本模块的 `spi.ErrCelEval`。
- `../cel-evaluator` 与 `../runtime` 保持不动。本模块内还没有 `action` 调用方。
