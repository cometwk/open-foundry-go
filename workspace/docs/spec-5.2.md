
### 5.2 表达式语言

Preconditions 与 effect 表达式使用 **CEL（Common Expression Language）**——Google 的开源表达式语言，专为安全策略与业务规则的安全、沙箱化、高性能求值而设计。

选择 CEL 的原因：它有正式语法规范、可在 schema 编译期进行类型检查（而非仅在运行时）、求值速度快（微秒级）、设计上安全（无循环、无 I/O、无副作用、保证终止），且在 Go、Java、C++ 中有生产级实现。

#### 5.2.1 CEL 环境

Action 在定义好的环境中执行 CEL 表达式。以下变量与函数可用。

**变量：**

| Variable | Type | Description |
|----------|------|-------------|
| `params` | dynamic | action 的输入参数 |
| `actor` | Actor | 执行 action 的用户或系统 |
| `now` | `google.protobuf.Timestamp` | 当前 UTC 时间戳。这是变量而非函数——使用 `now`，不要用 `now()`。 |

**参数变量：** ActionType 上每个 `@param` 字段也可作为顶层变量使用。例如，`patient` 指作为参数传入的、已完全解析的 `Patient` 对象，而不仅是 ID。这些变量是在 action 启动时解析的不可变快照。

**函数：**

| Function | Signature | Description |
|----------|-----------|-------------|
| `has_link` | `(object, linkType: string) -> bool` | 对象是否至少有一条给定类型的活跃 link |
| `count_links` | `(object, linkType: string) -> int` | 给定类型的活跃 link 数量 |
| `actor.hasRole` | `(role: string) -> bool` | actor 是否拥有指定角色 |
| `actor.hasPermission` | `(permission: string, resource: string) -> bool` | actor 是否对资源拥有指定权限 |
| `duration` | `(iso8601: string) -> google.protobuf.Duration` | 将 ISO 8601 duration 字符串解析为 Duration 值 |

**Duration 算术：** CEL 通过 `google.protobuf.Timestamp` 与 `google.protobuf.Duration` 原生支持 timestamp + duration 与 timestamp - duration。使用 `duration()` 函数构造 duration：

```yaml
# 正确：使用 duration() 创建 Duration 值
expectedArrival: "now + duration('PT2H')"

# 错误：CEL 不支持 "2h" 这类裸字面量
expectedArrival: "now + 2h"      # INVALID
expectedArrival: "now() + 2h"    # INVALID — now 是变量，不是函数
```

#### 5.2.2 Null 传播

CEL 使用显式 null 检查。在 null 值上访问属性是运行时错误，不会自动 null 传播。Action 作者 MUST 显式防范 null：

```yaml
# 错误 — 若 currentWard 为 null 会报错
- expr: "patient.currentWard.name == 'Ward A'"

# 正确 — 先 guard null 情况
- expr: "patient.currentWard != null && patient.currentWard.name == 'Ward A'"

# 同样正确 — 使用 has() 宏
- expr: "has(patient.currentWard) && patient.currentWard.name == 'Ward A'"
```

ODL 编译器在 schema 编译期验证 CEL 表达式，并根据 schema 的可选性声明对潜在的 null 访问路径发出警告。

#### 5.2.3 类型系统

CEL 表达式针对 ODL schema 进行类型检查。编译器将 ODL 类型映射为 CEL 类型：

| ODL Type | CEL Type |
|----------|----------|
| `String` | `string` |
| `Int` | `int` |
| `Float` | `double` |
| `Boolean` | `bool` |
| `DateTime` | `google.protobuf.Timestamp` |
| `Duration` | `google.protobuf.Duration` |
| `Date` | `string` (ISO 8601) |
| ObjectTypes | `map`（通过点号访问属性） |
| Enums | `string`（按枚举值名称比较） |

#### 5.2.4 CEL 运行时策略

平台运行时用 Go 实现。CEL 求值在进程内使用 cel-go，这是唯一的权威求值器，位于 `runtime/cel`。

1. 求值与运行时同进程，直接对 Go 值求值。
2. `google.protobuf.Timestamp` 与 `google.protobuf.Duration` 是 CEL 类型名，由 cel-go 在进程内表示。
3. 运行时一致性测试 MUST 覆盖表达式编译、precondition 执行与 effect 表达式执行。