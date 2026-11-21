# 批次 sms-domain-readonly

**状态**：DOING（3-C 模板 / 3-D 消息的只读部分已落地，待协调者收口接线）
**建立**：2026-11-21

## 0. 分片进度

| 子批次 | 文件 | 状态 |
| --- | --- | --- |
| 3-A 账户 | `internal/sms/model.go` + `account.go`、`api.go` | 领域+HTTP 已写，待接线 |
| 3-A 资源包 | `internal/sms/package.go`、`cmd/adapter/sms_package.go` | 领域+HTTP+适配器已写，待接线 |
| 3-B 签名 | `internal/sms/signature.go`、`api.go` | 领域+HTTP 已写，待接线 |
| **3-C 模板（只读）** | `internal/sms/template.go`(+`_test`)、`cmd/adapter/sms_message.go`、`db/queries/sms/sms_message.sql` | **完成** |
| **3-D 消息（只读）** | `internal/sms/message.go`(+`_test`)、同上适配器与 SQL | **完成** |
| HTTP 层（模板/消息） | `internal/sms/http.go` | **未建**（见 §9） |

## 9. 3-C / 3-D 只读部分的交付边界（2026-11-21）

已实现（领域层 + 适配器 + SQL，不含 HTTP）：

| 端点 | 领域方法 | 适配器 |
| --- | --- | --- |
| `GET /client/sms/templates` | `TemplateReadService.List` | `SMSReadRepo.ListTemplates` |
| `GET /client/sms/templates/platform` | `.ListPlatform` | `.ListPlatformTemplates` |
| `GET /client/sms/templates/{id}` | `.Get` | `.GetTemplate` |
| `GET /client/sms/messages` | `MessageReadService.List` | `.ListMessages` |
| `GET /client/sms/messages/{id}` | `.Get` | `.GetMessage` |
| `GET /client/sms/messages/{id}/recipients` | `.ListRecipients` | `.GetMessage` + `.ListRecipients` |
| `GET /client/sms/messages/aggregates` | `.Aggregates` | `.AggregateMessages` |

交付物：

- `internal/sms/template.go` / `template_test.go`
- `internal/sms/message.go` / `message_test.go`
- `cmd/adapter/sms_message.go` / `sms_message_test.go`
- `db/queries/sms/sms_message.sql`

**未交付**：`internal/sms/http.go`（另一位 agent 正在建）。上述七个端点在
`routes.go` 接线前，需要 http.go 提供参数解析与响应写出；本批的领域方法与
装配约定已写在两个 `.go` 文件末尾的「装配清单」注释里。

**已知契约缺口**（需协调者决定是否改 `api/openapi.yaml`）：

- `SmsMessage.signature_id` / `template_id` 在 spec 里是必填 `string`，但
  落库列可空（直发正文批次无模板、未指定签名无签名）。当前实现输出 `""`。
  建议改为 `['string', 'null']`。
- `SmsTemplate.signature_id` / `signature_name` 在 spec 里可为 null，而
  `sms_templates` 表没有签名列——恒输出 `null`（旧实现同）。

## 1. 目标

从零建立 `internal/sms` 域，实现 `client/sms` 中**不依赖上游网关**的只读端点。这是 sms 域的第一批（架构骨架 + 只读查询）。

> **端点数订正（2026-11-21）**：早期文档写「47 个」，实测 spec 里含 `/sms` 的路径共 49 条，
> 另有 3 条 `open/sms/*` 与 1 条 `client/auth/codes/sms`（属认证域）。
> 以 `api/openapi.yaml` 为准，不再手写总数。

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
