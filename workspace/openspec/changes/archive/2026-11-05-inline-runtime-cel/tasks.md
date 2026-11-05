## 1. 依赖

- [x] 1.1 使用已有的 `cel.dev/cel-go` v0.33.2，并在 `runtime/go.mod` 加入 `github.com/santhosh-tekuri/jsonschema/v6`
- [x] 1.2 确认 `runtime/cel` 不导入 `github.com/openfoundry/cel-evaluator`、gRPC 或 `structpb`

## 2. 求值入口

- [x] 2.1 实现 `Eval(expr string, vars map[string]any) (any, error)`：变量声明为 `dyn`，cel-go 进程内求值，求值器 `sync.Once` 初始化
- [x] 2.2 初始化、编译、运行失败包装为 `spi.ErrCelEval`；求出非 true 的值时不返回该哨兵
- [x] 2.3 规范化对象 map 与 `spi.OntologyObject`：只删除 `spi.IsSystemField` 的键，`_id` 在缺少 `id` 时另存为 `id`，保留 `_links` 与值为 nil 的业务字段
- [x] 2.4 `time.Time` 以 Timestamp 进入并原样返回；已是字符串的 RFC3339 保持字符串；整数保持整数

## 3. 自定义函数

- [x] 3.1 实现 `hasRole` 与 `hasPermission`
- [x] 3.2 实现 `has_link` 与 `count_links`：只看 `_links[linkType]` 是否存在，列表取长度，非列表计 1，缺失计 0
- [x] 3.3 用 ISO 8601 子集 `P[nD]T[nH][nM][nS]` 替换标准库 `duration()`，失败时再按 Go duration 解析，结果为 `time.Duration`
- [x] 3.4 实现 `validateJsonSchema`：以 `{` 开头的 schema 做 inline 校验，其余字符串返回 true

## 4. 测试

- [x] 4.1 覆盖 `specs/cel-eval/spec.md` 的场景：整数比较、非法表达式与 `ErrCelEval`、系统字段别名、null 字段、`now + duration("PT2H")`、`duration("PT30M")`
- [x] 4.2 覆盖 `hasRole`、`hasPermission`、`has_link`、`count_links` 与 `validateJsonSchema` 的 inline 拒绝和 URI 放行
- [x] 4.3 在 `runtime/` 运行 `go test ./cel/`
