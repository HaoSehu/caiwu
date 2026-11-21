# 批次 verifications-admin

**状态**：DONE（实现 + 测试）；**装配层未接线**（`cmd/api/routes.go` 与
`api/openapi.yaml` 的 `x-implemented` 由协调者收口）
**建立**：2026-11-21
**最近复核**：2026-11-22（补测 + 修正 `verification_status_label` 口径，见 §3.10）

## 1. 目标

补齐 `verifications` 域的 3 个 pending 端点（`docs/pending-by-domain.json`）：

| operationId | 方法/路径 |
| --- | --- |
| adminListVerifications | GET `/api/v1/admin/verifications` |
| adminGetVerification | GET `/api/v1/admin/verifications/{user_id}` |
| adminUnbindVerification | POST `/api/v1/admin/verifications/{user_id}/unbindings` |

对应旧实现：`old_backend/app/Http/Controllers/Admin/V2/VerificationController.php`
的 `index` / `show` / `unbind`（旧路由 `routes/v2-admin.php:198-205`）。

真实域包：**identity**（实名状态挂在 `identity_users`，与
`admin*IdentityVerifications` 同域同表）。

## 2. 落点

| 层 | 文件 |
| --- | --- |
| 领域服务 | `internal/identity/verification_admin.go`（新增） |
| HTTP 层 | `internal/identity/verification_admin_http.go`（新增） |
| 适配器（解绑 CAS 写） | `cmd/adapter/identity_verification_admin.go`（新增） |
| SQL 声明 | `db/queries/identity/verification.sql`（追加 `UnbindUserVerification`） |
| 测试（域，四类 + 409/422） | `internal/identity/verification_admin_test.go`（新增，661 行） |
| 测试（适配器 sqlmock） | `cmd/adapter/identity_verification_admin_test.go`（新增） |
| 路由 / 装配 | **未改**（硬规则禁止触碰 `cmd/api/routes.go` 与 `api/openapi.yaml`） |

## 3. 关键裁决

### 3.1 列表复用既有只读投影，不新建第二份查询

`internal/identity/admin_ops.go` 的 `VerificationDirectory.ListVerifications`
已经是「已提交实名（status 1/2/3）+ 脱敏列」的分页投影，与新契约
`adminListIdentityVerifications` 共用。本批的 `adminListVerifications` 复用同一
接口与同一个 `parseVerificationListQuery` 白名单，**只在 DTO 映射时补脱敏**
（见 3.3）。新增一份 SQL 会得到两份会漂移的「审核队列边界」。

### 3.2 解绑写 `verification_status = 0`，不是旧库的 `5`

`identity_users.verification_status` 的 CHECK 闭集是 **0..3**
（`db/migrations/000014_identity.up.sql` 的 `ck_user_verification_status`），
旧库的 `VERIFICATION_STATUS_UNBOUND = 5` **存不进去**。数据层只有一种表达：
回到 0 + 把解绑原因写进 `verification_message`。

同时**必须清空**两列（`UnbindUserVerification` 的 SQL 已钉死）：

| 列 | 不清空的后果 |
| --- | --- |
| `verification_certify_id` | 迟到的渠道回调按该 ID 匹配，会把已解绑用户写回「已认证」 |
| `verified_at` | 报表把已解绑用户继续算进「已认证」 |

### 3.3 姓名脱敏：列表与详情同一口径（与旧库有差异）

旧库列表与详情都调 `AdminPrivacy::name()`，口径是「保留首字 + 其余全 `*`」
（`王某某` → `王**`）。本实现两处都用域内唯一的 `MaskRealName`
（首尾各留 1 字，`王某某` → `王*某`）。

**差异有意**：同一种脱敏出现两份实现，迟早漂移成两种泄露强度。选 `MaskRealName`
而不是新写一份 `AdminPrivacy` 等价物，理由见 `verification_admin_http.go` 的注释。

### 3.4 证件号：`id_card` 恒 null，`id_card_masked` 取会话

`identity_users.id_card_encrypted` 是密文，平台无解密设施（无 KMS、
`LegacyEncrypted` 未实现）。两条看似可行的替代路径都被拒绝：

- 回显密文：密文形似 Base64，前端会当证件号展示，既不报错也不为空；
- 从密文推导掩码：仍泄露密文前缀。

可用来源是 `identity_verification_sessions.id_number_masked`（提交时算好的
「前 4 后 4」，明文从未落库）。从未发起过会话的老用户 → `null`，不是错误。

### 3.5 409 vs 404 vs 422

| 情形 | 状态码 | 理由 |
| --- | --- | --- |
| 会员不存在 / 已软删 | 404 `PLT_NOT_FOUND` | 资源不存在 |
| 路径参数非正整数 | 422 `PLT_VALIDATION_FAILED` | 请求写错了；当 404 会让客户端以为用户已删 |
| 会员未认证却要解绑 | 409 `IDN_CONFLICT` | 参数没错，是对象状态不允许 |
| 解绑 CAS 0 行（并发） | 409 `IDN_CONFLICT` | 正常并发结果，刷新后重试 |
| 解绑原因 <10 或 >500 字 | 422 `PLT_VALIDATION_FAILED` | 字段级校验 |
| 仓储故障 | 500 `PLT_INTERNAL` | **不得**退化成 409（会把 DB 故障伪装成并发） |

### 3.6 审计：写在业务成功之后，失败只 WARN

与 `ServiceOpsHandler.auditStatusChange` 同一裁决：状态已落库，此时返回 500
会让运营重试并困惑；但也不能静默——`warnAuditFailure` 带 actor / target /
error 落 WARN。

审计说明**只含脱敏姓名与原因**；`IdentityServiceOpsRepo.appendActivity` 会在
落库前再过一遍 `audit.Redact`（手机号/邮箱/证件号/银行卡）。

### 3.7 `privacy.view_raw` 未读取（已知缺口）

旧库用它解锁明文证件号。Go 侧没有明文，读该权限没有可解锁的内容。
接入解密设施后应在 `verification_admin_http.go` 加受该权限保护的分支，
**不得**把密文当作「原始值」返回。

### 3.8 解绑原因的存储口径（2026-11-21 补充修正）

契约（openapi `adminUnbindVerification`）允许 `reason` 为 **10..500** 字，
而 `identity_users.verification_message` 是 **VARCHAR(255)**。直接透传会得到：

- 256..500 字的合法请求 → MySQL 严格模式 1406 → `PLT_INTERNAL` 500。

裁决：**校验仍按契约收到 500**，入库前经 `verificationMessageForStorage`
截断到 254 字 + `…`（明确标记被截断），**审计保留完整原因**
（`platform_activity_logs.description` 是 TEXT）。不改列宽的原因：加宽
`identity_users` 需要迁移，而解绑原因本身不需要完整落在用户热表上。

### 3.9 展示名脱敏（2026-11-21 补充修正）

`display_name` 是会员自填字段，大量用户直接填真实姓名 / 邮箱 / 手机号。
旧库 `AdminPrivacy::displayName` 在「展示名 == 实名 / 邮箱 / 手机号」时套对应掩码；
初版实现原样返回，等于**列表页比实名详情页更宽松**。

现在统一走 `maskAdminDisplayName`：

| 情形 | 掩码 | 例 |
| --- | --- | --- |
| 等于实名 | `MaskRealName` | 王某某 → 王*某 |
| 等于/形如邮箱 | 本地部分首字符 + `***` + 域名 | a***@example.com |
| 等于/形如手机号（11 位纯数字） | 前 3 后 4 | 138****5678 |
| 其它昵称 | 原样 | 老王 |

「形态识别」不是多余的：列表投影（`VerificationSummary`）有意不含邮箱/手机号
原值，只靠等值比较会让「展示名就是手机号」的会员在列表页原样漏出。

### 3.10 `verification_status_label` 是中文文案，不是枚举副本（2026-11-22 修正）

初版实现把 `verification_status_label` 赋成 `adminVerificationLabel(...)`，
即与 `verification_status` **同一个值**（`approved`）。这是错的：

- 旧契约里该字段来自 `User::verificationStatusLabel()`，返回的是
  「未认证 / 待认证 / 已认证 / 认证失败」；
- 两字段同值让 `_label` 完全冗余——更糟的是，从旧系统切过来的管理端页面
  会直接把 `approved` 当文案渲染给运营看，而这条「与旧后端一致」的迁移要求
  在测试里**没有任何断言**。

现在由 `verificationStatusDisplayLabel` 显式维护中文标签表，逐状态与旧库
对齐（未知状态 → 「未知」，不回数字：数字会被前端再解析成状态码）。
`verification_status` 保持机器枚举 `none` / `pending` / `approved` / `rejected`
不变，前端筛选与分支仍按它工作。

## 4. 验证

```
go build ./internal/identity/ ./cmd/adapter/            # 通过
go vet ./internal/identity/ ./cmd/adapter/              # 通过
go test -count=1 ./internal/identity/ ./cmd/adapter/    # 通过
go test -race -count=1 ./internal/identity/ ./cmd/adapter/   # 通过
go run ./cmd/spectest                                   # 契约核对通过（328 路由 / 331 spec 路径）
```

**2026-11-22 复核**：`go build ./...` 与 `go test ./cmd/api/` 当前**失败**，
原因在 `internal/content/site.go`（`smsPacks` 字段未在 `SiteHandler` / `SiteDeps`
上声明）——与本批无关的既有破损，未修改（边界只到 `internal/identity/**`、
`cmd/adapter/`、`db/queries/identity/**`）。已记入 coordinatorTodo。

测试覆盖（`verification_admin_test.go`）：

| 类别 | 用例 |
| --- | --- |
| 成功 | 列表分页/脱敏、空页 `[]`、详情（姓名脱敏 + 证件掩码 + 渠道 ID）、无会话详情、解绑 204 + 状态 + 审计 |
| 401 | 三个端点匿名，且未触达写路径 |
| 403 | 三个端点各自：client 令牌 → 403 且未触达读写路径；主体非数字 |
| 404 | 会员不存在、已软删、解绑不存在会员 |
| 409 | 未认证不可解绑、CAS 0 行 |
| 422 | 原因过短/过长/空/缺字段/未知字段/非法 JSON；详情与解绑两条路径的非法 `user_id`；列表 `status` 非白名单；`page` / `page_size` 越界或非数字（且均未查库） |
| 500 | 目录故障（不泄露内部细节）、会话故障、仓储故障、会员查询故障（后者断言不再查会话） |
| 边界 | 原因恰好 10 / 500 字、审计失败不推翻业务、零值服务守卫 |
| 列宽收敛 | 300 字原因入库 ≤255 且带 `…`、审计保留全文；恰好 255 字不截断 |
| 展示名脱敏 | 等于实名 / 邮箱 / 手机号的展示名在列表与详情都脱敏；形态识别兜住列表 |
| 状态标签 | `verification_status_label` 逐状态等于旧库中文文案（未认证/待认证/已认证/认证失败/未知） |
| SQL 同源 | `db/queries/identity/verification.sql` 的 `UnbindUserVerification` 与适配器常量语句本体逐字一致；声明文件无 `sqlc.slice` |

## 5. 待协调者完成

1. `cmd/api/routes.go`：构造 `NewIdentityVerificationAdminRepo` +
   `NewVerificationAdminService` + `NewVerificationAdminHandler`，
   在管理端分组内 `MountAdmin`，并登记 3 条路由（auth=admin, wired=true）。
   装配片段见 [api-index.md 对应小节](../../../docs/architecture/api-index.md)。
   更省事的入口：`identity.NewAdminExtensionHandler(identity.AdminExtensionDeps{...})`
   一次把会员等级 / 实名 / 服务状态刷新三组挂上（见
   `internal/identity/admin_extension_wiring.go` 的装配清单）。
2. `api/openapi.yaml`：三个 operation 的 `x-implemented` 改 `true`
   （**必须与第 1 步同批**：spectest 双向比对，只改一边会失败）。
3. `npm run gen:api-types`（契约未改字段，预期无 diff）。
4. **另需处理（非本批引入）**：`internal/finance/stuck_replay.go` 在
   `go test -race ./cmd/adapter/` 与部分构建下报
   `body redeclared in this block`（551 与 572 行同名 `err` 之外的第二处
   `body` 声明；普通 `go build ./...` 通过）。这条会导致 CI 的
   `go build ./...` / `go test -race` 门禁不稳定，属 finance 域的既有破损。
