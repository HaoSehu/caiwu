# caiwu — 财务与云服务业务平台

一句话：PHP(Laravel) → Go 迁移中的多端业务系统，新后端位于 `backend/`（Go），旧后端 `old_backend/`（Laravel）仅作对照。

**当前阶段**：迁移中。Go 已接管认证、余额、流水、账单查询与余额付款、工单；其余模块仍走 Laravel。

## 顶层目录职责

| 目录 | 职责 | 状态 |
| --- | --- | --- |
| `backend/` | **Go 新后端**：唯一活跃开发入口 | 活跃 |
| `old_backend/` | Laravel 旧后端（1240 个 PHP 文件） | **只读参考**，不新增功能 |
| `frontend-user-v4-console/` | 会员控制台 Vue3 | 活跃 |
| `frontend-admin-v4/` | 管理端 Vue3 | 活跃 |
| `frontend-user-v3-www/` | 官网 Vue3 | 活跃 |
| `shared/` | 三端共用：HTTP 客户端、类型、组件 | 活跃 |
| `app_flutter/` | Flutter 移动端 | 维护 |
| `scripts/` | 仓库级构建/文档/e2e 脚本 | 活跃 |

## 全局 Always / Never

**Always**
- Go 代码改动后跑 `npm run build:api && npm run test:api`
- 前端改动后跑 `npm run typecheck:frontends`
- 提交前按 [docs/standards/README.md](docs/standards/README.md) 自检清单逐项检查
- API 类型变更后跑 `npm run gen:api-types` 重新生成 `shared/types/api/openapi.d.ts`

**Never**
- Go 代码禁止 `_` 吞掉 error
- 禁止在 handler 层写 SQL，仓储逻辑只在 `cmd/adapter/`
- 禁止修改 `old_backend/`（Laravel），除非明确要求做对照
- 禁止手改 `backend/internal/gen/**` 与 `backend/db/gen/**`（生成物）
- 不自动 commit / push
- 不删除 `docs/` 下任何文件，除非明确要求
- 调用 `oil-delegate` 必须显式 `--mode read` 或使用只读角色（`--role review|critique|diagnose`），禁止走默认 write 模式

> `oil-delegate` 默认以 `write` + 各 CLI 权限绕过（`--dangerously-skip-permissions` 等）启动外部 agent，等于在本仓库跑一个无审批的第二 agent。上面三条已有的 Never（不自动 commit/push、不删 docs、只读 `old_backend/`）都会被它绕过。

## 验证命令（均来自 package.json 与 CI，可直接复制）

```powershell
npm run dev:api          # 启动 Go API
npm run build:api        # go build ./...
npm run test:api         # go test -count=1 ./...
npm run migrate:api      # 执行迁移
npm run gen:api-types    # OpenAPI → TypeScript 类型

npm run lint:frontends
npm run typecheck:frontends
npm run build:frontends
npm run test:unit --workspace caiwu-user-v4-console
npm run test:e2e:go --workspace caiwu-user-v4-console
```

CI 实际门禁：`go vet ./...` → `go build ./...` → `go test -race` → `go run ./cmd/spectest`

## 文档索引

- [docs/standards/README.md](docs/standards/README.md) — 开发规范与提交前自检清单
- [docs/planning/README.md](docs/planning/README.md) — 任务规划、当前阶段与验收标准
- [docs/deployment/README.md](docs/deployment/README.md) — 部署、发布与回滚
- [docs/architecture/README.md](docs/architecture/README.md) — 架构、API 索引、数据模型、ADR

## 执行规范

任何开发任务开始前，先读 docs/standards/README.md 和 docs/planning/README.md，确认当前阶段任务与验收标准。代码改动必须遵守开发规范；任务完成前按规范中的自检清单逐项检查，并在回复中输出"规范自检"小节。若即时指令与规范冲突，以我的即时指令为准，但必须指出冲突并建议更新规范。涉及 API 契约、数据库、Redis、部署变更时，必须同步更新 docs/architecture/api-index.md、docs/architecture/database-schema.md、docs/architecture/redis-keys.md 或 docs/deployment/ 中对应内容。任务完成后必须更新 docs/planning/tasks/ 下对应任务文件的状态。不得删除 docs/ 下任何文件，除非我明确要求。

## MCP 与 Skills 触发路由

| 场景 | 工具 | 触发方式 |
| --- | --- | --- |
| Go 类型导航、查实现、调用链 | `gopls-mcp` | 直接调用 `go_*` 工具 |
| Go 规范（版本感知、分层、错误） | `golang-how-to` | 自动加载，或 `/golang-how-to` |
| Go 专项（并发/测试/安全/性能） | `golang-*` 系列 | 由 `golang-how-to` 路由 |
| Vue 任务 | `vue-*` 技能 | prompt 以 `use vue skill` 开头 |
| Vue/Pinia/Vue Router 文档 | WebFetch 官方站 | 直接抓取（`vue-docs` MCP 已移除） |
| 第三方库文档 | `context7` | 直接调用 |
| 抓取网页/远程内容 | `fetch` | 直接调用 |
| API 契约（Apifox 项目） | `apifox-new-mcp` | 直接调用 |
| 跨会话记忆 | `memory` | 直接调用 |
| 时间/时区换算 | `time` | 直接调用 |
| 代码审查 | `code-review` 技能 | `/code-review` |
| 知识图谱 | `graphify` 技能 | `/graphify` |

**注意**：`godevmcp`、`vue-docs`、`go-guidelines`、`frontend-openapi-skills` 已按 Star + 调用量筛选移除，恢复到 `~/.claude/skills/.disabled/` 或 `~/.claude.json.bak`。

<!-- TODO: 待人工确认：生产部署的域名、Nginx 配置位置、实际回滚流程 -->
