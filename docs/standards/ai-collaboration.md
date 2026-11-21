---
status: current
updated: 2026-11-22
owner: docs-governance
---

# AI 协作规范

本文件说明何时用哪个 MCP / Skill，以及 AI 不应做什么。

## 当前保留的工具（2026-11-21 筛选后）

### MCP（6 个）

| 名称 | GitHub ★ | 90 天调用 | 用途 | 何时用 |
| --- | --- | --- | --- | --- |
| `memory` | 92134 | 16724 | 跨会话记忆 | 需要记住用户偏好、项目决策 |
| `context7` | 65178 | 3750 | 第三方库文档 | 查 Vue/Pinia/Vite 之外库的 API |
| `fetch` | 92134 | 1856 | 网页抓取 | 抓官方文档、规范原文 |
| `time` | 92134 | 5310 | 时间换算 | 时区转换、日期计算 |
| `apifox-new-mcp` | 商业 SaaS | 6901 | Apifox 项目 API | 增删改 API 定义 |
| `gopls-mcp` | 60 | 0（新装） | Go 类型导航 | 查定义、实现、调用链 |

### Skills（54 个）

| 来源 | ★ | 数量 | 触发 |
| --- | --- | --- | --- |
| `samber/cc-skills-golang` | 3905 | 46 | `golang-how-to` 自动路由 |
| `vuejs-ai/skills` | 3364 | 7 | prompt 以 `use vue skill` 开头 |

## 触发路由

| 场景 | 工具 | 怎么触发 |
| --- | --- | --- |
| Go 类型导航、查实现 | `gopls-mcp` | 直接调 `go_*` 工具 |
| Go 规范（版本感知、分层） | `golang-how-to` | 自动加载 |
| Go 并发/测试/安全/性能 | `golang-*` | 由 `golang-how-to` 路由 |
| Vue 开发 | `vue-*` | **prompt 以 `use vue skill` 开头** |
| Vue 官方文档 | `fetch` 抓 vuejs.org | 直接抓（`vue-docs` 已移除） |
| 第三方库文档 | `context7` | 直接调 |
| API 定义变更 | `apifox-new-mcp` | 直接调 |
| 代码审查 | `code-review` 技能 | `/code-review` |
| 知识图谱 | `graphify` 技能 | `/graphify` |

## 已移除（保留恢复路径）

| 工具 | ★ | 原因 | 恢复方式 |
| --- | --- | --- | --- |
| `godevmcp` | 13 | 24 工具中 23 个与 fetch/context7 重叠 | `go install github.com/fpt/go-dev-mcp/godevmcp@latest` + 写回配置 |
| `vue-docs` | — | 0 调用 | 写回 `~/.claude.json` |
| `go-guidelines` | 106 | Star 低，与 golang-how-to 重叠 | 从 `~/.claude/skills/.disabled/` 移回 |
| `frontend-openapi-skills` | 1 | CLI 无法解析项目 spec | 从 `.disabled/` 移回 |

## AI 不应做

- **不自动 commit / push**，除非明确要求
- **不删除** `docs/` 下任何文件
- 不修改 `backend/`（Laravel 只读）
- 不手改生成物（`db/gen/`、`internal/gen/`、`openapi.d.ts`）
- 不凭印象判断工具是否可用——先实测
- 不在未验证的情况下声称功能已完成
- 不在配置里写明文凭据
- 安装或移除工具前先给判定依据，等确认

## 规范自检

每次任务回复必须包含「规范自检」小节，逐项说明 [standards/README.md](README.md) 清单中相关项的完成状态。

## 工具变更流程

- 新增 MCP/Skill 前：说明来源、Star、与现有工具的功能重叠度
- 移除前：列出「名称 + 理由 + 证据」，等确认
- 每季度或大规模安装后，重新评估一次（按 Star + 90 天调用量 + 专业性）
