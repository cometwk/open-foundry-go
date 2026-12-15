
## 2. 本体定义语言（Ontology Definition Language / ODL）

ODL is the schema language for Open Foundry. 
It is an extension of GraphQL SDL — any valid ODL schema is parseable by standard GraphQL tooling, 
with Open Foundry-specific semantics expressed through directives.

这一决策意味着：开发者已熟悉语法，现有 GraphQL 工具（linter、格式化器、IDE 插件）可直接使用，API 层可从模式以最小变换生成 GraphQL API。

### 2.1 核心类型

ODL 通过指令在 GraphQL SDL 之上增加以下语义概念。

#### 2.1.1 对象类型（Object Types）

ObjectType 对真实世界实体或事件建模。它声明为标准 GraphQL `type`，并附加 `@objectType` 指令。

```graphql
type Patient @objectType {
  id: ID! @primary
  nhsNumber: String @unique @indexed
  name: String!
  dateOfBirth: Date!
  status: PatientStatus!
  triageCategory: TriageCategory
  currentWard: Ward @link(type: "AdmittedTo", direction: OUTBOUND)
}

enum PatientStatus {
  ACTIVE
  DISCHARGED
  DECEASED
  TRANSFERRED
}

enum TriageCategory {
  P1_IMMEDIATE
  P2_URGENT
  P3_DELAYED
  P4_EXPECTANT
}
```

每个 ObjectType MUST 有且仅有一个字段标记为 `@primary`。这是该类型实例的全局唯一标识符。

#### 2.1.2 接口（Interfaces）

接口定义 ObjectType 可实现的共享形状。其行为与 GraphQL 中完全一致。

```graphql
interface Identifiable {
  id: ID! @primary
}

interface Locatable {
  location: GeoPoint
  address: String
}

interface Auditable {
  createdAt: DateTime! @readonly
  createdBy: String! @readonly
  updatedAt: DateTime! @readonly
  updatedBy: String! @readonly
}

type Ward implements Identifiable & Locatable & Auditable @objectType {
  id: ID! @primary
  name: String!
  specialty: String!
  capacity: Int!
  currentOccupancy: Int @computed(fn: "countLinks", args: { type: "AdmittedTo" })
  location: GeoPoint
  address: String
  createdAt: DateTime! @readonly
  createdBy: String! @readonly
  updatedAt: DateTime! @readonly
  updatedBy: String! @readonly
}
```

#### 2.1.3 链接类型（Link Types）

Link 是 ObjectType 之间的第一类关系。它们声明为带有 `@linkType` 指令的 GraphQL 类型。

```graphql
type AdmittedTo @linkType(from: "Patient", to: "Ward", cardinality: MANY_TO_ONE) {
  id: ID! @primary
  admissionDate: DateTime!
  expectedDischarge: DateTime
  admittingConsultant: Consultant @link(type: "REFERRED_BY")
  reason: String
}
```

每个 LinkType MUST 有一个类型为 `ID!` 且标记为 `@primary` 的 `id` 字段。这是 REQUIRED 的，因为同一对对象可被同一 LinkType 多次链接（例如，患者再次入同一病房）。链接 `id` 用于区分这些情况，且定向删除与历史查询所必需。

**链接 ID 生成：** 本体引擎负责在将链接传递给 SPI 之前生成链接 ID。SPI 接收完整形成的 `OntologyLink`（含 `_id`）并按原样存储。引擎使用 UUIDv7 策略（时间有序、全局唯一）生成 ID。SPI 提供者 MUST NOT 生成或覆盖链接 ID。

Link 可携带自身属性（不同于简单 GraphQL 字段引用）。基数选项：`ONE_TO_ONE`、`ONE_TO_MANY`、`MANY_TO_ONE`、`MANY_TO_MANY`。注意，基数约束的是任意时刻*活跃*链接的数量——历史（已终止）链接不计入基数限制。

在 ObjectType 上，通过 `@link` 字段指令引用链接：

```graphql
type Patient @objectType {
  # ...
  currentWard: Ward @link(type: "AdmittedTo", direction: OUTBOUND)
  admissions: [AdmittedTo!]! @link(type: "AdmittedTo", direction: OUTBOUND, history: true)
}

type Ward @objectType {
  # ...
  patients: [Patient!]! @link(type: "AdmittedTo", direction: INBOUND)
}
```

`history: true` 标志返回所有链接（含已终止），而不仅是当前活跃链接。

**指令消歧：** `@linkType` 指令（在 `type` 声明上）在模式中定义新的 LinkType。`@link` 指令（在 ObjectType 字段上）创建对已有 LinkType 的遍历引用。二者为不同指令，签名不同，不可混淆。

#### 2.1.4 动作类型（Action Types）

ActionType 定义经校验、可审计的变更。它们用 `@actionType` 声明。

```graphql
type DischargePatient @actionType {
  """待出院患者"""
  patient: Patient! @param
  """患者去向"""
  destination: DischargeDestination! @param
  """出院临床备注"""
  notes: String @param
}

enum DischargeDestination {
  HOME
  CARE_HOME
  VIRTUAL_WARD
  TRANSFER
  DECEASED
}
```

动作行为（前置条件、效果、副作用）在配套的 YAML 清单中定义。见第 5 节。

#### 2.1.5 函数（Functions）

函数是对本体上的命名计算。它们用 `@function` 声明，并在代码中实现（TypeScript 或 Python）。

```graphql
type WaitingListRisk @function(
  runtime: "typescript"
  entry: "src/functions/waitingListRisk.ts"
) {
  patient: Patient! @param
  riskScore: Float!
  riskFactors: [String!]!
  recommendedAction: String
}
```

函数在沙箱运行时中执行，对本体只读访问。它们不能变更状态——所有变更均通过 Action 进行。

函数沙箱要求：

1. 运行时隔离 MUST 使用 WASM 隔离（首选）或带策略强制 syscall/网络限制的 V8 isolate。
2. 函数 MUST 在无环境文件系统访问且无出站网络访问下运行，除非按函数显式加入允许列表。
3. CPU、内存与执行时间限制 MUST 按每次调用强制执行（超时报告为 `TIMEOUT` 错误）。
4. 依赖加载 MUST 确定且固定（每个 Domain Pack 版本 hash 锁定的包集合）。
5. 函数日志 MUST 继承请求 trace 上下文，并自动脱敏标记为 `@sensitive` 的字段。

### 2.2 标量类型

ODL 在 GraphQL 内置标量之上扩展运营系统常用类型。

| Scalar | 描述 | 示例 |
|--------|-------------|---------|
| `ID` | 全局唯一标识符 | `"patient-abc-123"` |
| `String` | UTF-8 文本 | `"John Smith"` |
| `Int` | 32 位有符号整数 | `42` |
| `Float` | IEEE 754 双精度浮点 | `98.6` |
| `Boolean` | 真/假 | `true` |
| `Date` | ISO 8601 日期 | `"2026-02-06"` |
| `DateTime` | 带时区的 ISO 8601 日期时间 | `"2026-02-06T14:30:00Z"` |
| `Duration` | ISO 8601 时长 | `"P18W"`（18 周） |
| `GeoPoint` | 纬/经度对 | `{ lat: 51.5074, lon: -0.1278 }` |
| `JSON` | 任意 JSON blob | `{ "key": "value" }` |
| `URI` | RFC 3986 URI | `"https://fhir.nhs.uk/Patient/123"` |

Domain Pack MAY 注册额外标量。

#### 2.2.1 CodeableConcept

`CodeableConcept` 是结构化类型（非标量），表示绑定术语体系的代码。它定义为 GraphQL 类型，以便其组成字段可单独查询与过滤。

```graphql
type CodeableConcept {
  system: URI!
  code: String!
  display: String!
}

input CodeableConceptInput {
  system: URI!
  code: String!
  display: String!
}

input CodeableConceptFilter {
  system: URIFilter
  code: StringFilter
  display: StringFilter
}
```

该设计支持诸如「所有 SNOMED 代码以 `7321` 开头的患者」之类查询，而无需反序列化不透明标量。使用 `CodeableConcept` 的字段正常声明：

```graphql
type Diagnosis @objectType {
  id: ID! @primary
  code: CodeableConcept! @terminology(system: "http://snomed.info/sct")
  patient: Patient! @link(type: "DiagnosedWith", direction: OUTBOUND)
}
```

### 2.3 指令参考

| Directive | 适用于 | 描述 |
|-----------|-----------|-------------|
| `@objectType` | type | 将类型标记为本体 ObjectType |
| `@linkType(from, to, cardinality)` | type | 将类型标记为 LinkType |
| `@link(type, direction, history?)` | field | 从 ObjectType 字段引用链接 |
| `@actionType` | type | 将类型标记为 ActionType |
| `@function(runtime, entry)` | type | 将类型标记为 Function |
| `@primary` | field | 标记主标识符字段 |
| `@unique` | field | 在所有实例间强制唯一 |
| `@indexed` | field | 创建存储层索引以快速查找 |
| `@readonly` | field | 用户不可设置；由引擎管理 |
| `@computed(fn, args?, cache?, ttl?)` | field | 字段值由函数或聚合派生。见第 4.4 节。 |
| `@deprecated(reason)` | any | 将模式元素标记为已弃用 |
| `@param` | field（在 @actionType 或 @function 上） | 将字段标记为输入参数 |
| `@constraint(expr)` | field, type | 校验表达式。字段级：`value` 指该字段（如 `"value >= 0"`）。类型级：`this` 指对象（如 `"this.endDate > this.startDate"`）。见第 2.3.2 节。 |
| `@default(value)` | field | 可选字段的默认值 |
| `@immutable` | field | 对象创建后字段值不可变更。见第 2.3.3 节。 |
| `@sensitive` | field | 标记字段含敏感数据（影响日志、访问） |
| `@terminology(system)` | field | 将 CodeableConcept 字段绑定到术语体系 |
| `@searchable(weight?, analyzer?)` | field | 在支持时将字段纳入全文索引 |

#### 2.3.1 `@searchable` 指令语义

`@searchable` 指令控制全文索引纳入，与 `@indexed`（为过滤谓词创建结构化/精确匹配索引）不同。

```graphql
type Patient @objectType {
  id: ID! @primary
  nhsNumber: String @unique @indexed          # 仅精确匹配索引
  name: String! @searchable(weight: 2.0)      # 全文索引，加权提升
  clinicalNotes: String @searchable(analyzer: "english")  # 全文，带语言分析器
  dateOfBirth: Date!                          # 完全不索引
}
```

行为：

1. `@searchable` 字段纳入 `searchFoos`、`searchAll` 与 `typeahead` 查询使用的全文索引。
2. `weight`（默认 `1.0`）控制相关性加权。权重越高，该字段匹配排名越靠前。
3. `analyzer`（默认 `"standard"`）选择文本分析流水线（分词、词干、停用词）。常见值：`"standard"`、`"english"`、`"keyword"`（无分析）。
4. `@searchable` 仅在存储提供者报告 `supportsFullTextSearch: true` 时生效。为 `false` 时，编译器接受该指令但无运行时效果。
5. 字段 MAY 同时具有 `@indexed` 与 `@searchable`——它们为不同查询路径创建独立索引。

#### 2.3.2 `@constraint` 指令语义

`@constraint` 指令使用 CEL 表达式校验值。可应用于两个层级：

**字段级约束**校验单个字段值。隐式变量 `value` 指待写入的字段值：

```graphql
type Ward @objectType {
  id: ID! @primary
  capacity: Int! @constraint(expr: "value > 0")
  name: String! @constraint(expr: "value.size() >= 2 && value.size() <= 100")
}
```

**类型级约束**校验跨字段不变量。隐式变量 `this` 指完整的待写入对象状态：

```graphql
type TheatreSlot @objectType @constraint(expr: "this.endTime > this.startTime") {
  id: ID! @primary
  startTime: DateTime!
  endTime: DateTime!
  procedure: String
}
```

可堆叠多个约束。各自独立求值；全部 MUST 通过。

```graphql
type WaitingListEntry @objectType
  @constraint(expr: "this.targetDate > this.referralDate")
  @constraint(expr: "this.priority >= 1 && this.priority <= 4")
{
  id: ID! @primary
  referralDate: DateTime!
  targetDate: DateTime!
  priority: Int!
}
```

约束求值规则：

1. 先求值字段级约束，再求值类型级约束。若字段级约束失败，跳过类型级约束（对象状态可能无效）。
2. `value`（字段级）与 `this`（类型级）为唯一隐式变量。约束不能引用其他对象或链接——跨对象校验请用数据质量规则（第 4.7 节）。
3. 在 `updateObject` 上，字段级约束仅对更新中包含的字段求值。类型级约束始终对完整合并状态（现有值 + 待写入变更）求值。
4. 约束表达式使用 CEL，并在模式编译时针对 ODL 类型系统（第 5.2.3 节）进行类型检查。
5. 约束失败产生 `CONSTRAINT_VIOLATION` 错误，含失败表达式与涉及字段。

#### 2.3.3 `@immutable` 指令语义

`@immutable` 指令阻止字段值在对象创建后被变更。该字段 MUST 在 `createObject` 期间设置（若 required），且任何后续包含该字段的 `updateObject` 均被拒绝。

```graphql
type DischargeRecord @objectType {
  id: ID! @primary
  patient: Patient! @link(type: "DischargedPatient", direction: OUTBOUND) @immutable
  dischargeDate: DateTime! @immutable
  destination: DischargeDestination! @immutable
  notes: String                    # 可变——出院后可修订
}
```

行为：

1. `@immutable` 字段在 `createObject` 时可写，此后所有 `updateObject` 调用只读。任何包含不可变字段的更新返回 `IMMUTABLE_FIELD` 错误。
2. `@immutable` 与 `@readonly` 不同。`@readonly` 字段（如 `_createdAt`）由引擎管理，用户完全不可设置。`@immutable` 字段由用户在创建时设置，此后冻结。
3. `@immutable` MAY 与 `@constraint` 组合——约束仅在创建时求值。
4. 软删除与硬删除不受 `@immutable` 影响——该指令约束字段级更新，非对象生命周期操作。
5. ODL 编译器拒绝在 `@computed` 字段（引擎管理）与 `@primary` 字段（按定义已不可变）上使用 `@immutable`。

### 2.4 命名空间

模式组织为命名空间，以避免 Domain Pack 与实例间的冲突。

```graphql
# schema: nhs.acute
# version: 1.4.0
# depends: openfoundry.core >= 1.0.0

extend schema @namespace(name: "nhs.acute", version: "1.4.0")

type Patient @objectType {
  # ...
}
```

命名空间以点分隔。`openfoundry.core` 命名空间始终可用，提供基础接口（`Identifiable`、`Auditable`、`Locatable`、`Temporal`）。

### 2.5 模式生命周期

1. **编写（Author）** — 编写或修改 `.odl` 文件（即有效的 `.graphql` 文件）。
2. **校验（Validate）** — ODL 编译器检查类型一致性、指令正确性、链接基数一致性与约束表达式。
3. **差异（Diff）** — 编译器产生迁移 diff，展示新增、修改与删除。diff 工具亦支持生成用于回滚的**反向 diff**。
4. **分类（Classify）** — 变更分类为 safe（additive）、compatible（向后兼容修改）或 breaking（需迁移）。
5. **应用（Apply）** — safe 与 compatible 变更自动应用。breaking 变更需显式迁移计划。
6. **版本（Version）** — 已应用模式以不可变、版本化快照存入模式注册表。

模式版本单调递增。客户端 MAY 在任意历史模式版本查询本体。

#### 2.5.1 模式回滚

模式版本仅向前——无「撤销」操作。要回滚有问题的模式变更，操作者从失败版本生成反向 diff，并作为新的更高编号版本应用。ODL 编译器提供命令：

```bash
odl rollback --from-version 15 --to-version 14 --output rollback-migration.yaml
odl apply --migration rollback-migration.yaml
# 这将创建版本 16，其有效模式与版本 14 相同
```

反向 diff 与任何其他迁移一样经 classify 步骤。若原变更为 additive（如新增 ObjectType），回滚为 removal，属 breaking 变更，需显式迁移计划，处理在被回滚模式下创建的数据。

#### 2.5.2 数据迁移计划

需数据重塑的 breaking 模式变更 MUST 包含机器可读的数据迁移计划。迁移 runner 在新模式版本激活写入前执行该计划。

```yaml
# migrations/2026-02-ward-specialty-split.yaml
migration:
  id: "mig-2026-02-ward-specialty-split"
  fromSchemaVersion: 21
  toSchemaVersion: 22
  mode: ONLINE               # ONLINE | MAINTENANCE
  dryRunSupported: true

  prechecks:
    - expr: "count('Ward', specialty != null) > 0"
      error: "No wards with specialty found"

  transforms:
    - objectType: Ward
      set:
        specialtyCode: "mapSpecialtyCode(specialty)"
        specialtyDisplay: "specialty"

  verification:
    - expr: "count('Ward', specialtyCode == null) == 0"
      error: "specialtyCode backfill incomplete"

  rollback:
    strategy: REVERSE_TRANSFORM
    window: "PT2H"
```

**迁移表达式语言：** 迁移 `prechecks`、`transforms` 与 `verification` 块中所有表达式均使用 **CEL**——与 Action Framework（第 5.2 节）相同的表达式语言。Transform 的 `set` 值为针对当前对象状态求值的 CEL 表达式。自定义函数（如上例 `mapSpecialtyCode`）通过迁移函数注册表注册为 CEL 扩展函数，即 `name → (args) → value` 可调用映射，从 Domain Pack 的 `functions/` 目录加载。这确保全平台统一表达式语言。

迁移执行契约：

1. `dry-run` MUST 在执行前产生行/对象影响报告。
2. Transform 步骤幂等且可恢复。
3. Verification 检查为 REQUIRED；验证失败则中止激活。
4. 每次迁移运行发出不可变运行记录，含状态、时长与失败对象样本。
5. ODL 工具链 MUST 提供 **JSON Schema**（`migration-manifest.schema.json`）以校验迁移 YAML 结构。`odl validate` 命令 MUST 在执行前依该 schema 校验迁移清单。CI 流水线 SHOULD 将 schema 校验作为合并前门禁。

### 2.6 模式工作区

本体开发支持隔离工作区，以便在生产应用前进行分支与校验。

```typescript
interface SchemaWorkspace {
  id: string;
  name: string;
  baseSchemaVersion: number;
  headSchemaVersion?: number;
  owner: string;
  createdAt: DateTime;
  status: 'ACTIVE' | 'MERGED' | 'ABANDONED';
}
```

工作区生命周期：

1. **Fork** — 从基础模式版本创建工作区。
2. **Develop** — 在工作区范围内应用模式与迁移草案。
3. **Preview** — 部署临时 API 沙箱以进行契约与 UI 测试。
4. **Validate** — 运行模式、迁移与一致性检查。
5. **Merge** — 生成经审查的迁移包供生产使用。

工作区默认 MUST 隔离，且在 merge 前 MUST NOT 影响生产读/写。

---

