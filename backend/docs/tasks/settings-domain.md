# settings 域剩余端点（3 条）

> 批次：`settings-domain` · 日期：2026-11-21 · 状态：`DONE`（待协调者接线与生成）
>
> 归属域：`internal/platform/settings`（依据任务说明「settings/schedules → platform」）。

## 1. 端点清单（来源 `docs/pending-by-domain.json`，domain=settings，共 3 条）

| operationId | 方法与路径（相对 `/api/v1`） | 状态 |
| --- | --- | --- |
| `adminListSettings` | `GET /admin/settings?group=` | 已实现 |
| `adminUpdateSettings` | `PUT /admin/settings` | 已实现 |
| `adminUpdateSettingSecret` | `PUT /admin/settings/{group}/secrets/{key}` | 已实现（204） |

**无 skipped**：三条所需存储 `platform_settings` 已由迁移 `000041_platform_and_schedule.up.sql`
建好，四条 SQL 已登记在 `db/queries/platform/settings.sql` 且已生成到
`db/gen/settings.sql.go`。本批**没有**新增迁移或查询。

## 2. 交付文件

| 文件 | 内容 |
| --- | --- |
| `internal/platform/settings/model.go` | 分组/键/值归一化、敏感键表、插件键表、分组默认值、视图类型 |
| `internal/platform/settings/validate.go` | `automation` 调度校验、`log_archive` 键闭集与路径校验、视图合成 |
| `internal/platform/settings/service.go` | `Repository` / `SecretCipher` / `AuditWriter` 契约 + 三个用例 |
| `internal/platform/settings/http.go` | 3 条管理端路由、身份校验、错误映射 |
| `internal/platform/settings/settings_test.go` | 领域 + HTTP 层测试（含 401 / 403 / 404 / 409 / 422 / 500） |
| `cmd/adapter/settings.go` | `SettingsRepo` / `SettingsSecretCipher` / `SettingsAuditRepo` |
| `cmd/adapter/settings_test.go` | sqlmock：语句文本 + 参数顺序 + 扫描目标；密文互操作；审计脱敏 |

## 3. 行为口径（与旧 Laravel 的对照）

| 维度 | 旧实现 | Go 实现 | 一致性 |
| --- | --- | --- | --- |
| 存储 | `settings.group_key/item_key/item_value` | `platform_settings.group_key/item_key/item_value` | 同构 |
| 敏感键词表 | `Setting::SENSITIVE_KEYS`（7 个） | `sensitiveKeys`（逐字一致） | 一致 |
| 敏感项加密 | `enc:` + `Crypt::encryptString` | `enc:` + `LaravelCryptCipher.Encrypt`（与 `apauth` 解密逐字节对称） | **互操作已验证** |
| 空敏感值 | 保存时丢弃（保留旧值） | 批量更新丢弃；secrets 端点拒绝空值 | 一致 |
| 插件接管键 | `PLUGIN_SETTING_KEYS` 过滤 | 同名表；列表隐藏、保存静默跳过 | 一致 |
| 插件接管组 | `message_limit` 只读 | 写入返回 409 | 更严格（旧系统静默忽略写入） |
| 未知分组 | 静默返回空列表 | 404（未知且库里无行） | **有意收紧**，见下 |
| `automation` 校验 | 周期闭集 + 时间对齐 + 整数范围 | 逐条对齐 | 一致 |
| `log_archive` 校验 | 键闭集 + 绝对路径 + 整数范围 | 逐条对齐（额外接受 Windows 盘符） | 一致 |
| 列表默认值 | 仅 `account_policy` / `log_archive` / `traffic_package` | 同 | 一致 |
| 审计 | `operationLogService->writeSecretReveal` 等 | `platform_activity_logs`，只记键名 | 等价（动作名不同，见 §5） |

### 有意的差异

1. **未知分组 404（而非空列表）**。旧系统对任何 `group` 都回空列表，这使
   「分组名拼错」与「该分组尚无配置」在响应上无法区分；同时它让写入面变成
   「任意字符串都能新建一个设置分组」。Go 侧改为：已知分组放行；未知分组但
   库里已有行也放行（历史分组）；其余 404。
2. **`group` 查询参数必填**。契约声明为可选，但本实现不支持全表导出
   （`db/queries/platform/settings.sql` 文件头已说明理由：一次调用不得拉走
   全部密钥）。缺参返回 422 而不是空列表。
3. **secrets 端点非敏感键 404**。旧系统用 42200。新契约只声明了 403；
   本实现按「路径资源标识不存在」取 404，与全局语义一致。

## 4. 响应形状（**契约差异，需协调者处理**）

契约里三个端点的 200/204 响应 schema **不带信封**（`data` 直接是
`SettingGroup` 的值），但全仓成功出口 `httpx.WriteJSON` 恒加
`{code,message,data}` 信封。本实现**沿用信封**，理由：

- ADR-014 §4.1 明确「所有 2xx 都有 code/message/data」；
- 前端 `pages/settings/index.vue` 的 `normalizeSettings` 同时接受数组与
  `{list:[...]}`，信封的 `data` 是后者，已兼容；
- 手工拼不信封的 JSON 会绕开唯一成功出口，违反 API 契约规则。

**协调者 Todo**：把 `api/openapi.yaml` 的 `/admin/settings`（GET/PUT）与
`/admin/settings/{group}/secrets/{key}` 三个响应改为与全仓一致的
`allOf: [Envelope, {properties: {data: $ref: SettingGroup}}]` 写法，
再重跑 `npm run gen:api-types`。

## 5. coordinatorTodo

1. **接线**（本批禁改 `cmd/api/routes.go`）：
   - `apiRoutes` 增 3 条：`{GET, "/admin/settings", authAdmin, "platform", true, ""}`、
     `{PUT, "/admin/settings", authAdmin, "platform", true, ""}`、
     `{PUT, "/admin/settings/{group}/secrets/{key}", authAdmin, "platform", true, ""}`；
   - `apiHandlers` 增 `settings *settings.Handler` 字段；
   - `mountAPIRoutes` 管理端组内加 `if handlers.settings != nil { handlers.settings.MountAdmin(r) }`；
   - `probeCovered` 同步加一行，否则 `verifyRouteTable` 启动期 panic；
   - `buildHandlers` 构造：
     ```go
     settingsRepo, err := adapter.NewSettingsRepo(db)
     settingsCipher, err := adapter.NewSettingsSecretCipher(cryptoCfg.AppKey)
     settingsAudit, err := adapter.NewSettingsAuditRepo(db)
     settingsSvc, err := settings.NewService(settings.ServiceDeps{
         Repo: settingsRepo, Cipher: settingsCipher, Audit: settingsAudit,
     })
     h.settings, err = settings.NewHandler(settings.Deps{
         Service: settingsSvc, ClaimsFrom: claimsFromContext,
     })
     ```
   - **`APP_KEY` 未配置时**构造会失败。参照 `apiKeyAdmin` 的既有降级粒度：
     把整组 3 条路由标 `wired=false, missing="APP_KEY 未配置"`（503），
     而不是让整个 API 起不来。也可以让 `NewSettingsSecretCipher` 失败时
     只跳过 secrets 端点、保留读与批量更新——但那需要 Handler 支持可选
     加密器，属额外设计，本批未做（fail-closed 更安全）。
2. **契约收口**：见 §4（信封形状）。
3. **权限码未校验**：契约描述提到 `settings.view` / `settings.secret_reveal`，
   Go 侧 `authz.RequireScope` 至今零调用（全仓同款缺口）。前端已按权限码
   隐藏入口，服务端这层待角色词表迁入 Go 后统一补。
4. **插件接管组的写路径**：旧系统把 `sms_access_key` / `alipay_private_key` 等
   键交给插件写。Go 侧插件运行时还没有写设置能力，因此本批**允许**经
   secrets 端点写入这些键——否则这些配置在 Go 侧没有落点。插件接管落地后
   应改为「接管组拒绝管理端写入」，避免两边都能写。
5. **审计 action 名**：本批用 `settings.update` / `settings.secret_update`。
   旧库用 `operationLogService->writeSecretReveal`（module=`setting`）。
   若运营的审计筛选依赖旧 action 名，需在此对齐。
6. **未实现 `settings.secret_reveal`（读取明文）**：契约里没有该端点，
   本批也不打算实现——域层没有 `Decrypt` 能力是刻意的（见 `service.go` 的
   `SecretCipher` 注释）。若产品需要「查看密钥」，要单独立项并加审计。

## 6. 验证命令与结果

```powershell
cd E:\caiwu\backend
$env:GOTOOLCHAIN="local"; $GO="C:\Users\cerbo\go\pkg\mod\golang.org\toolchain@v0.0.1-go1.26.11.windows-amd64\bin\go.exe"
& $GO build ./...                    # 通过
& $GO vet ./internal/platform/settings/ ./cmd/adapter/   # 通过
& $GO test -count=1 ./internal/platform/settings/        # ok
& $GO test -count=1 ./cmd/adapter/ -run TestSettings     # ok
& $GO test -count=1 ./...            # 全仓通过
```

`golangci-lint run ./internal/platform/settings/...`：**0 条**。
`cmd/adapter/settings.go`：仅 1 条 `G115`（uint64→int64），与全仓既有
24 处同款（gosec 不识别 `> 1<<63-1` 形式的守卫），非 CI 门禁项。

## 7. 测试覆盖（任务要求的四类 + 扩展）

| 类别 | 用例 |
| --- | --- |
| 成功 | `TestListMaskesSensitiveValues`、`TestListKnownGroupWithoutRowsReturnsDefaults`、`TestUpdateWritesValuesAndAudits`、`TestUpdateSecretEncryptsAndHidesValue`、`TestUpdateAcceptsAutomationValidSchedule`、`TestUpdateLogArchiveAcceptsWindowsPath`、`TestSettingsListByGroupScansRows`、`TestSettingsUpsertGroupInTx`、`TestSettingsSecretCipherAddsLaravelPrefix` 等 |
| 401 | `TestSettingsRequiresAdminClaims`（3 条端点全查） |
| 403 | `TestSettingsRequiresAdminClaims`（client 令牌）、`TestSettingsRejectsNonNumericSubject`（主体非数字/为 0） |
| 404 | `TestListUnknownGroupWithoutRowsIs404`、`TestUpdateUnknownGroupIs404`、`TestUpdateSecretRejectsNonSensitiveKey`、`TestUpdateSecretUnknownGroupIs404` |
| 409 | `TestUpdatePluginOwnedGroupIs409`、`TestUpdateSecretPluginOwnedGroupIs409` |
| 422 | `TestListMissingGroupIs422`、`TestListRejectsInvalidGroupName`、`TestUpdateRejectsPlaintextSecret`、`TestUpdateRejectsNonScalarValue`、`TestUpdateRejectsBadKeyName`、`TestUpdateMissingValuesIs422`、`TestUpdateRejectsAutomationBadSchedule`、`TestUpdateOnlyModeKeepsCurrentTime`、`TestUpdateLogArchiveRejectsUnknownKey`、`TestUpdateLogArchiveRejectsRelativePath`、`TestUpdateSecretRejectsEmptyValue`、`TestUpdateSecretRejectsTooLongValue`、`TestUpdateSecretBadKeyNameIs422` |
| 500 | `TestListRepoFailureIs500`、`TestUpdateRepoFailureIs500`、`TestUpdateSecretEncryptFailureIs500`、`TestUpdateSecretRepoFailureIs500` |
| fail-closed | `TestConstructorsFailClosed`、`TestNewSettingsRepoRejectsNilDB`、`TestSettingsRepoZeroValueFails`、`TestSettingsAuditZeroValueFails`、`TestSettingsSecretCipherZeroValueFails`、`TestSettingsSecretCipherRejectsBadKey` |
| 旁路语义 | `TestUpdateAuditFailureDoesNotBreakSave` |

**响应不含 PII 与密钥**：`TestListMaskesSensitiveValues` 断言整个响应体不含
敏感值明文；`TestSettingsAuditWritesKeyNamesOnly` 断言审计只落键名；
`TestSettingsAuditRedactsPII` 断言分组名里的手机号被 `audit.Redact` 脱敏。

## 8. 规范自检

| 检查项 | 结果 |
| --- | --- |
| 域之间不互相 import | ✅ 只 import `platform/authz`、`platform/errs`、`platform/httpx`、`platform/audit`（均为 platform 内横切） |
| 跨域经 `cmd/adapter/` 桥接 | ✅ 持久化实现全在 `cmd/adapter/settings.go` |
| 未改 `internal/gen/**`、`db/gen/**`、`db/migrations/**`、`cmd/api/routes.go`、`api/openapi.yaml` | ✅ 五个禁改项零改动 |
| 金额 int64 | 本域无金额字段 |
| 错误 `errs.WriteProblem`、成功 `httpx.WriteJSON` | ✅ 唯一出口 |
| 分页 `httpx.ParsePage` + `NewPage` | 本域契约无分页参数（按分组返回全量），不适用 |
| 身份只从 claims 取；越权 404 | ✅ `requireAdmin` / `adminID`；非敏感键走 secrets 端点 404 |
| 构造器 fail-closed | ✅ `NewService` / `NewHandler` / `NewSettingsRepo` / `NewSecretCipher` / `NewAuditRepo` 全部 nil 拒绝 |
| 仓储查询写进 `db/queries/<域>/*.sql` | ✅ 复用 `db/queries/platform/settings.sql`（本批未新增语句） |
| Go 改动后 `build:api` + `test:api` | ✅ 见 §6 |
| `db/gen/**` 未手改 | ✅ |
| 未 commit / push | ✅ |

## 9. 已知限制

- **未做真实 MySQL 集成测试**：本批域层与适配器都用替身/sqlmock 覆盖
  （与 `archive` / `database` 两域同款）。`ON DUPLICATE KEY` 的真实语义由
  迁移期人工验收；若需要，应加 `//go:build integration` 用例。
- **`traffic_package_catalog.items` 等 JSON 字符串值**：本域把它们当普通
  字符串存（前端自己 `JSON.stringify`）。不做 JSON 解析校验——一旦服务端
  开始理解某个键的 JSON 结构，就等于给那一类键开了隐式 schema，
  与「设置是自由键值」的定位冲突。
- **大小写**：键名与分组名只允许小写。旧库若存在大写键（`item_key` 是
  `utf8mb4_unicode_ci`，查找不区分大小写），列表能正常读出，但**写回**时
  会新建一条小写键。迁移前应核对 `SELECT DISTINCT item_key FROM settings`
  是否全小写。
