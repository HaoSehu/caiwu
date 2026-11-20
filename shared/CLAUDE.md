# shared/ — 三端共用代码与前端总则

三个前端共用的 HTTP 客户端、类型、组件与工具。**改动会同时影响三端**。
本文件同时承载三个前端目录的**共性约束**（项目规则不允许各目录放 CLAUDE.md）。

## 当前状态

| 项 | 版本 |
| --- | --- |
| Vue | `^3.5.18`（shared 自身 `^3.5.0`） |
| Vue Router | `^4.6.0` |
| Pinia | `^3.0.4` |
| TypeScript | `~5.4.3` |
| Vite | `^6.2.2` |
| Playwright | `^1.62.1` |
| vue-query | **未引入**（见 [../docs/standards/vue.md](../docs/standards/vue.md)） |

## 关键模块

| 路径 | 职责 |
| --- | --- |
| `runtime/http/client.ts` | axios 封装。**含 Go API 守卫**：路径必须以 `/client`、`/site` 或 `/admin` 开头，否则抛「该功能尚未接入 Go API」 |
| `runtime/session.ts` | 会话令牌读写（Cookie `client_token`） |
| `types/api/openapi.d.ts` | **生成物**，由 `npm run gen:api-types` 产出，禁止手改 |
| `user-v3/` | 官网专用组件（DataState 等） |

## 三端差异

| 端 | 目录 | 状态 |
| --- | --- | --- |
| 会员控制台 | `../frontend-user-v4-console/` | 主力，已接 Go（认证/余额/流水/账单/工单/服务流水） |
| 管理端 | `../frontend-admin-v4/` | 主要走 Laravel `/v2/admin/*`；Go 已实现管理端多域但未接 |
| 官网 | `../frontend-user-v3-www/` | 静态为主；Go 公开端点 `/api/v1/site/*` 可用 |

## 全端硬规则

- **禁止手改** `types/api/openapi.d.ts`
- 新增 API 调用前先确认 Go 侧是否有路由（查 `../backend/cmd/api/routes.go`）
- 服务/账单 ID 全程保持**十进制字符串**，不转 `Number()`
- 金额用**整数分**，不用浮点
- 加载失败显示 `--` 或错误提示，**不显示 `0`**
- 管理端接口不得在查询参数里传 `user_id` 冒充会员身份（Go 侧会 422）
- 公开页面（`/site/`）不携带过期 token（客户端已处理）
- 改动 `runtime/http/client.ts` 前必须确认三端代理配置兼容
- 新增共享组件前先确认是否只被一端使用（单端用应放该端目录）

## 验证

```powershell
npm run lint:shared && npm run typecheck:shared
npm run typecheck:frontends     # 三端一起
npm run lint:frontends
```

<!-- TODO: 待人工确认：shared 是否允许三端各自覆盖样式变量 -->
