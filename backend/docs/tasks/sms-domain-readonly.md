# 批次 sms-domain-readonly

**状态**：TODO
**建立**：2026-11-21

## 1. 目标

从零建立 `internal/sms` 域，实现 `client/sms` 中**不依赖上游网关**的只读端点。这是 47 个 sms 端点的第一批（架构骨架 + 只读查询）。

## 2. 范围（白名单）

允许新建：

- `backend/internal/sms/model.go`
- `backend/internal/sms/account.go` + `_test.go`
- `backend/internal/sms/signature.go` + `_test.go`
- `backend/internal/sms/template.go` + `_test.go`
- `backend/internal/sms/message.go` + `_test.go`
- `backend/internal/sms/package.go` + `_test.go`
- `backend/internal/sms/http.go` + `_test.go`
- `backend/internal/sms/api.go`（域导出面）
- `backend/cmd/adapter/sms.go` + `_test.go`
- `backend/db/queries/sms/sms.sql`

禁止修改：`cmd/api/routes.go`、`internal/gen/**`、`db/gen/**`（协调者收口）、其它域、`db/migrations/**`（表已存在）。

## 3. 端点清单（本批 12 个只读）

| 端点 | 数据源 |
| --- | --- |
| `GET /client/sms/account` | `sms_accounts` |
| `GET /client/sms/signatures` | `sms_signatures` |
| `GET /client/sms/signatures/{id}` | 同上 |
| `GET /client/sms/templates` | `sms_templates` |
| `GET /client/sms/templates/platform` | 同上（`scope='platform'`） |
| `GET /client/sms/templates/{id}` | 同上 |
| `GET /client/sms/messages` | `sms_messages`（000039 新建） |
| `GET /client/sms/messages/{id}` | 同上 |
| `GET /client/sms/messages/{id}/recipients` | `sms_message_recipients` |
| `GET /client/sms/messages/aggregates` | `sms_messages` 聚合 |
| `GET /client/sms/packages` | `sms_resource_packs` |
| `GET /client/sms/packages/{id}/transactions` | `sms_pack_transactions` |
| `GET /client/sms/packages/catalog` | `sms_package_skus` |
| `GET /client/sms/access_info` | `sms_accounts` + 配置 |

## 4. 不在本批（后续批次）

- `POST /client/sms/test_sends` —— 需上游发送能力
- `POST /client/sms/signatures/{id}/sync` —— 需上游签名同步
- `POST /client/sms/packages/orders` —— 需 billing 下单链路
- `PATCH /client/sms/settings/*` —— 写配置，需单独批次
- `admin/sms/*` 18 个 —— 管理端批次
- `open/sms/*` 4 个 —— 需 API 密钥鉴权

## 5. 关键约束

- **域隔离**：`internal/sms` 不 import 其它业务域
- **手机号脱敏**：列表只回 `recipient_masked`，完整号码只在详情且需权限
- **金额 int64 分**：`unit_price_cents` / `balance_cost_cents` 直接映射
- **状态闭集**：`status` 用 `CHECK` 约束的值域，未知值原样透传（历史数据可能有）
- **分页**：列表用 `httpx.NewPage`，总数与列表同 WHERE

## 6. 验证

```powershell
cd E:\caiwu\backend
$env:GOTOOLCHAIN="local"
& $GO build ./...; & $GO vet ./...; & $GO test -count=1 ./internal/sms/ ./cmd/adapter/
```

## 7. 验收

- [ ] 14 个端点返回 200，四类测试齐备
- [ ] 手机号脱敏有测试证明（响应里不含完整号码）
- [ ] 越权（他人租户）返回 404
- [ ] `go build/vet/test` 全绿
- [ ] 两份冷启动审查

## 8. 风险

- `sms_messages` 的 34 列里有多列计费字段，**不能全部下发**：需按 spec 裁剪
- `sms_accounts` 的余额口径与 finance 域不同（资源包余额 vs 现金余额），不要混淆
