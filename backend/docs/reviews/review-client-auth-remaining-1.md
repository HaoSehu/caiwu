# 审查报告（第 1 道：安全优先）

审查对象：会员认证剩余 13 个端点（refresh token / 验证码登录 / 注册 / 重置密码 / 换绑手机·邮箱 / 通知偏好读写 / 支付宝账号读写 / 发短信·邮件验证码 / 验证码配置）。

审查材料（全部只读，未修改任何代码）：

- `backend/internal/identity/client_auth_extra.go`（2536 行）
- `backend/internal/identity/client_auth_extra_test.go`（1954 行）
- `backend/cmd/adapter/identity_auth_extra.go`（807 行）
- `backend/cmd/adapter/identity_auth_extra_test.go`（727 行）
- `backend/db/queries/identity/auth_extra.sql`（202 行）
- `backend/cmd/api/routes.go`（authExtra 装配 964–1009、1675–1677）
- `backend/cmd/api/auth_wiring.go`（`newAuthManager`，67–90）
- 交叉核对：`internal/platform/authz/{authz,codec,revoke}.go`、`internal/platform/errs/problem.go`、`internal/platform/httpx/{respond,middleware,realip}.go`、`internal/identity/{http,user,model,password,verification_model}.go`、`cmd/api/{main,main_test,refund_wiring_test,auth_wiring_test,route_dup_test}.go`、`db/migrations/000014_identity.up.sql`、`db/migrations/000035_identity_verification_challenges.up.sql`、`old_backend/app/{Http/Controllers/Client/V2/AuthController.php,Services/Auth/AuthService.php,Services/Messaging/VerificationChallengeService.php}`。

验证执行：

```
go test ./internal/identity/ -run 'Test(Refresh|Code|HTTP|SQL|Mask|Derive|AuthExtra|Login|Register|Reset|Change|Audit|JSON|New)' -count=1  → ok（22.7s）
go test ./cmd/adapter/ -run 'Test(SQL|Identity|Refresh|New)' -count=1                                              → ok（0.8s）
```

测试全绿本身不构成本次结论的依据——下文的 7 项阻断问题中，有 4 项在现有测试下**必然全绿**（见 E 节）。

---

## 结论

**REQUEST_CHANGES**

主干设计质量高于本仓平均水平，值得肯定的有：refresh 与 access 的**双重域分离**（密钥派生 + 双侧 typ 校验）、验证码摘要的 keyed HMAC + 常量时间比对、三条验证码路径的「先验码后查账号」、所有成功响应的脱敏、构造函数全面 fail-closed、全部 SQL 走 sqlc 占位符、`LockUser` 显式拒绝非事务调用。

但存在 7 项阻断性缺陷，集中在四类：

1. **刷新令牌的生命周期语义不成立**——会话吊销后 refresh 会复活，登出对 refresh 无效，轮换在并发下可换出两组令牌。这三条叠加，使「重置口令/改密/登出 = 凭据全部失效」这一安全承诺在实际运行中不成立。
2. **判重无锁**——`FOR UPDATE` 锁的是「自己」那行，锁不到「别人尚未占用的新号码」，并发注册/改绑仍可写出同号两个账号（SQL 与适配器注释均声称已解决，与事实不符）。
3. **资金账户（支付宝收款账号）改绑无任何二次验证**，契约描述明确要求，实现以 TODO 延后。
4. **安全审计未接线 + 一条必然触发的 PII 落日志路径**。

逐项答案见文末附录，与上面结论一一对应。

---

## 阻断性问题（必须修）

### B1 — 会话吊销后，刷新令牌最多 1 小时即「复活」

**位置**

- `backend/cmd/api/routes.go:1675-1677`（`managerSessionRevoker.RevokeAllSessions` → `authz.Manager.RevokeAllForSubject`）
- `backend/internal/platform/authz/authz.go:255-287`，关键行 `:270`：`expireAt := now.Add(m.accessTTL + clockSkew).UTC()`
- `backend/internal/platform/authz/revoke.go:44`（`MinWaterlineTTL = time.Hour`）、`:219`、`:349-351`
- 触发点：`backend/internal/identity/client_auth_extra.go:1271-1276`（重置口令后 `RevokeAllSessions`）
- 判定点：`backend/cmd/adapter/identity_auth_extra.go:763-774`（`RevokedRefresh` 把 `issuedAt` 交给 `authz.Revoked`，主体水位对 refresh 同样生效）

**问题**

`RevokeAllForSubject` 用 `accessTTL + clockSkew` 计算水位条目的过期时刻（默认 15min + 60s）。存储层还有一道下限保护 `MinWaterlineTTL = 1h`，所以水位条目**实际存活约 1 小时**。而刷新令牌的 TTL 是 `JWT_REFRESH_TTL`，默认 **7 天**（`internal/platform/config/config.go:313`）。

`Revoked` 的判定是 `ref.IssuedAt < waterline` 的数值比较，本身正确；但**条目一旦过期就被删除**（`MemoryRevoker.Revoked` 的 `if !now.Before(s.expire) { delete(...); return false }`；Redis 侧靠 `EXAT`）。条目删除后，早于水位签发的 refresh token 因为离自己的 `exp`（7 天）还远，**重新变为可用**。

**为什么是问题**

`ResetPassword` 的成功语义是「口令已重置，全部会话已吊销」（`openapi.yaml:781`、`client_auth_extra.go:1214,1271`）。实际效果是：攻击者若在受害者重置前持有 refresh token，**等 1 小时**即可换取新的 access token，并继续续期 7 天。改密（`user.go:357`、`:417`）、禁用（`admin.go:257`）、强制下线走的都是同一条 `RevokeAllForSubject`，全部受影响。

`authz.go:255` 的注释写着「超过这个时长后，早于水位的令牌本身也已自然过期」——这个假设对 15 分钟的 access token 成立，对 7 天的 refresh token **不成立**。根因是 `Manager` 只知道 `accessTTL`，不知道 `RefreshTTL`。

**建议改法（任一即可，优先 1）**

1. 把「刷新令牌的吊销」与「access 的吊销」拆成两套寿命：在 `identity` 侧新增一个 `RefreshWaterline`（`(subject, before, expireAt)`，`expireAt = now + RefreshTTL + skew`），`RefreshRevocationChecker` 同时查 authz 水位与它；`ClientAuthService.ResetPassword` 与换绑后同时写两套。改动落在本批次允许的文件内（`client_auth_extra.go` + `identity_auth_extra.go` + `auth_extra.sql`）。
2. 若允许改 `platform/authz`：给 `Manager` 增加 `WithRevocationTTL(d)`，`RevokeAllForSubject` 取 `max(accessTTL+skew, d)`；`buildHandlers` 传入 `jwtCfg.RefreshTTL`。
3. 兜底：在 `RefreshRevocationChecker` 的实现里，对「本次请求的 refresh 的 `exp` 晚于水位条目预期寿命」的情况一律拒绝（保守 fail-closed），并同步修正 `authz.go:255` 的注释。

**回归测试建议**：`TestResetPasswordThenRefreshAfterWaterlineTTL`——固定时钟，重置口令，推进 `MinWaterlineTTL + 1m`，用旧 refresh 刷新必须 401。当前没有任何测试覆盖这条（见 E16）。

---

### B2 — 登出不吊销刷新令牌

**位置**

- `backend/internal/identity/http.go:422-433`（`handleClientLogout` 只 `h.revoker.Revoke(r.Context(), c)`，吊销的是**当前 access token 的 jti**）
- `backend/internal/identity/client_auth_extra.go:2443-2473`（本批次已让验证码登录与注册签发 refresh token）
- 对照：`old_backend/app/Services/Auth/AuthService.php:428`（旧系统 `$user->tokens()->delete()`，即全部令牌）

**问题**

本批次之前，会员只有 access token，登出吊销 jti 是完整的。本批次让 `clientLoginByCode` 与 `clientRegister` 都返回 `refresh_token`（`writeLoginTokens`），但登出端点仍只吊销当前 access 的 jti，**没有吊销 refresh**。

**为什么是问题**

用户点「退出登录」后：access token 15 分钟内失效，但 refresh token 仍可在 7 天内换出新的 access token。对「在他人设备上登录后退出」「设备转手」这类场景，登出形同虚设。`client_auth_extra.go:2549-2551` 的 TODO REFRESH-LOGIN 讨论的是「口令登录还没签发 refresh」，与本问题方向相反——恰恰是签发了 refresh 的路径缺了登出吊销。

**建议改法**

`handleClientLogout` 在 `Revoke(jti)` 之后追加 `h.revoker.RevokeAllForSubject(ctx, authz.TypClient, c.Subject)`（与旧系统 `tokens()->delete()` 语义一致；同时能覆盖 refresh）。注意这会踢掉该用户所有设备——这正是旧系统的行为，且与 B1 共用同一套水位（B1 修复后同时生效）。

若要求「登出只踢当前设备」，则契约需要让客户端登出时提交 `refresh_token`，服务端按 jti 吊销；这条路要改 openapi，改动面更大。

**回归测试建议**：`TestLogoutRevokesRefreshToken`——登录拿到 refresh，登出，再用该 refresh 刷新必须 401。

---

### B3 — 刷新令牌轮换非原子：同一 refresh 可换出两组令牌

**位置**

- `backend/internal/identity/client_auth_extra.go:597-643`（`Rotate`）：`:609` 查撤销 → `:635` 作废旧 jti → `:638` 签发新令牌
- 实现层 `backend/cmd/adapter/identity_auth_extra.go:777-786`（`RevokeRefresh` → `authz.Revoker.Revoke`）
- `backend/internal/platform/authz/revoke.go:137-155`（`Revoke` 用 `SetNXAt`：**第二次吊销静默成功**）、`revoke.go:281-292`（`MemoryRevoker.Revoke` 直接覆盖写，同样不报「已被作废」）
- 作者已在 `client_auth_extra.go:62-64` 与 `:2536-2539` 登记为 TODO REFRESH-ATOMIC

**问题（回答 A1 的并发部分）**

两个并发请求持同一 refresh token：

1. 两个请求都执行 `RevokedRefresh`，此时旧 jti 尚未写入吊销列表，**都返回 false**；
2. 两个请求都执行 `RevokeRefresh`。Redis 侧 `SET NX` 让第二次成为 no-op 且**返回 nil**；Memory 侧直接覆盖写，也返回 nil。所以**两个都认为作废成功**；
3. 两个请求各自 `IssueRefreshToken`，各自返回一组 `(access_1, refresh_1)` 与 `(access_2, refresh_2)`。

**为什么是问题**

refresh token 轮换的核心价值是「一次性 + 重放检测」：旧令牌被用过一次后就失效，如果它第二次出现，说明令牌泄露。非原子轮换让这个价值归零——攻击者拿到 refresh 后，只要赶在受害者之前刷新一次，就能得到一把**永远不会被受害者刷新动作作废的** refresh token（它的 jti 与受害者的新 jti 不同，水位也覆盖不到未来签发时刻），从而长期维持访问，且受害者毫无感知。作者在 TODO 里写的「极端并发下」低估了它的可利用性：这是攻击者可以**主动制造**的并发，不需要巧合。

**建议改法**

给 `RefreshRevoker` 加「消费语义」而不是「幂等作废」：

```go
// 返回 consumed=true 表示本次调用真正把这把令牌从未作废推进到已作废。
// consumed=false 表示它已被别人作废（并发重放）→ 调用方必须 401。
type RefreshRevoker interface {
    RevokeRefresh(ctx context.Context, jti, subject string, expiresAt time.Time) (consumed bool, err error)
}
```

Redis 实现直接返回 `SetNXAt` 的 bool；Memory 实现用「存在性检查 + 写」在同一临界区返回。`Rotate` 改为：

```go
consumed, err := s.revoker.RevokeRefresh(...)
if err != nil { return nil, internal }
if !consumed { return nil, errs.New(errs.CodeIDNUnauthenticated, detailRefreshRejected) }
next, err := s.codec.IssueRefreshToken(...)
```

这样「先作废、后签发」变成真正的单赢家语义，且不依赖存储侧的新能力（`SetNXAt` 已经返回 bool）。

**回归测试建议**：`TestRefreshRotationIsSingleWinner`——用 `MemoryRevoker` + 真实 codec，两个 goroutine 同时 `Rotate` 同一 raw，断言恰好一个成功、另一个 401，且成功侧的新 jti 与失败侧不共存。现有 `memRevocation` 替身的 `RevokeRefresh` 只做 `append`，**无法表达作废失败**，需要先换成有状态实现（见 E16）。

---

### B4 — 并发注册 / 改绑可写出同号两个账号：`FOR UPDATE` 锁错了对象

**位置**

- `backend/db/queries/identity/auth_extra.sql:98-108`（`CountClientUsersByPhone/Email` 是**普通快照读**，不加锁）
- `backend/db/queries/identity/auth_extra.sql:114-121`（`LockClientUser` 是 `WHERE id = ? ... FOR UPDATE`，锁的是**调用方自己**那行）
- `backend/cmd/adapter/identity_auth_extra.go:471-492`（`LockUser` 的实现与注释：声称「行锁因此一直持有到提交」）
- `backend/internal/identity/client_auth_extra.go:1079-1085`（注册的 `InTx` → `ensureContactFree` → `InsertUser`）
- `backend/internal/identity/client_auth_extra.go:1145-1156` / `1194-1205`（改绑的 `InTx` → `LockUser` → `ensureContactFree` → `Update*`）
- `backend/db/migrations/000014_identity.up.sql:148-151`（`phone` / `email` **无唯一索引**，只有普通索引）

**问题**

判重靠 `SELECT COUNT(*) ... WHERE phone = ? AND deleted_at IS NULL AND id <> ?`。这是普通一致性读，在 InnoDB 的 REPEATABLE READ 下**不加任何锁**。`LockClientUser` 的 `FOR UPDATE` 锁的是 `id = 自己的 ID`，对「另一个用户 B 正在把 phone 改成 X」毫无约束——锁的对象不是被争用的资源。

具体两类竞态都成立：

- **两个不同用户并发改绑到同一号码**：A 锁 A 行、B 锁 B 行 → 各自 COUNT 都看到 0 → 各自 UPDATE 成功 → 号码 X 关联两个账号。
- **两个并发注册同号**：`InsertUser` 之前没有任何行可锁；两者 COUNT 都看到 0 → 都 INSERT。若 `account` 相同则撞 `uk_account`（1062，触发 B6）；若 `account` 不同（例如历史数据里 account 是邮箱、phone 是手机号）则**两个都成功**。

**为什么是问题**

`auth_extra.sql:114-116`、`identity_auth_extra.go:466-470`、`client_auth_extra.go:1080-1082` 三处注释都宣称该场景已由行锁解决，与实际行为不符。后果是数据完整性破坏：

- 验证码登录 `FindClientUserByPhone` 是 `ORDER BY id ASC LIMIT 1`（`auth_extra.sql:83`），只命中 id 较小的一个，另一个账号的手机号登录永久不可达；
- 重置口令同理只改到其中一个，另一个账号也无法通过手机号找回；
- 两个账号共享一个手机号，意味着「该号码的所有者」可以登录/重置**不属于自己**的账号（取决于 id 排序）。

**建议改法（优先 1）**

1. 把判重改成**加锁读**：新增 `SELECT id FROM identity_users WHERE phone = ? AND deleted_at IS NULL FOR UPDATE`（对它走 `idx_phone` 的等值区间加 next-key lock），与后续 UPDATE/INSERT 同事务。注意：`email` 同理，且**两次查询要按固定顺序**（先 phone 后 email 或统一只查一个）以避免死锁。
2. 若可以改迁移：加可空唯一索引表达「软删释放唯一性」，例如 `UNIQUE KEY uk_phone_active (phone, deleted_at)`（MySQL 唯一索引允许多个 NULL）或生成的 `active_phone` 列。这需要 `db/migrations` 改动，超出本批次文件清单，但它是唯一能对抗任意并发路径（包括本服务之外的写入）的方案。
3. 在 1 或 2 落地前，**必须**修正三处注释，不得声称已解决。

**回归测试建议**：按仓库规则（`.claude/rules/repository.md`「涉及真实 SQL 语义（视图、JOIN、约束）的，必须加 `//go:build integration` 实库用例」）补 `//go:build integration` 用例：两个并发事务改绑到同一号码，断言恰好一个成功。sqlmock 无法验证锁语义，所以当前测试覆盖不到这个缺陷（见 E16）。

---

### B5 — 支付宝收款账号改绑无二次验证（资金面）

**位置**

- `backend/internal/identity/client_auth_extra.go:2345-2387`（`handleUpdateAlipayAccount`：只做 `clientUserID` + 账号格式校验，**没有任何验证因子**）
- `backend/internal/identity/client_auth_extra.go:2541-2543`（TODO ALIPAY-REAUTH 已登记）
- `backend/api/openapi.yaml:927-947`（`clientUpdateAlipayAccount` 的 `description: 提现打款目标；修改需二次验证并写安全审计`，但请求体 `$ref: AlipayAccount` 无验证字段）
- 对照：`old_backend/app/Http/Controllers/Client/V2/AuthController.php:223-247`（旧系统要求 `password` + `code` 双因子，且 `LoginFlowService.verifyPasswordWithRiskControl` 带风控）

**为什么是问题（回答 A5 的关联面）**

这个字段是**提现打款的收款账号**（`db/migrations/000014_identity.up.sql:117` `alipay_account`，`old_backend/.../ReferralService.php:683` 用它作为打款账号）。只凭 access token 就能改，意味着：

- XSS / 令牌泄露 / 设备丢失 / 共享会话 → 攻击者把收款账号改成自己的 → 受害者下一次提现资金直接转入攻击者账户；
- 改绑本身是静默的（无口令、无验证码、无通知），受害者在下一次提现前不会察觉。

这比「换绑手机」（B4 之外的 A5）严重一档：换绑手机需要当前口令 + 新号验证码（`client_auth_extra.go:1133,1139`），而资金账号反而不需要任何因子。契约描述已经写明「需二次验证」，这是**未兑现的契约**，不是契约外的主张。

作者的理由是「本批次不允许改 openapi」。但事实是 `backend/api/openapi.yaml` 在本次工作区中已处于 modified 状态（`git status` 显示 `M backend/api/openapi.yaml`），并非只读文件；同批次的其它端点也已更新 `x-implemented`。该理由不成立。

**建议改法**

1. `openapi.yaml:927-947`：把请求体从 `$ref: AlipayAccount` 改为内联对象，在保留 `account` 的同时增加 `password`（required）与 `code`（required，新账号收到的验证码）。响应仍可复用 `AlipayAccount`（只读脱敏）。
2. `clientUpdateAlipayAccountRequest` 加 `Password string`、`Code string`；`handleUpdateAlipayAccount` 走 `verifyCurrentPassword` + `codes.Verify(PurposeBindPhone|BindEmail, ...)`（复用 `ClientAuthService` 的换绑逻辑）。
3. 补审计（审计本身也缺，见 B8）。
4. 若本次确实无法落地，**至少**应在契约里把该端点标为 `x-implemented: false` 并让网关 503，而不是暴露一个无防护的资金写接口。

---

### B6 — 注册 `uk_account` 1062 的 cause 把**完整账号**写进日志

**位置**

- `backend/cmd/adapter/identity_auth_extra.go:568-572`：`return 0, fmt.Errorf("%w: %v", identity.ErrAccountTaken, ierr)`
- `backend/internal/identity/client_auth_extra.go:1087-1091`：`errs.New(...).WithCause(ierr)`
- `backend/internal/platform/errs/problem.go:45-52`：`attrs = append(attrs, slog.String("cause", e.cause.Error()))`
- `.claude`/`docs` 规范：`docs/ENGINEERING.md §5`、`platform/audit/audit.go:5`（「PII 脱敏：日志、错误响应、审计记录中的手机号/身份证/银行卡/邮箱必须脱敏」）

**问题**

`ierr` 是 `*mysql.MySQLError`，其 `Error()` 形如：

```
Error 1062 (23000): Duplicate entry '13800005678' for key 'uk_account'
```

适配器用 `%v` 把它拼进 `ErrAccountTaken`，服务层又把它放进 `WithCause`，`WriteProblem` 把 cause 以 `slog.String("cause", ...)` 写入 WARN 日志。因为 sms 注册的 `account` 就是手机号、email 注册的 `account` 就是邮箱，**每次 1062 都会把完整手机号/邮箱写进日志**。

**为什么是问题**

- 这不是异常路径：并发注册同号（B4 的必然结果）、用户重复用已注册号码注册，都会走到 1062；
- 日志是多副本、长期保留、通常权限更宽的介质，与「凭据/PII 不进日志」的红线直接冲突；
- 同文件其它路径都很克制（`FindUserByPhone` 的包装不含目标值），唯独这一处带了值，属实现失误而非设计取舍。

**建议改法**

适配器翻译 1062 时只保留语义，不拼驱动消息：

```go
if identityIsDuplicateKey(ierr) {
    // 不拼 ierr：mysql 的 Message 含 Duplicate entry '<明文>'，会把 PII 带进日志。
    return 0, identity.ErrAccountTaken
}
```

若需要排障信息，只保留键名（如 `uk_account`），不保留值。同时检查 `UpdatePhone`/`UpdateEmail`/`UpdateAlipayAccount` 的包装（`identity_auth_extra.go:507-516`、`:531-539`、`:297-303`）：当前它们会把驱动消息带进 cause——虽然这些列没有唯一索引，正常不会 1062，但若将来加索引（B4 建议 2）就会立刻变成同一条泄露路径。

**回归测试建议**：新增一条断言「`InsertUser` 返回的错误链 `Error()` 不含账号字符串」的测试。现有 `TestSQLInsertUserDuplicateAccount` 只断言 `errors.Is(err, ErrAccountTaken)`（`identity_auth_extra_test.go:426-439`），测不到这个泄露。

---

### B7 — 验证码校验无限流；尝试额度按「挑战行」计，可被重发重置；允许 4 位码

**位置**

- `backend/internal/identity/client_auth_extra.go:2028-2045`（`handleSendCode`，无任何限流调用；同文件的其它公开端点也没有）
- `backend/internal/identity/client_auth_extra.go:149-102`（`authCodeBodyLimit`、`maxRefreshTokenLen` 是唯一的输入侧防护）
- `backend/cmd/adapter/identity_auth_extra.go:725-735`（未命中时只对 `candidates[0]` 累加，`candidates` 来自 `ORDER BY id DESC LIMIT 5`）
- `backend/db/queries/identity/auth_extra.sql:171-186`（`attempts < ?` 按**行**过滤，不是按 target）
- `backend/internal/identity/client_auth_extra.go:1421-1436`（`validateCodeShape` 允许 **4 位**：`n < 4` 才拒绝）
- `backend/api/openapi.yaml:682`（`错误计数按 target 粒度限流`）、`:954`（`按手机号 + 用途限流`）、`:979`/`:1010`（声明 429）
- 对照组：`internal/platform/ratelimit` 已存在并被开放 API 使用（`cmd/adapter/openapi_redis.go:61-73`）

**问题**

`verificationMaxAttempts = 5`（`identity_auth_extra.go:60`）只约束**单条挑战行**的生命周期，而挑战行在每次「重发验证码」时是**新的一行**（不同 `challenge_id`）。所以攻击者的实际额度是「每次重发 × 5 次尝试」，而不是「每 target 5 次」。当前发码端点返回 422「未接入」（`code_sender == nil`），攻击者不能主动造新行——但这个前提**只在本版本成立**：

- `VerificationCodeVerifier` 在接口层面没有任何「按 target 计数」的约束（`client_auth_extra.go:481-491` 的注释列了四条实现方要求，唯独没有限流）；
- 适配器的 `Verify` 与旧库表结构、摘要拼法**完全兼容**（`VerificationChallengeService.php:49-51` 与 `CodeDigest` 的 `:` 拼接一致），所以**存量 active 挑战行在 Go 侧是可校验的**。存量行的 5 分钟有效期内，一个 4 位码只有 10000 种可能，5 次尝试 = 1/2000 命中；攻击者只需为该 target 触发足够多次「发码」（哪怕由旧系统并发发送）即可把窗口放大。
- 所有公开端点（refresh / login by code / register / reset / send code）都**没有** IP 级、target 级限流，而 openapi 对其中 4 条声明了 429。这意味着「无限次请求」本身就是一个 DoS 面：每次失败尝试都会产生一次 `ListActiveVerificationChallenges` 查询，每次成功路径还会写 DB。

**为什么是问题**

openapi 明确承诺了按 target 限流与 429，实现里一行都没有；接口契约里也没有把「尝试次数按 target 而非按挑战行」写成实现方要求。一旦发码接入，这就是一个**在线爆破验证码**的现成路径（4 位码 + 5 次/码 + 无限重发），属于认证域最高危的一类缺陷。当前版本因发码未接线而不可直接触发，但代码与契约层面的缺口是实打实的。

**建议改法**

1. **接口层**：在 `VerificationCodeVerifier` 的契约注释里增加第 5 条硬要求（「失败计数必须按 `(purpose, channel, target)` 聚合，跨挑战行共享，且不得因重发重置」），并让适配器的 `Verify` 实现它——例如新增一张 `identity_verification_attempts(target_hash, purpose, method, attempts, window_start)` 表或复用 Redis 计数器。
2. **传输层**：给 5 条公开认证端点（refresh 除外，它另有 B3 的消费语义）套 `platform/ratelimit` 的 IP + target 双维度限流，与 openapi 声明的 429 对齐。
3. **码长**：`validateCodeShape` 的下限从 4 提到 6（openapi 的 `pattern: '^[0-9]{4,8}$'` 也要同步改成 6–8），除非有明确的旧客户端兼容理由并写进契约。6 位 + 5 次 + 按 target 计数 = 1/200000，才谈得上安全边际。

---

### B8 — 安全审计未接线；openapi 多处「写安全审计」的承诺未兑现

**位置**

- `backend/cmd/api/routes.go:997-1006`（`identity.NewAuthExtraHandler` 的 deps 里**没有** `Auditor`，注释只说明了 `CodeSender`/`Captcha` 为 nil）
- `backend/internal/identity/client_auth_extra.go:2502-2523`（`audit` 的 nil 分支只打 `slog.WarnContext("安全审计未接入，事件未落库")`）
- `backend/internal/platform/audit/audit.go:57-59`（`audit.Writer` 接口存在，但全仓无任何 Go 实现；`grep 'AuthSecurityAuditor|RecordAuthSecurity|platform/audit"' backend/cmd` 无匹配）
- 契约承诺：`openapi.yaml:818`（换绑手机「成功后写安全审计」）、`:781`（重置口令「写安全审计」）、`:931`（支付宝「写安全审计」）

**问题**

`AuthSecurityAuditor` 被设计成「可为 nil，显式降级」，并在 nil 时打 WARN。设计意图是好的（不让审计故障阻断业务），但**生产装配里它就是 nil**，而本仓库没有任何 `audit.Writer` 的持久化实现。结果是：改绑手机/邮箱、改支付宝账号、注册、验证码登录这 5 类安全敏感操作**没有任何审计留痕**，只有进程日志里的一条 WARN（会被轮转、不可查询、无结构化字段）。

**为什么是问题**

- 这是契约层面的未兑现：openapi 的 description 是给调用方与合规看的承诺，不是注释；
- 安全事件的追溯依赖审计：换绑手机是账号接管的关键步骤，改支付宝是资金路径，注册是账号创建——这三类没有审计，事后无法回答「谁的账号在什么时候被改绑到哪个号码」；
- `docs/ENGINEERING.md §2` 明确要求「统一审计：谁/何时/对哪个对象/做了什么/结果；append-only」。

**建议改法**

1. 在 `cmd/adapter` 新增 `IdentityAuthAuditWriter`（实现 `audit.Writer.Append`，写 `platform_audit_logs`，Detail 过 `audit.Redact`）；
2. 新增 `authSecurityAuditor` 适配器把 `AuthSecurityEvent` 映射成 `audit.Entry`（`ActorType=ActorClient`、`ActorID=UserID`、`Result=success`、`Detail` 已由 handler 脱敏）；
3. `buildHandlers` 构造并注入 `Auditor`；
4. 若 `platform_audit_logs` 表尚无迁移，按 `db/migrations` 的节奏补一条。

若确实本批次无法落地，则应按作者处理发码端点的同一原则——**显式拒绝而不是静默降级**：在启动日志里打一条 ERROR（而不只是每次请求的 WARN），并在 `docs/planning/tasks/` 里把「审计未接线」登记为交付缺口。

---

## 非阻断建议

### N1 — 换绑手机/邮箱后不吊销会话、不发安全提醒

`client_auth_extra.go:1113-1212` 成功后只写审计（且审计未接线，见 B8）并返回 204。旧系统在事务提交后按偏好发 `phone_change_alert` / `email_change_alert` 提醒（`old_backend/.../AuthService.php:540-570`、`:608-636`），这两列在迁移里存在（`000014_identity.up.sql:135-136`）但新实现从未读取。

建议：换绑成功后 `RevokeAllSessions`（与改密同口径，防「攻击者持有 refresh 后在受害者换绑后继续续期」），并按 `phone_change_alert`/`email_change_alert` 发提醒（通知域已有数据面）。若本批次不做，至少在 `docs/architecture/module-mapping.md` 记录差异。

### N2 — `RefreshTokenService` 的 checker / revoker 应合并为一个接口

`client_auth_extra.go:562-579` 把 `checker` 与 `revoker` 分成两个参数。当前装配（`routes.go:992-993`）传的是同一个 `refreshRevoker` 实例，**正确**；但构造函数无法（也不会）校验二者指向同一存储。若将来有人传入两个不同实例，表现是「改密后刷新仍能换新 token」，且启动期完全无感。

建议合并为 `RefreshRevocationStore{ Check(ctx, ...) (bool, error); Consume(ctx, ...) (bool, error) }`，用一个参数从类型上消灭这个错配可能。同时补一条装配测试：断言 `newAuthManager` 返回的 revoker 与 `authz.Manager` 内部使用的是同一实例（可通过「用 Manager.RevokeAllForSubject 写水位，再用 adapter 的 RevokedRefresh 读到」间接验证）。

### N3 — 发码端点收下 `captcha` 却完全忽略

`client_auth_extra.go:1927-1932` 定义了 `Captcha *captchaAnswer`，`validateSendCode`（`:1997-2027`）从不读取它。这与 `httpx.DecodeJSON` 的 `DisallowUnknownFields` 哲学相反：未知字段会被拒，已知但不支持的字段被静默丢弃。当前 `codeSender == nil` 时无影响；接入投递后若忘记校验，人机验证形同虚设。

建议：① `VerificationCodeSender.SendCode` 的签名带上 captcha 或让 `validateSendCode` 返回它；② 在 `codeSender == nil` 的「未接入」分支之外，加一个 TODO 明确「接入时必须校验 captcha」；③ 若短期不实现，把该字段从请求结构体删掉，让客户端传它时得到 422 而不是静默忽略。

### N4 — 验证码 HMAC 密钥材料与旧系统不同源，存量挑战行会全部失效

`routes.go:970` 用 `identity.NewCodeSecrets(jwtCfg.Secret)`（JWT_SECRET 派生），旧系统用 `config('app.key')`（`VerificationChallengeService.php:30`）。摘要拼法已对齐（`:49-51`），但**密钥没对齐**，所以迁移切换瞬间，用户手里仍在有效期内的验证码（5 分钟窗口）会全部校验失败。

这是可接受的迁移行为（窗口短、错误表现为「验证码错误」），但 `client_auth_extra.go:1577-1583` 的注释只强调了「必须逐字沿用旧系统的三种拼法，否则与存量挑战行对不上」——容易让后来者以为密钥也对上了。建议在注释里补一句「密钥材料不同源（JWT_SECRET vs APP_KEY），切换瞬间存量挑战全部失效，属预期」。若希望平滑，可用 `APP_KEY` 作为 `NewCodeSecrets` 的输入（`cfg.Crypto.AppKey` 已加载）。

### N5 — `parseRefreshSubject` 允许前导零，与水位 key 的构造口径不一致

`client_auth_extra.go:1378-1398` 把 `"0508"` 解析成 `508`，但 `RevokedRefresh` 用**原始字符串** `"0508"` 查水位（`:609`），而 `ResetPassword` 写水位用的是 `formatSubject(508)` = `"508"`。两者对不上 → 水位查不到 → 吊销绕过。

当前不可利用（令牌由我们自己签发，`idString` 不产生前导零，攻击者无签名密钥），但这是一个「将来签发侧一改就变成漏洞」的脆弱点。建议在 `validateClaims` 或 `parseRefreshSubject` 末尾加一句：

```go
if formatSubject(out) != v { return 0, errors.New("identity: 令牌主体含前导零") }
```

### N6 — 通知偏好读-改-写非原子（可接受，建议记录）

`client_auth_extra.go:2227-2243`：`GetPreferences` → 合并 → `UpdatePreferences`，两个并发 PATCH 会互相覆盖（lost update）。作者已在注释（`:2206-2207`）说明「低冲突的个人设置」。同意不改，但建议在 SQL 注释里同样写明，避免后人误以为有 CAS。

### N7 — 若干「写后回读」与静默 0 行

- `handleUpdateAlipayAccount`（`client_auth_extra.go:2375-2386`）：先 UPDATE 再 SELECT，两次往返且非原子；若两次之间行被软删，会返回 404 但数据已写。
- `UpdatePreferences` / `UpdateAlipayAccount` 的 0 行不报错（`identity_auth_extra.go:217-247`、`:282-305`）：MySQL 下 0 行 = 值未变，注释已说明，可接受；但 `UpdateAlipayAccount` 写的是**新账号**，值必然变化，0 行只可能意味着「行不存在或已软删」——此时静默成功会让用户以为保存了。建议该语句改 `:execresult` 并检查 0 行 → 404。

### N8 — 邀请码长度上限用了 `maxAccountLen`

`client_auth_extra.go:375`：`utf8.RuneCountInString(strings.TrimSpace(in.InviteCode)) > maxAccountLen`（191），而 openapi 是 `maxLength: 64`。宽松校验不会造成安全问题（超长值在 DB 查询时最多是慢查询），但与契约不一致，建议改成独立常量 64。

### N9 — `customer_type` 的缺省判断与 TrimSpace 不一致

`client_auth_extra.go:1870-1873`：先用 `strings.TrimSpace` 构造 `customerType`，再用**未 trim 的原值**判断是否为空。传 `"   "` 时 `customerType == ""` → `Validate` 里 `!Valid()` → 422，而不是落到 default `personal`。结果更严格，不算 bug，但同一函数里两种口径并存，建议统一（先 trim 再判断）。

### N10 — 少数错误分类偏粗

- `parseRefreshSubject` 允许到 191 字符（`client_auth_extra.go:1380`），而 `authz.validateRef` 的上限是 64（`authz/revoke.go:76-78`）。我们自己签发的 subject ≤ 20 字符，所以不会触发；但若触发，`RevokedRefresh` 返回的是普通 error → `Rotate` 包装成 `CodePLTInternal`（500），语义上应是 401。建议把解析上限收到 64，与 authz 对齐。
- `handleRegister` 对 `len(body.Password) > maxPlaintextBytes` 提前返回 422（`client_auth_extra.go:1874-1877`），但 `RegisterInput.Validate` 里 `ValidateNewPassword` 也会校验——两处口径需保持一致（当前一致，仅提示）。

### N11 — 文件头注释对并发轮换的描述可以更明确

`client_auth_extra.go:41-42` 写「轮换顺序固定为『解析 → 查撤销 → 主体可用 → 作废旧 jti → 签发新令牌』，任一步失败对外都是同一条 401」，`:62-64` 才补充「极端并发下可能换出两组」。建议把并发后果前移到「四条安全红线」那一节，并在 `docs/architecture/redis-keys.md` 或任务文件里同步披露——它不是一个理论边界，而是 B3。

### N12 — 性能/DoS 细节

- `handleRefreshToken` 是公开端点，每次请求做一次 HMAC 校验；签名失败路径很便宜，但通过签名的请求会走 Redis MGET + DB Get。无速率限制下仍是可放大的面（同 B7 建议 2）。
- `RefreshTokenService.Rotate` 在「解析失败」与「已撤销」两条路径上返回的 detail 相同，但**耗时不同**（前者不做存储往返）。理论上存在利用响应时间区分「签名是否有效」的侧信道；实用性低（攻击者本来就能离线验签），但如果要求严格，可在解析失败路径加一次等价的 `RevokedRefresh` 空查询。记录为已知差异即可。

---

## 已确认正确的点

以下各项均经逐行核对，与审查提纲的对应关系写在括号里。

1. **刷新令牌轮换顺序正确（A1 的顺序部分）**：`client_auth_extra.go:609-641` 的顺序是解析 → 查撤销 → 主体 → 禁用 → **作废旧 jti（635）** → 签发新令牌（638）。反过来「先签发后作废」才会留下两把可用令牌，测试 `TestRefreshRotateRevokeFailureIs500`（`client_auth_extra_test.go:1097-1112`）钉住了「作废失败不签发」。
2. **域分离是双保险（A2）**：refresh 密钥 = `HMAC-SHA256(JWT_SECRET, 0x00 || "identity-refresh-v1")`（`:696-705`），access 用裸 secret（`authz/codec.go:119`）；同时 refresh 侧校验头部 `alg=HS256, typ=JWT` 与载荷 `typ=refresh`（`:792-794`、`:835`），access 侧校验 `typ ∈ {admin, client}`（`authz/codec.go:272-275`）。`TestRefreshTokenDomainSeparation` 的「攻击 2b」用**刷新密钥正确签名**但把 typ 改成 client，仍被拒绝（`client_auth_extra_test.go:1175-1185`）——这正好隔离验证了「不能只依赖密钥分离」。
3. **验证码摘要是 keyed HMAC，且无密钥 fail-closed（A3 的前半）**：`CodeDigest`（`:1587-1600`）用 HMAC-SHA256；`NewCodeSecrets` 要求 ≥32 字节；`CodeDigest(nil/empty)` 返回空串（永不匹配）；适配器 `Verify` 在 `secrets == nil || len(Key) == 0` 时返回 `PLT_INTERNAL`（`identity_auth_extra.go:683-685`）；`NewIdentityAuthExtraRepo` 拒绝 nil secrets（`:76-86`）。三层都不放行。
4. **验证码是常量时间比对**：`DigestEqual` 用 `hmac.Equal`（`:1607-1609`），测试 `TestCodeDigestIsKeyed` 覆盖了「不同密钥不同摘要 / 不同参数不碰撞 / 分隔符生效」。
5. **验证码一次性消费**：`ConsumeVerificationChallenge` 带 `status = 'active' AND expires_at > ?`（`auth_extra.sql:188-194`），并发消费时 0 行 → `ErrVerificationCodeInvalid`（`identity_auth_extra.go:717-721`），且有 sqlmock 用例 `TestSQLVerifyCodeConsumeRace`。
6. **验证码尝试上限存在**：`attempts < 5` 过滤 + `IF(attempts+1 >= 5, 'expired', status)`（`auth_extra.sql:184`、`:199-202`），常量单点定义（`identity_auth_extra.go:60`）。缺陷在「按行计」而非「是否存在」（见 B7）。
7. **验证码过期时间生效**：`expires_at > ?` 同时出现在查询与消费两处（`auth_extra.sql:183`、`:194`）。
8. **「码错」与「账号不存在」逐字节同形（A4）**：登录（`client_auth_extra.go:990-1003`）与重置（`:1246-1258`）都是「先 Verify，再 find，not-found 时再包成 `ErrVerificationCodeInvalid`」，统一走 `codeVerificationError` → 422 + `detailCodeRejected` + `field=code`。传输层 `TestHTTPCodeFailuresAreIndistinguishable`（`client_auth_extra_test.go:1516-1535`）逐字节比较 status/Content-Type/body，服务层 `TestCodeFailuresAreIndistinguishable` 还比较了 `Fields` 全量。**顺序上先验码后查账号**，账号存在性不进入第一个响应的时间。
9. **注册的「账号已存在」可区分是契约允许的**：`Register` 在验证码消费**之后**才判重（`client_auth_extra.go:1028` → `:1082`），所以探测需要先持有该号码的验证码；openapi 也明确声明了 409（`openapi.yaml:769-770`）。这是注册功能的固有一定信息披露，不是防枚举红线。
10. **换绑要求当前口令 + 新联系方式验证（A5）**：`ChangePhone`/`ChangeEmail` 都先 `verifyCurrentPassword`（`:1133`、`:1186`，bcrypt 真实校验）再 `codes.Verify(PurposeBindPhone|BindEmail, ...)`（`:1139`、`:1189`）。「只验证码不验证口令 → 被偷 refresh 的攻击者可直接改绑」的路径**不存在**。`TestChangePhoneWrongPassword` 钉住「口令错不消耗验证码」。
11. **重置口令吊销全部会话（A6 的吊销部分）**：`:1271-1276` 调 `RevokeAllSessions(PrincipalClient, formatSubject(userID))`；`managerSessionRevoker` 转发到 `RevokeAllForSubject`（`routes.go:1675-1677`）。吊销失败返回 500 而非谎报成功（`TestResetPasswordRevokeFailureIs500`）。
12. **重置口令 CAS 失败语义正确（A6 的 CAS 部分）**：`:1263-1270` 以读到的旧哈希为条件，0 行 → 422「口令已被并发修改，请重新发起重置」，**不重试、不吊销**（`TestResetPasswordCASConflict` 同时断言「未吊销」）。
13. **注册的邀请码与 1062 处理（A7）**：`ReferrerByCode` 未命中 → 422 定位 `invite_code`（不静默忽略）；`identityIsDuplicateKey` 只翻译 1062，其它错误原样上抛（`TestSQLInsertUserOtherError` 钉住 1205 不被误翻译）。
14. **SQL 全参数化（B8 提纲 → 第 8 问）**：`db/gen/auth_extra.sql.go` 全部是 `?` 占位符的 sqlc 生成物；唯一手写语句 `identityRecordUserLoginSQL`（`cmd/adapter/identity.go:153-156`）也是占位符；无任何字符串拼接。
15. **`FOR UPDATE` 在事务内（第 9 问的事务边界部分）**：`LockUser` 显式拒绝非事务调用（`identity_auth_extra.go:478-480`），事务边界在 `InTx`（`:135-161`），sqlmock 用 `ExpectBegin/ExpectCommit` 钉住（`TestSQLUpdatePhoneInTx`）。缺陷是锁的对象，不是事务边界（见 B4）。
16. **通知偏好 / 支付宝账号无越权（第 10 问）**：两者都只从 claims 取 `userID`（`client_auth_extra.go:2182,2209,2319,2355`），请求体里的 `user_id` 会被 `DisallowUnknownFields` 拒绝（`TestHTTPChangePhoneIgnoresBodyUserID`、`TestHTTPLoginByCodeUnknownField`）；SQL 一律 `WHERE id = ? AND deleted_at IS NULL`。
17. **成功响应不含凭据/PII（第 11 问的主体）**：口令只以 `[]byte` 进 `PasswordVerifier`，从不进响应；手机号/邮箱只回脱敏（`MaskPhoneNumber`/`MaskEmail`）；支付宝只回 `MaskAccount`/`MaskRealName`；refresh 只进响应体。`TestAuthExtraResponsesCarryNoSecrets` 覆盖 5 条响应。**例外是 B6 的日志路径**。
18. **错误响应不泄露内部信息（第 12 问）**：`errs.WriteProblem` 对 `CodePLTInternal` 清空 detail（`problem.go:27-30`）；SQL/堆栈只进 cause；`writeStoreFailure` 对非 NotFound 一律固定文案（`client_auth_extra.go:2433-2441`）；`sanitizeJSONError` 把 encoding/json 的错误转成中文提示（`httpx/respond.go:171-187`）。
19. **`NewRefreshTokenService` 的 checker/revoker 当前指向同一实例（第 13 问）**：`routes.go:992-993` 传同一个 `refreshRevoker`；`refreshRevoker` 包装 `revokerStore`（`apiDeps.Revoker`）；`main.go:104,138` 把 `newAuthManager` 返回的 `authRevoker` 注入 `apiDeps.Revoker`——即 `authz.Manager` 内部使用的同一个 revoker。链条完整。
20. **`newAuthManager` 三返回的全部调用点正确（第 14 问）**：`main.go:104`（用 revoker）、`main_test.go:133`、`auth_wiring_test.go:37,47,66,79,124,201,249`、`refund_wiring_test.go:136`（传给 `buildHandlers`）。prod 分支返回 `redisRevoker` 本身（`:79-80`），非 prod + 注入分支返回 `used`（`:82-84`），非 prod + 未注入返回 `mem`（`:87-89`），三处都与 Manager 使用的一致。prod 拒绝 nil 与 `*MemoryRevoker` 的类型检查（`:71-78`）有测试。
21. **发码端点先做完整入参校验再返回「未接入」（第 15 问）**：`handleSendCode` 的顺序是 `DecodeJSON` → `validateSendCode`（purpose 非空 + 渠道-用途矩阵 + phone/email 格式）→ `codeSender == nil` 判定（`client_auth_extra.go:1965-1982`）。`TestHTTPSendCodeValidation` 断言非法请求不触达 sender、合法请求才 202；`TestHTTPSendCodeWithoutSender` 断言无 sender 时 422 且含「尚未接入」。
22. **构造函数全面 fail-closed**：`NewRefreshTokenService` 四依赖、`NewClientAuthService` 五依赖、`NewAuthExtraHandler` 的 Base、`NewHMACRefreshTokenCodec` 的密钥/issuer/TTL/clock、`NewIdentityAuthExtraRepo` 的 db/secrets、`NewRefreshRevocationAdapter` 的 revoker——全部拒绝 nil，并有测试（`TestNewClientAuthServiceFailClosed`、`TestNewRefreshTokenServiceFailClosed`、`TestNewAuthExtraHandlerRequiresBase`、`TestRefreshTokenCodecConfig`、`TestNewIdentityAuthExtraRepoFailClosed`、`TestNewRefreshRevocationAdapterRequiresRevoker`）。
23. **公开 / 受保护路由的挂载位置正确**：7 条公开路由在 `mountAPIRoutes` 的公开分组（`routes.go:517-519`，无 `requireAuth`）；4 条受保护路由在 `requireAuth(TypClient)` + `captureClaims` 分组（`routes.go:524-553`）。`apiRoutes` 表（`:305-318`）与注册一致，由 `verifyRouteTable` 在装配期双向核对（`:627`）。
24. **零值安全**：`ClientAuthService`、`RefreshTokenService`、`IdentityAuthExtraRepo`、`RefreshRevocationAdapter`、`HMACRefreshTokenCodec` 的零值调用都返回装配错误而非 panic（各有 `Test*ZeroValue`）。
25. **请求体大小限制**：`authCodeBodyLimit`/`authShortBodyLimit` = 8 KiB，`maxRefreshTokenLen` = 4096，`DecodeJSON` 用 `http.MaxBytesReader`（`httpx/respond.go:158`），刷新令牌长度在解码前检查（`client_auth_extra.go:1799-1802`）。
26. **审计 detail 已脱敏**：`phone=MaskPhoneNumber(...)`、`email=MaskEmail(...)`、`account=MaskAccount(...)`（`:2102`、`:2135`、`:2379`），测试断言 detail 不含完整值（`client_auth_extra_test.go:1801-1803`、`:1663-1665`）。
27. **`MaskRealName` 复用既有实现**（`verification_model.go:304`），口径与旧系统一致，没有另起一份。
28. **`authz.Manager.Verify` 的吊销故障 fail-closed**（`authz.go:181-199`），刷新侧同样（`client_auth_extra.go:611-613`），两条路径都返回 500 而不是放行或 401。测试 `TestRefreshRotateRevocationStoreDown` 钉住。

---

## 未覆盖 / 无法验证的点

1. **行锁 / 间隙锁的真实语义**：B4 的结论基于「`COUNT(*)` 是普通快照读、不加锁」与「`FOR UPDATE WHERE id = ?` 锁不到 phone 索引区间」。这需要 `//go:build integration` 的实库并发用例确认（仓库规则要求），本次审查无法执行（无 MySQL 实例）。若生产隔离级别被改成 READ COMMITTED，结论不变（普通读仍不加锁）；若未来把 `CountUsersByPhone` 改成 `FOR UPDATE`，则需重新验证 next-key lock 的死锁风险（phone + email 两次加锁的顺序）。
2. **生产路由分组的鉴权归属未被测试覆盖**：`client_auth_extra_test.go` 的 `authExtraHTTP.do` 在**测试自己构造的 router** 上挂 `MountPublicExtra`/`MountClientExtra`，不经过生产 `mountAPIRoutes`。`refund_wiring_test.go` 的 `TestBuildHandlersWithLazyDB` 只断言「路由被注册」，不检查「挂在哪个鉴权分组」。如果将来有人把 `MountClientExtra` 移到公开分组，**现有全部测试仍会绿**。建议补一条装配级测试：用真实 router 对 4 条受保护端点做匿名请求，断言 401。
3. **`platform/cache` 的 `SetMaxIntAt` Lua 实现**不在本次范围，但 B1 的修复若依赖存储侧 TTL，需要它配合（当前 `MinWaterlineTTL` 的抬升逻辑已读，语义正确）。
4. **旧库存量数据分布未知**：`identity_verification_challenges` 的 active 行数量、`identity_users` 中 account 与 phone 不一致的存量比例（影响 B4 的 1062 触发概率与 B6 的日志泄露频率）。需要生产只读查询确认。
5. **`JWT_REFRESH_TTL` 的实际配置值**：默认 7 天（`config.go:313`），若生产配成 1 小时，B1 的窗口会缩小到「等于水位寿命」，问题退化为「无窗口」；但代价是 refresh 机制失去意义。审查按默认值评估，需运维确认。
6. **`openapi.yaml` 的 `x-implemented` 标记是否与实现一致**：本次只读了 7 个端点的定义（均已标 `true`），未逐字段核对全部 13 个端点的 schema 与 DTO 字段名/可空性（DTO 与契约的逐字一致性只有部分测试覆盖，例如 `TestJSONShapeOfPrefsAndAlipay`）。
7. **`go vet` / `go test -race` 未执行**：本次只跑了相关包的单测（均通过）。`-race` 对 B3 的并发验证有价值，但如果不在测试里构造并发，`-race` 也测不到。
8. **未验证「拒绝未知字段」在嵌套对象上的行为**：`notificationChannelsPatch` 与 `clientUpdateAlipayAccountRequest` 的未知子字段是否被拒——`DisallowUnknownFields` 对嵌套结构体有效，但本次未写用例确认（仅凭 encoding/json 的文档行为推断）。
9. **`docs/planning/tasks/` 的状态文件**：任务要求「完成后更新任务文件状态」，本次审查未核对是否已更新（不在审查范围）。
10. **`old_backend` 的 `verifyBoundPhoneCode` 两步流程（旧系统换绑需要先验证原手机码）**：新契约只要「当前口令 + 新号验证码」，安全强度不低于旧系统（口令是更强的因子），但流程差异未记录在 `docs/architecture/module-mapping.md`。

---

## 附录：审查提纲逐项答案

| # | 问题 | 答案 | 证据 |
| --- | --- | --- | --- |
| A1 | 旧 jti 是否在签发前作废？并发刷新会怎样？ | **顺序正确**（先作废后签发），但**并发下同一 refresh 可换出两组令牌**（`SetNX` 的第二次吊销返回 nil，两个请求都签发）。见 B3。 | `client_auth_extra.go:635-641`；`authz/revoke.go:137-155`；`client_auth_extra.go:2536-2539` |
| A2 | access / refresh 能否互换？只靠密钥分离还是也有 typ 校验？ | **不能互换，且是双保险**：密钥派生不同 + 双侧 typ 校验。有隔离测试（用刷新密钥签 client typ 仍被拒）。 | `client_auth_extra.go:696-705,792-794,835`；`authz/codec.go:272-275`；`client_auth_extra_test.go:1175-1185` |
| A3 | 摘要是 keyed HMAC 还是裸哈希？无密钥是否 fail-closed？尝试上限？过期？ | keyed HMAC-SHA256；无密钥三层 fail-closed；上限 5 次/挑战行（**可按行重发绕过**，见 B7）；过期在查询与消费两处生效。 | `client_auth_extra.go:1587-1600`；`identity_auth_extra.go:683-685,60`；`auth_extra.sql:183-184,194,199-202` |
| A4 | 码错 vs 账号不存在是否逐字节同形？有无先查账号的时间差？ | **同形**（登录 / 重置两条路径）；注册的「账号已存在」可区分但契约允许且验证码已先消费。三条路径都是**先验码后查账号**，无时间差。 | `client_auth_extra.go:990-1003,1246-1258`；`client_auth_extra_test.go:1516-1535` |
| A5 | 改绑是否要求当前口令？新联系方式是否验证？ | **都要求**（口令 + 新号验证码），「只验证码不验证口令 → 偷到 refresh 直接改绑」的路径不存在。关联问题：**支付宝收款账号改绑无任何因子**（B5）。 | `client_auth_extra.go:1133-1141,1186-1191`；`client_auth_extra.go:2345-2387` |
| A6 | 重置是否吊销全部会话？CAS 失败返回什么？ | **吊销全部会话**（写主体水位），但**水位只覆盖 ~1 小时，refresh 7 天，1 小时后复活**（B1）；CAS 0 行 → 422「请重新发起」，不重试不吊销。 | `client_auth_extra.go:1263-1276`；`authz/authz.go:270`；`authz/revoke.go:44` |
| A7 | 邀请码、1062、并发注册同名？ | 邀请码校验 + 422 定位 ✓；1062 只翻译为 `ErrAccountTaken` ✓，但**cause 把完整账号写日志**（B6）；**并发注册同名无锁**，`uk_account` 拦截同 account，不同 account 同 phone 则两个都成功（B4）。 | `client_auth_extra.go:1037-1047,1079-1093`；`identity_auth_extra.go:545-582`；`auth_extra.sql:98-108` |
| B8 | SQL 是否全部参数化？ | **全部参数化**，sqlc 生成物 + 一条手写占位符语句，无拼接。 | `db/gen/auth_extra.sql.go`；`cmd/adapter/identity.go:153-156` |
| B9 | `FOR UPDATE` 是否在事务内？事务边界在哪？ | 在事务内（`LockUser` 拒绝非事务调用），边界在 `InTx`；**但锁的对象错误**，锁自己那行防不住并发判重（B4）。 | `identity_auth_extra.go:135-161,478-480`；`auth_extra.sql:114-121` |
| B10 | 通知偏好 / 支付宝读写是否可能越权？ | **不可能**：只从 claims 取 userID，body 里的 user_id 被 `DisallowUnknownFields` 拒绝。 | `client_auth_extra.go:2182-2387`；`httpx/respond.go:161` |
| C11 | 成功响应是否含口令哈希 / 完整 PII / 验证码明文 / refresh 明文（进日志）？ | 响应侧**不含**（脱敏 + 204）；refresh 只进响应体不进日志。**日志侧例外**：注册 1062 的 cause 含完整账号（B6）。 | `client_auth_extra.go:2502-2523`；`errs/problem.go:45-52`；`identity_auth_extra.go:569-571` |
| C12 | 错误响应是否泄露内部信息？ | **不泄露**：`PLT_INTERNAL` 清空 detail，cause 只进日志，JSON 解析错误被转成固定中文提示。 | `errs/problem.go:27-30,43-57`；`httpx/respond.go:171-187` |
| D13 | checker 与 revoker 是否同一存储？不同实例会怎样？ | **当前指同一实例**（装配正确）；但构造函数无法校验，若误配两实例 → 「改密吊销的 jti/水位」与「刷新查的」互不相通 → 旧 refresh 仍能换新 access，启动期无感。建议合并接口（N2）。 | `routes.go:992-993`；`main.go:104,138`；`client_auth_extra.go:562-579` |
| D14 | `newAuthManager` 三返回后所有调用点是否都用对 revoker？ | **全部正确**（7 个测试调用点 + main + refund_wiring）。三处返回分支都与 Manager 内部实例一致。 | `main.go:104,138`；`auth_wiring.go:67-90`；`refund_wiring_test.go:136` |
| D15 | 发码「未接入」时是否做完整入参校验？ | **做了**，且测试钉住「非法请求不触达 sender、合法请求才 202」；**但 captcha 字段被收下后完全忽略**（N3）。 | `client_auth_extra.go:1965-2027`；`client_auth_extra_test.go:1711-1738` |
| E16 | 有没有「实现有 bug 也会通过」的断言？ | **有**：① `memRevocation.RevokeRefresh` 无状态，测不到「作废失败」→ B3 无覆盖；② `memAccounts.LockUser` 是内存 no-op，测不到行锁 → B4 无覆盖；③ 测试自建 router，不经生产 `mountAPIRoutes` → 鉴权分组归属无覆盖；④ `TestAuthExtraResponsesCarryNoSecrets` 漏了注册/刷新响应；⑤ 没有「水位过期后 refresh 复活」的测试 → B1 无覆盖。 | `client_auth_extra_test.go:411-432,159-167,1347-1409,1822-1862` |
| E17 | 关键安全属性有没有遗漏测试？ | **有五处**：并发刷新原子性（B3）、水位 TTL 与 refresh TTL 的关系（B1）、登出吊销 refresh（B2）、生产路由鉴权分组（未覆盖点 2）、注册 1062 不含 PII（B6）。 | 同上 |

---

## 修复优先级建议

按「可利用性 × 影响面」排序：

1. **B1 + B2 + B3**（三者同属刷新令牌生命周期，建议一次性修）：B1 是「会话吊销 1 小时后失效」，B2 是「登出无效」，B3 是「轮换重放检测失效」。任意一条单独存在都足以否决上线。
2. **B5**（资金账户无二次验证）：改动面小（openapi + 一个 handler），风险最高。
3. **B4**（并发同号）：需要 integration 测试，但修复路径明确（判重改加锁读）。
4. **B6**（PII 落日志）：一行改动。
5. **B7**（验证码限流）：当前不可直接触发（发码未接入），但必须随发码实现一起交付，不能延期。
6. **B8**（审计未接线）：工程缺口，可与 B1-B7 并行。

建议 B1/B2/B3 修完后重新提交一次安全审查——这三条涉及 `platform/authz` 的语义假设，改动后需要重新验证 `RevokeAllForSubject` 的所有调用点（`user.go:357,417`、`admin.go:257`、`http.go:457`）。
