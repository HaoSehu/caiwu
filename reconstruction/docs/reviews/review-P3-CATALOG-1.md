# P3-CATALOG 审查 · 第 1 轮

- **时间**：2026-11-17
- **方式**：`claude -p` 冷启动，5 个单文件验证器
- **覆盖**：`group.go` / `pricing.go` / `attribute.go` / `upstream_binding.go` / `release.go`

## 结论：**5/5 PASS**

| 文件 | 结论 | 审查员给出的关键证据 |
| --- | --- | --- |
| `group.go` | **PASS** | `:527-563` 显式边集 + `pos`/`state` 标记迭代环检测；`:307-314` 自指边先行剔除；`:336-341` 汇总全部问题后 fail-closed；**组装路径 `:293-324` 无任何递归** |
| `pricing.go` | **PASS** | 入参上限 2^53、qty ≤ 1e6（`:169-183`）；`mulAmount`/`mulDivBp`/`addAmount` **不做乘法就预检溢出**（`:428-476`）；复合 bp ≤10000 保证 `payable ≤ original`；恒等式在 `:271-274` 断言 |
| `attribute.go` | **PASS** | 键名限 `[a-z0-9_]`、≤64、不以数字开头（`:316-343`）；未知字段拒绝（`:185-188`）；**本包无任何 SQL**（`product.go:26-39` 只有接口） |
| `upstream_binding.go` | **PASS** | 多启用分支 `:263-272` 返回 409 并**列出全部候选 ID** |
| `release.go` | **PASS** | `CompareVersions` 按段数值比较（`:197-223`、`:242-263`），**全包无字符串序比较** |

## 修复：一个专用错误码（agent 主动上报）

`catalog:group` 的 agent 在报告里写道：

> 错误码复用 `errs.CodeCATAttributeInvalid`（422）而非 `CodePLTInternal`：
> `problem.go:28` 对 PLT_INTERNAL 会清空 detail，而本错误的价值全在逐节点清单。
> **待专用码 `CAT_GROUP_TREE_INVALID` 登记后应替换**。

**核实**：它引用的 `problem.go` 不存在（是合理担忧但尚未发生）。
不过它指出的**设计问题成立**：分组树结构非法是**数据配置问题**（422），
不是服务端 bug（500）；而错误的价值全在逐节点清单，不能被中间层吞掉。

**修复**：新增 `errs.CodeCATGroupTreeInvalid`（422 + 中文标题），
`group.go:154` 改用它。

## 一个被纠正的 brief 前提

我在 brief 里写「旧库 parent_id 无外键，历史数据可能成环」。
`group` agent 指出：

> 环检测**不能**真正靠三张源表的 `first_product_group_id` / `second_product_group_id` 出现
> ——那两列层级严格递减，正常数据永不成环。真正会产生环的是迁往单表
> `catalog_product_groups`（level + parent_id 自引用）后 ETL 回填 Level 出错或手工改 parent_id。

**它是对的**：我的前提不准确，但结论方向正确（仍需环检测），
它按**通用有向图**实现，不依赖「层级必递减」的假设，
并单独测了 500 节点长环。

## 能力边界

- 5 个文件针对性单问，非逐行通读
- 审查员只读代码未跑测试
- 真实 MySQL 未测（ADR-011）
