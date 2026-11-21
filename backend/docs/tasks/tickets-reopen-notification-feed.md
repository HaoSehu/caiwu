# 批次 tickets-reopen-notification-feed（本批 4 个 operationId）

**状态**：REVIEW（域内实现 + 测试已落地；路由已拆成独立 Mount，待协调者三步收口）
**建立**：2026-11-22

## 0. 覆盖的 4 个 operationId

| operationId | 端点 | 状态 | 落点 |
| --- | --- | --- | --- |
| `clientReopenTicket` | `POST /client/tickets/{id}/reopen` | **已实现**（closed → open） | `internal/ticket/client_extra.go` `handleClientReopen` + `Service.Reopen` + `repository.Reopen` |
| `adminReopenTicket` | `POST /admin/tickets/{id}/reopen` | **已实现**（员工重开任意工单） | 同上（共用 `Service.Reopen`） |
| `clientGetNotificationsFeed` | `GET /client/notifications/feed` | **已实现**（公告 + 站内信混合时间线） | `internal/notification/client_notice.go` `handleNotificationsFeed` |
| `clientUpdateNotificationReadState` | `PUT /client/notifications/{id}/read_state` | **已实现**（幂等，保留首次阅读时间） | `internal/notification/client_notice.go` `handleMarkNotificationRead` |

## 1. 契约要点（与 spec 对齐）

- 重开：204 / 409。**409 而非 422**——参数形状合法，是对象状态不允许该动作。
  目标状态固定 `open`；关闭前的中间状态没有保存，猜一个会让「谁在处理」凭空出现。
  重开必须同时清空 `close_reason`（`ReopenTicket` 一条语句同时改 status 与 close_reason）。
- 重开的权限：客户只能重开**自己的**工单（不存在与他人工单合并成同一个 404，
  不给 ID 探测留信号）；员工不受归属限制；系统身份不可重开（避免污染关闭/重开统计）。
- feed：`PagedEnvelope` + `Notification`。归并在 SQL 内完成（公告 + 站内信 UNION ALL），
  理由见 `feedUnionSQL` 注释：内存合并无法给出正确的 total，且深翻页会退化成 O(offset)。
- feed 条目 ID 两种形态（**有意为之**）：站内信是裸十进制（可直接用于 `read_state`）；
  公告是 `notice-<id>`（两张表主键各自从 1 开始，裸数字必然撞号）。
- read_state 只接受站内信 ID：`notice-12` 会以 422 被拒绝，而不是解析成 12 后
  误标另一张表的另一行（公告有独立端点 `PUT /client/notices/{id}/read_state`）。

## 2. 本批改动（2026-11-22）

| 文件 | 改动 |
| --- | --- |
| `internal/ticket/client_extra_test.go` | 新增 `TestAdminReopen_MissingIs404`：员工重开不存在工单 → 404 `TKT_NOT_FOUND`。补齐本批「四类测试」中 admin reopen **唯一缺的 404**——既有用例覆盖了成功/409/401/403/422/500，但从未以员工身份请求不存在的 ID。缺它会漏掉「员工不受归属限制 → 顺手跳过存在性校验」这个真实退化（会变成 500 或凭空 200） |
| `docs/tasks/tickets-reopen-notification-feed.md` | 本文件 |

`clientReopenTicket` / `clientGetNotificationsFeed` / `clientUpdateNotificationReadState`
三条的域内实现与测试**未改**：复核后确认已覆盖成功 / 401 / 403 / 404 / 409 / 422 / 500
七类边界，且路由由各自独立的 `MountClientReopen` / `MountClientNoticeFeed` 注册
（设计意图正是「与 `apiRoutes` 表条目同批落地」）。

## 3. 协调者接线步骤（4 条）

```
# cmd/api/routes.go 的 apiRoutes 追加（wired=true）：
{http.MethodPost, "/client/tickets/{id}/reopen",            authClient, "ticket",       true, ""},
{http.MethodPost, "/admin/tickets/{id}/reopen",             authAdmin,  "ticket",       true, ""},
{http.MethodGet,  "/client/notifications/feed",             authClient, "notification", true, ""},
{http.MethodPut,  "/client/notifications/{id}/read_state",  authClient, "notification", true, ""},
```

```go
// mountAPIRoutes 的 client 组：
handlers.ticketExtra.MountClientReopen(r)
handlers.notice.MountClientNoticeFeed(r)
// mountAPIRoutes 的 admin 组：
handlers.ticketExtra.MountAdminReopen(r)
// probeCovered 同步追加同三行
```

```
# api/openapi.yaml：四条 operation 的 x-implemented 置 true
clientReopenTicket / adminReopenTicket / clientGetNotificationsFeed / clientUpdateNotificationReadState
```

**当前状态（本批交付时）**：`go build ./...` / `go vet` / `go test` 与
`cmd/spectest`（335 条运行期路由 ↔ 331 个 spec 路径，全部一致）全绿；
上述接线仍为协调者待办——四条路由在接线前落回 503（不是启动 panic，
因为各自的 Mount 是独立方法，表里还没有条目时不会被 `verifyRouteTable` 判为漂移）。

## 4. 规范自检

- [x] 金额：本批无金额字段（重开与消息中心都不涉及金额）
- [x] 错误 `errs.WriteProblem`；成功 `httpx.NoContent` / `httpx.WriteJSON`
- [x] 分页 `httpx.ParsePage` + `httpx.NewPage`（feed 走统一信封）
- [x] 身份只从 claims 取；越权与不存在统一 404
- [x] 域之间不互相 import（ticket / notification 各自独立）
- [x] `http.go` 不写 SQL；SQL 全在 `cmd/adapter/`
- [x] 未改 `internal/gen/**`、`db/gen/**`、`db/migrations/**`、`cmd/api/routes.go`、`api/openapi.yaml`
- [x] Go 代码无 `_` 吞 error
- [x] `go build ./...` / `go vet` / `go test -count=1`（受影响包）全绿
- [x] `go run ./cmd/spectest` 通过（335 ↔ 331 全部一致）
