# 审查报告（第 2 道：红队视角）

审查对象：会员认证剩余 13 个端点（`clientRefreshToken` / `clientLoginByCode` /
`clientRegister` / `clientResetPassword` / `clientChangePhone` / `clientChangeEmail` /
通知偏好 2 条 / 支付宝账号 2 条 / 发码 2 条 / `clientGetCaptchaConfig`）。

审查文件：

- `backend/internal/identity/client_auth_extra.go`（2551 行）+ `_test.go`
- `backend/cmd/adapter/identity_auth_extra.go` + `_test.go`
- `backend/db/queries/identity/auth_extra.sql`
- `backend/cmd/api/routes.go`（identity 装配段 904–1009，路由分组 500–555，probe 1498–1560）
- `backend/cmd/api/auth_wiring.go`（`newAuthManager` 67–90）
- 对照只读：`internal/platform/authz/{authz.go,revoke.go}`、`internal/identity/http.go`、
  `db/migrations/000014_identity.up.sql`、`db/migrations/000035_*.up.sql`、`api/openapi.yaml`

审查方式：只读 + 攻击路径构造。**未修改任何代码。**

---

## 结论

**REQUEST_CHANGES**

功能实现质量高：fail-closed 构造、错误同形、脱敏、常量时间比对、domain separation
（access / refresh 密钥与 typ 双分离）都做到了，且测试把这些闸门钉住了。但本批次**引入了
刷新令牌**这一新的长寿凭据，却没有让既有的「会话终止」语义覆盖它，产生两条真实的
会话持久化缺陷：

1. **登出不吊销刷新令牌** —— 点「退出登录」后，被偷的 refresh token 仍可续命至其
   自身过期（默认 7 天）。
2. **主体水位 TTL（1 小时）远短于 refresh TTL（7 天）** —— 改密 / 重置密码后，
   被盗的 refresh token 在 **1 小时后复活**，而代码注释与 openapi 都宣称「重置成功后
   吊销该用户全部会话」。

这两条不修，本批次就不能声称「改密 / 登出即失效」。如果这批端点与「发码接入」一起
上线（即 4 个验证码端点真正可用），第 1、2 条应升级为 **BLOCK**。

其余为高（判重竞态、零限流、审计未接线）与中低若干，详见下文。

---

## 攻击面发现

### 【严重-1】退出登录不吊销刷新令牌：登出后 refresh 仍可无限续期

**位置**

- `internal/identity/http.go:418-433`（`handleClientLogout`，本批次只读但被本批次的能力改变语义）
- `internal/identity/client_auth_extra.go:597-643`（`Rotate` 只查 refresh 自身 jti 与主体水位）

**触发条件 / 攻击步骤**

1. 攻击者通过 XSS / 恶意插件 / 共用设备取得受害者 localStorage 里的
   `refresh_token`（一次性获取，之后不再需要密码、验证码或 access token）。
2. 受害者在设置页点「退出登录」。
3. 攻击者 `POST /api/v1/client/auth/token/refresh`
   `{"refresh_token":"<偷到的>"}`。

**结果**：返回 200 + 新的 access/refresh 对。

**根因**：`handleClientLogout` 只做 `h.revoker.Revoke(ctx, c)`，吊销的是 **access token 的
jti**；而 `Rotate` 校验的是 **refresh token 的 jti**（`newRefreshJTI` 独立生成，
`client_auth_extra.go:869-875`）与主体水位。登出**既不写水位、也不吊销任何 refresh jti**，
而服务端本来就不掌握「该用户有哪些 refresh jti」（无会话表）。

**影响**：用户已经执行了「退出登录」，但攻击者的凭据仍然存活。这是标准 OAuth 实现里
必须处理的项（logout 应使 refresh token 失效）。当前实现的登出只保护了 15 分钟的 access
token，用户会误以为自己已经安全。

**建议**（任一，按侵入性从小到大）：

- 登出时额外写主体水位 `RevokeAllForSubject(client, sub)` —— 简单，但会踢掉该用户所有
  设备，与「只退出当前设备」的文档语义冲突，需要产品裁决；
- 正确做法：让 refresh token 与签发它的 access token 共享会话标识（`sid`），access 的
  `claims.ID` 作为 refresh 的 `sid` 写入载荷，登出时按 `sid` 吊销该会话的全部 refresh jti；
- 或引入会话表，登出按 `session_id` 批量撤销。

**可复现验收用例**：`POST /client/auth/login` 拿 TokenPair → `POST /client/auth/logout`
（带 access）→ `POST /client/auth/token/refresh`（带 refresh）应 401；当前会 200。

---

### 【严重-2】主体水位 1 小时过期，而 refresh token 活 7 天 —— 改密/重置后被偷的 refresh 复活

**位置**

- `internal/identity/client_auth_extra.go:1263-1276`（`ResetPassword` 调 `RevokeAllSessions`）
- `internal/identity/client_auth_extra.go:609-616`（`Rotate` 用 `RevokedRefresh` 判定）
- `internal/platform/authz/authz.go:255-287`（`RevokeAllForSubject`：`expireAt = now + accessTTL + clockSkew`）
- `internal/platform/authz/revoke.go:44`（`MinWaterlineTTL = time.Hour`），`206-223`
- `cmd/adapter/identity_auth_extra.go:763-774`（`RevokedRefresh` 复用同一水位）
- `internal/platform/config/config.go:313`（`RefreshTTL` 默认 **7×24h**）

**触发条件 / 攻击步骤**

1. 攻击者持有受害者的 refresh token（钓鱼 / 共用设备 / 恶意脚本），**不立即使用**。
2. 受害者发现异常，执行「忘记密码 → 重置密码」（或改密）。
3. 受害者看到 204，认为「全部会话已吊销」（openapi
   `api/openapi.yaml:781` 明确写「重置成功后**吊销该用户全部会话**」）。
   同一份契约在 `api/openapi.yaml:4698-4702` 对「禁用用户」也承诺「access/refresh
   全部失效，而不是等 refresh token 自然到期（旧系统缺失此能力，最长可存活 7 天）」——
   **本实现正落入了它自己写进契约的那个坑**。
4. **1 小时后**，攻击者 `POST /client/auth/token/refresh` → 200，拿到新的
   access + refresh，继续使用最多 7 天（且每次刷新获得新的 7 天）。

**结果**：密码重置在 1 小时后对 refresh token 完全失效。

**根因**：`RevokeAllForSubject` 的水位条目寿命按 **access token** 的寿命设计
（`now + accessTTL(15m) + clockSkew(60s)`，存储侧再抬到 `serverNow + 1h`）。
代码注释写得很清楚：「超过这个时长后，早于水位的令牌本身也已自然过期」
（`authz.go:250-254`）—— 这个推断对 access token 成立，对 **7 天寿命的 refresh token
不成立**。而本批次刻意「复用 authz 的既有列表（主体水位 + jti），不需要新存储」
（`client_auth_extra.go:60`），把 access 域的吊销寿命直接套到了 refresh 域。

**同类受害路径（不止重置密码）**：

- 管理端禁用用户：`handleAdminDisableUser`（`internal/identity/http.go:596-611`）→
  `UserService.setStatus`（`internal/identity/user.go:352-359`）→ `RevokeAllSessions`。
  契约 `api/openapi.yaml:4698-4702` 承诺「把该用户全部 access/refresh token 的 jti 写入
  吊销列表……使已签发的会话在下一次请求即失效，而不是等 refresh token 自然到期」。
  实现只写了 access 侧的水位，**refresh 在 1 小时后复活**，被禁用的用户可以继续用
  refresh 换出新 access 长达 7 天。
- 管理端改密、用户自助改密（`UserService.ChangePassword:370-424`）同理。

这说明问题不在 `ResetPassword` 一个调用点，而在「refresh 复用 access 水位命名空间」
这一架构选择上：**凡是依赖主体水位的地方，都默认 refresh 会被覆盖，而实际上只覆盖 1 小时。**

**影响**：安全事件响应的核心承诺（改密即踢掉入侵者）在 1 小时后失效。且水位过期后
`Revoked` 返回 `found[1]=false`（`revoke.go:187-189`），不会有任何告警。

**建议**

- 让水位条目的寿命取 `max(accessTTL + clockSkew, RefreshTTL)`，即在 `RevokeAllForSubject`
  增加一个「按最长凭据寿命」的参数，或在 refresh 侧维护**独立的**水位命名空间；
- 至少要在 `RefreshRevocationChecker` 的实现里显式校验：读取水位时若发现水位不存在、
  而该主体近期有过改密（`updated_at` / 审计），则 fail-closed 拒绝——但这需要新的存储，
  不如第一条干净；
- 若短期不改，必须在 openapi 与安全文档里把「全部会话已吊销」改成「access token 立即
  失效，refresh token 受 1 小时水位保护」，不能让用户误判。

**可复现用例**：注入时钟（`NewClientAuthServiceWith(..., WithClientAuthClock)` 与
`authz.NewMemoryRevoker(clock)` 同源）→ ResetPassword → 把时钟拨快 61 分钟 →
`Rotate` 同一 refresh token 应 401；当前会成功。同一条用例对
`DisableUser` 也应成立（禁用后 61 分钟 refresh 仍能换出新 access）。

---

### 【高-1】注册与改绑的判重竞态：phone / email 无唯一索引，COUNT 不持锁

**位置**

- `db/migrations/000014_identity.up.sql:146-151`（`uk_account` 唯一；`idx_email` / `idx_phone`
  是**普通索引**，注释明确「冲突检测由应用层加锁完成」）
- `internal/identity/client_auth_extra.go:1079-1093`（注册：`InTx` → `ensureContactFree` → `InsertUser`）
- `internal/identity/client_auth_extra.go:1145-1156`（改绑：`InTx` → `LockUser` → `ensureContactFree` → `UpdatePhone`）
- `cmd/adapter/identity_auth_extra.go:429-460`（`CountUsersByPhone/Email`：纯 `SELECT COUNT(*)`，无 `FOR UPDATE`）
- `db/queries/identity/auth_extra.sql:98-108`（同）
- `db/queries/identity/auth_extra.sql:72-96`（`FindClientUserByPhone/Email` 是
  `ORDER BY id ASC LIMIT 1`）

**攻击路径 A：注册抢注（公开端点，零凭据）**

1. 攻击者得知受害者即将注册的手机号 `138xxxx`（例如受害者在客服工单里留过）。
2. 攻击者与受害者几乎同时 `POST /client/auth/register`（需要双方都持有效验证码）。
3. 两个事务各自 `SELECT COUNT(*) ... WHERE phone=?` 都得到 0（REPEATABLE READ 快照读，
   不阻塞、不持锁），随后各自 `INSERT`（写不同行，`uk_account` 不冲突）→ **同号两个账号**。

**攻击路径 B：改绑撞号（已认证）**

1. 用户 A 与用户 B 并发把手机号改绑到同一个未占用的号码 `139yyyy`
   （需要该号码收到验证码，实际可行：号码主人配合或号码是攻击者自己的）。
2. `LockUser` 只对**各自的行** `SELECT ... FOR UPDATE`（`auth_extra.sql:114-121` 锁的是
   `WHERE id = <自己的 id>`），不锁目标号码；两个 `COUNT(*) WHERE phone='139yyyy'` 都是 0；
   两条 `UPDATE` 都成功 → 该号码被两个账号绑定。

**后果（比「多一条脏数据」严重）**

- `FindClientUserByPhone` 是 `ORDER BY id ASC LIMIT 1`（`auth_extra.sql:83-84`）。
  验证码登录、重置密码都走它。于是：**手机号真正的持有者用自己收到的验证码登录时，
  会被路由到 id 更小的那个账号**（攻击者先注册的那个）——这是**账号混淆/接管**，
  而不是「登录失败」。
- 同一个号码有两条 `active` 行时，SQL 注释写「调用方必须告警」（`auth_extra.sql:73-75`），
  但代码里没有任何告警点。

**说明**：代码注释（`client_auth_extra.go:1080-1081`）声称「判重必须在事务内」可以防止并发，
这是**错误的**。事务只保证「判重与写原子提交」，并不阻止两个不同行的事务各自读到「没有」。
`LockUser` 的存在说明作者意识到了锁的必要性，但锁的**对象选错了**（锁自己而不是锁目标号码），
对「改绑到同一个新号码」这个真正的高危场景无效。

**建议**

- 最稳：给 `phone` / `email` 建**唯一索引**，软删时由应用把值置 NULL（迁移注释已经提到
  旧系统正是靠「软删释放唯一性」，可以把这条规则显式化：软删时写 `phone=NULL` 并把原值
  搬进历史列）。这样并发由 DB 兜底，`1062` 翻译成 `ErrPhoneTaken` / `ErrEmailTaken`
  （这两个哨兵已经定义但**从未被使用**：`client_auth_extra.go:189-192`）；
- 若坚持无唯一索引：改绑必须用「先占位」语义 —— 在事务内对目标号码做
  `SELECT ... FOR UPDATE`（需要一行占位记录或 `INSERT ... ON DUPLICATE KEY` 到号码占用表），
  而不是对自己加锁；
- 注册路径无法用行锁（目标行不存在），只能靠唯一索引。

**注意**：现有测试完全测不到这条 —— `memAccounts` 是单线程 map，`InTx` 直接同步执行回调
（`client_auth_extra_test.go:255-261`），没有任何并发语义。

---

### 【高-2】全链路零速率限制：4-8 位验证码 + 公开端点

**位置**

- 全局中间件（`cmd/api/main.go:279-281` 只有 `RealIP`；`routes.go` 的 4 个分组都没有限流）
- 唯一的限流在开放 API（`cmd/api/openapi_wiring.go:128`），与会员认证无关
- 错误码表里已有 `CodePLTRateLimited`（`errs.go:183`），但**从未被认证链路使用**
- `internal/identity/client_auth_extra.go:1425-1436`（`validateCodeShape`：**4–8 位**数字）
- `cmd/adapter/identity_auth_extra.go:691-698` + `auth_extra.sql:171-186`（一次取 `LIMIT 5` 条活跃挑战）
- `auth_extra.sql:196-202`（失败只累加 `candidates[0]`）

**攻击面**

1. **验证码爆破预算被放大**：单条挑战 5 次（`verificationMaxAttempts=5`），但 `LIMIT 5`
   意味着「同一目标同时存在 N 条活跃挑战」时，总尝试次数是 `5 × Σ`（每次失败把最近一条
   打到 expired，下一条补位）。openapi 允许 **4 位**验证码（`^[0-9]{4,8}$`），空间仅
   `10^4`。若发码端点的限流没做严（例如允许每 60 秒 1 条、TTL 5 分钟 → 最多 5 条并存），
   爆破预算 = 25/10000。攻击者若能换更多号码/IP，可线性放大。
   **建议**：对 4–6 位码强制「同一 target 只保留一条活跃挑战」（新码下发即作废旧码），
   或把失败计数做成**按 target 累加**而不是按挑战行累加。
2. **短信轰炸与费用放大**：`POST /client/auth/codes/sms` 一旦接入投递驱动（当前
   `codeSender == nil`，见 `client_auth_extra.go:1976-1981`），公开端点、无验证码、无频控
   —— 任何人可对任意号码无限发码。`handleSendCode` 连 `captcha` 字段都收下了却**不校验**
   （`client_auth_extra.go:1927-1932` 的 `Captcha *captchaAnswer` 从未被读取）。
3. **口令登录爆破**：`POST /client/auth/login`（既有）与验证码登录都没有失败计数。
   口令策略最低 8 位（`password.go:98`），但无锁定/退避。
4. **刷新端点**：可无限次提交伪造令牌。解析失败的路径不会查 DB（`Rotate` 第一步就返回），
   所以 DoS 面很小，但也没有任何「同一 IP 每小时 N 次」的闸门。

**建议**：在 `routes.go` 的公开分组上挂一个按 (route, IP) 与 (route, target) 双维度的
令牌桶；`CodePLTRateLimited` 已经存在，只差中间件。发码端点必须先校验 `captcha` 字段
（或至少在 `CodeSender` 接入时强制定为前置条件）。

---

### 【高-3】安全审计未接线：所有安全操作无人记录，且重置密码根本不写审计

**位置**

- `cmd/api/routes.go:997-1006`（`AuthExtraDeps` 只传了 `Base / Auth / Refresh / RefreshTokens /
  Prefs / Alipay`；**`Auditor` 未传，为 nil**）
- `internal/identity/client_auth_extra.go:2502-2523`（`audit()` 在 nil 时只写一条 WARN，
  且只带 `action` 与 `request_id`，**不带 user_id**）
- `internal/identity/client_auth_extra.go:137`（`ActionSecurityPasswordReset` 定义了，
  `grep` 全仓**无任何引用** —— 重置密码成功路径 `handleResetPassword:1905-1921` 不调 `audit`）
- `internal/platform/audit/` 有 `Writer` 与 `Redact`，但**没有 `AuthSecurityAuditor` 的适配器**，
  也没有任何地方构造它

**影响**

1. 生产上「谁在什么时间把手机号改成了什么（脱敏）」「谁在什么 IP 重置了密码」全部无记录，
   只有 WARN 日志里的 `action + request_id`，无法回溯到用户。
2. 换绑手机是**账号接管的核心动作**：入侵者改绑手机 → 再走「忘记密码」流程即可永久接管。
   这条动作没有审计，等于没有事后取证与告警的数据源。
3. 重置密码这条最敏感的动作连 `audit()` 调用都没有（即使将来接上 Auditor 也不会写）。
4. `client_auth_extra.go:137` 的常量是死代码，会误导后续维护者以为已覆盖。

**建议**

- 在 `buildHandlers` 里构造一个 `audit.Writer` → `AuthSecurityAuditor` 的适配器并注入；
- `handleResetPassword` 成功路径补 `h.audit(r, ActionSecurityPasswordReset, user.ID, "channel="+...)`；
- `audit()` 的 nil 分支至少把 `user_id` 打进 WARN 日志（现在只有 action）；
- 用 `TestAllSecurityActionsAreEmitted` 这类表驱动用例，把 6 个 `ActionSecurity*` 常量
  与「哪个 handler 写它」绑定，防止再出现第 4 条那种死常量。

---

### 【中-1】换绑手机 / 注册 泄露「该手机号已被注册」

**位置**

- `internal/identity/client_auth_extra.go:1329-1353`（`ensureContactFree` 返回
  `422 PLT_VALIDATION_FAILED` + detail「该联系方式已被其他账号绑定」+ 字段 `phone`）
- `internal/identity/client_auth_extra.go:1082`（注册：判重在**验证码消费之后**）
- `auth_extra.sql:141`（注释写「phone / email 冲突没有 DB 约束兜底」）

**攻击路径**

- 已登录用户（甚至刚注册的攻击者账号）对任意手机号发起 `PATCH /client/auth/me/phone`：
  - 号码未注册 → 走到验证码校验，得到「验证码错误」422；
  - 号码已注册 → **同样**先过验证码校验，然后得到「该联系方式已被其他账号绑定」422。

  两者**都需要一条 bind_phone 验证码**，所以当前（发码未接入）不可利用；但发码一接入，
  这就是一个「每探测一次花一条短信」的枚举通道。配合高-2 的零限流，成本可控。

- 注册路径同理：`Register` 先验码再判重（这是正确的防枚举顺序，`client_auth_extra.go:1028-1083`），
  但一旦码有效，「该账号已被注册」直接暴露。openapi `api/openapi.yaml:769` 声明了 `409 Conflict`，
  实现返回 422 —— 状态码与契约不符（见【低-3】），但信息量相同。

**说明**：这与「登录/重置的防枚举」不是同一威胁模型 —— 攻击者已经持有一个账号，探测的是
**别人**是否注册。厂商通常接受这个风险（否则无法提示「该号码已被占用」），但需要明确记录为
已知泄露面，而不是假装防住了。

**建议**：若要收敛，可把「已被占用」的判定与验证码校验合并成同一个 422（不区分原因），
代价是用户无法知道为什么失败。需产品裁决。至少应在 openapi 的 `409` 响应描述里注明这是
可枚举面。

---

### 【中-2】验证码密钥派生于 JWT secret，与旧系统 `app.key` 不同源

**位置**

- `internal/identity/client_auth_extra.go:1557-1570`（`NewCodeSecrets(secret)`：
  `HMAC-SHA256(secret, 0x00 || "identity-verification-code-v1")`）
- `cmd/api/routes.go:970`（`identity.NewCodeSecrets(jwtCfg.Secret)`）
- `cmd/api/routes.go:987-988`（`NewHMACRefreshTokenCodec(jwtCfg.Secret, ...)`）
- 对照：`old_backend/app/Services/Messaging/VerificationChallengeService.php:29-35`
  （旧系统 `digest()` 用 `config('app.key')`，即 Laravel `APP_KEY`）
- `db/migrations/000035_*.up.sql:41-58`（表是旧表原样迁移，`target_hash` / `code_hash` 列语义未变）

**三个后果**

1. **迁移期断裂**：如果生产仍由旧系统发码（本批次的发码端点是桩），旧系统用 `APP_KEY`
   算 `target_hash` / `code_hash` 写入 `identity_verification_challenges`，而 Go 侧用
   `JWT_SECRET` 派生密钥去比对 —— **两条 HMAC 永远对不上**。这 5 个验证码端点
   （login/code、register、password/reset、me/phone、me/email）在迁移期会**全部恒失败**，
   且错误是「验证码错误或已过期」，现场极难排查。
2. **轮换即全废**：JWT secret 轮换会同时让**所有存量 refresh token** 与**所有在途验证码**
   失效。前者是期望行为（全员下线），后者是副作用 —— 正在注册/重置的用户会莫名失败。
3. **新库无写入方**：`grep -rn "INSERT INTO identity_verification_challenges"` 全仓**零命中**，
   Go 侧没有任何签发挑战的代码。也就是说当前部署下，新库的挑战表是空的，
   这 5 个端点在**任何情况下**都会返回「验证码错误」。

**建议**

- 明确「发码由谁负责」：若由 Go 接管，必须补 `IssueChallenge`（含 `pending → active`
  状态机、5 分钟 TTL、binding_hash）并写进 `db/queries/identity/auth_extra.sql`；
- 把 `CodeSecrets` 的派生源做成**可配置**（`VERIFICATION_CODE_SECRET`，缺省回落到 JWT secret），
  便于迁移期与旧系统共用 `APP_KEY`；同时在启动日志里打印「验证码密钥来源：dedicated / jwt-derived」，
  让运维一眼看出是否与旧系统同源；
- 在 `docs/deployment/` 记录「轮换 JWT secret 会作废在途验证码」，并把发码与校验错开窗口。

---

### 【中-3】刷新令牌无客户端绑定、无复用检测，偷到即用 7 天

**位置**

- `internal/identity/client_auth_extra.go:1787-1819`（`handleRefreshToken`：只读 body 里的
  `refresh_token`，不读 UA / IP / 指纹）
- `internal/identity/client_auth_extra.go:634-641`（轮换：先作废旧 jti，再签发新令牌）
- `internal/identity/client_auth_extra.go:2536-2539`（`TODO REFRESH-ATOMIC` 已自述并发窗口）

**攻击面**

- **无绑定**：只有一把 Bearer 字符串。任何拿到它的人（XSS、共用设备、日志泄露、备份泄露）
  可在任意 IP、任意设备上换新；服务端不做任何一致性校验。
- **无复用检测**：标准做法是「同一 refresh token 二次使用 ⇒ 判定泄露 ⇒ 作废该会话全部令牌」。
  当前实现是「第二次使用得到 401」，没有告警、没有连锁吊销。攻击者先刷新一次拿到新令牌后，
  合法用户的旧令牌就失效了（合法用户被踢），而攻击者安然无恙 —— 这本身就是可检测的信号，
  但没有任何地方记录或告警。
- **并发窗口**：`RevokedRefresh`（读）与 `RevokeRefresh`（写）是两次往返。攻击者与合法用户
  同时刷新同一 token，可能两边都成功，换出两组互不相关的令牌（`TODO REFRESH-ATOMIC`
  已登记）。作者选择「先作废后签发」降低了「作废失败留下两把令牌」的风险，是正确的方向，
  但没有用 `SETNX` 做「首次作废成功才算数」的原子语义。

**建议**

- 把 refresh token 与签发时的 `User-Agent` 哈希 / 一个长期 cookie 绑定（不需要 IP，
  移动网络下 IP 会变）；
- 实现复用检测：`RevokeRefresh` 改为「若 jti 已存在则返回 Conflict」→ `Rotate` 收到 Conflict
  时写主体水位 + 告警（这就是 `TODO REFRESH-ATOMIC` 的完整形态）；
- 复用检测一旦实现，严重-1 的「登出不吊销 refresh」风险也会下降（登出后复用会被识别）。

---

### 【中-4】发码桩的「看似成功」风险：`SendCode` 契约靠注释，不靠类型

**位置**

- `internal/identity/client_auth_extra.go:1965-1994`（`handleSendCode`：`codeSender.SendCode`
  返回 nil 即回 202，**不校验挑战是否真的落库**）
- `internal/identity/client_auth_extra.go:497-499`（`VerificationCodeSender.SendCode` 的注释：
  「本仓库没有实现」）
- `internal/identity/client_auth_extra.go:1962-1964`（注释要求实现方「在发送前做是否存在判断」）

**风险**：未来接入投递驱动时，一个只发短信、不写 `identity_verification_challenges` 的实现
会让端点回 202，用户拿到验证码但永远校验不过（因为无挑战行）。同理，一个「对不存在的账号
也发短信」的实现会变成短信轰炸 + 账号枚举。这两个约束目前只写在接口注释里，没有类型或
装配期检查强制。

**建议**：把「发送」与「签发挑战」拆成两个接口，或者让 `SendCode` 返回
`(*ChallengeID, error)` 并由 handler 校验非空；在装配期用一次性自检（发一条测试码给内部号码）
确认链路连通后再把 `wired=true` 打开。

---

### 【中-5】`Rotate` 的 `validateClaims` 不校验令牌寿命上界

**位置**

- `internal/identity/client_auth_extra.go:830-855`

**问题**：只校验 `exp > iat`、`iat <= now+60s`、`now < exp`，**不校验 `exp - iat <= c.ttl`**。
一个掌握刷新密钥的组件（或密钥曾短暂泄露后被「轮换 issuer 而不轮换 secret」的半修复场景）
可以签发任意长寿的 refresh token，服务端照收。

**影响**：低（需要密钥），但成本极低就能补上，且与 `IssueRefreshToken` 的 TTL 区间校验
（`minRefreshTokenTTL..maxRefreshTokenTTL`）对称，属于明显的遗漏。

**建议**：在 `validateClaims` 增加
`if cl.ExpiresAt-cl.IssuedAt > int64(maxRefreshTokenTTL/time.Second) { ... }`。

---

### 【低】其余

| 编号 | 位置 | 问题 |
| --- | --- | --- |
| 低-1 | `client_auth_extra.go:1010` | `_ = s.accounts.TouchLogin(...)` 吞掉 error，违反 `CLAUDE.md`「Go 代码禁止 `_` 吞掉 error」。业务上可忽略（展示性字段），但规则是硬红线。建议改为 `if err := ...; err != nil { slog.WarnContext(...) }`。同类：`858-863`、`1591-1599` 的 `mac.Write` 被 `_` 吞（hash.Hash 文档保证不返回错误，但仍是形式违规）。 |
| 低-2 | `client_auth_extra.go:2375-2386` | `UpdateAlipayAccount` 写后立刻 `GetAlipayAccount` 回读，两步非事务。回读失败会 500 但数据已写入；客户端重试幂等成功，不致命。 |
| 低-3 | `handleRegister:1864-1892` / `handleChangePhone:2079-2104` vs `api/openapi.yaml:769,840,871` | 契约声明 `409 Conflict`，实现一律返回 `422 PLT_VALIDATION_FAILED`（`ensureContactFree:1349`）。`errs` 表里没有 IDN 冲突码，用了通用 422。功能可用，但**契约不符**，前端按 409 分支写的逻辑不会触发。 |
| 低-4 | `handleUpdateNotificationPreferences:2208-2244` | 读-改-写无乐观锁：两台设备并发改不同开关会互相覆盖（lost update）。个人设置，影响小。 |
| 低-5 | `handleLoginByCode:1841-1848` | 时序侧信道：验证码错误在 `codes.Verify` 后立即返回（一次 DB 往返）；验证码正确但账号不存在要多走一次 `FindUserByPhone`。约 1 次索引查询的差异。需要先有有效码才能观测，信息增益接近零。 |
| 低-6 | `handleCaptchaConfig:2041-2068` | 未注入 provider 时返回 `enabled:false, provider:"none"`。这是契约合法值，但**服务端也因此不会校验任何 captcha**（`handleSendCode` 收下 `captcha` 字段但从不读）。接入发码时必须一并接入校验，否则 captcha 是纯装饰。 |
| 低-7 | `RefreshRevocationAdapter.RevokeRefresh:777-786` | 丢弃 `subject` 参数（`_ string`），`authz.Revoke` 只按 jti 写。当前安全（128 bit 随机 jti 不碰撞），但若将来换存储实现，签名里的 subject 会被误以为已参与定位。 |
| 低-8 | `client_auth_extra.go:1813` | `handleRefreshToken` 硬编码 `authz.TypClient`。若将来给 admin 发 refresh，ID 空间重合时会签发 **client** access token（降权陷阱，非提权）。建议在 `RefreshToken` 里带上 `typ` 并在 `Rotate` 校验。 |
| 低-9 | `MaskEmail:1631-1642` | 2 字符本地部分只遮 1 位（`a*@domain`），域名全露。与旧系统同口径，可接受，但审计/日志里的域名完整可见。 |

---

## 装配缺陷（针对性回答任务问题）

### A. `newAuthManager` 返回 `(Manager, Revoker, error)` 后，nil revoker 会在哪一步炸？

`newAuthManager`（`cmd/api/auth_wiring.go:67-90`）的所有成功分支都返回非 nil 的 revoker
（prod：`redisRevoker`；非 prod 有注入：原样返回；非 prod 无注入：`MemoryRevoker`）。
`buildHandlers` 收到的 `revokerStore` 因此**在生产路径上恒非 nil**。

但「某个调用点传 nil 给 `NewRefreshTokenService`」的答案取决于具体构造器：

- `NewRefreshTokenService`（`client_auth_extra.go:562-579`）**构造期**拒绝 nil
  （codec / checker / revoker / users 四者任一）。
- `NewRefreshRevocationAdapter`（`cmd/adapter/identity_auth_extra.go:750-755`）
  **构造期**拒绝 nil。`buildHandlers:978` 传的是 `revokerStore`，若它意外为 nil，
  **启动失败**，不会运行期炸。这是正确的 fail-closed。
- 唯一「运行期才炸」的路径是**绕过构造器**：`RefreshRevocationAdapter` 的零值
  (`RevokedRefresh:763-774` / `RevokeRefresh:777-786`) 显式检查 `a == nil || a.revoker == nil`
  并返回 error → `Rotate` 会把它翻译成 401（检查）或 500（吊销）。不会 panic。
- `ClientAuthService` 的 `revoker` 来自 `managerSessionRevoker{m: authMgr}`（值类型），
  `authMgr` 为 nil 时 `RevokeAllSessions` 会在 `m.RevokeAllForSubject` 上
  **nil 指针解引用 panic**（`authz.go:262` 的 `m.clock()`）。但 `mountAPIRoutes:475-478`
  在 `authMgr == nil` 时**只挂公开路由**，`buildHandlers` 根本不会被调用，
  所以生产不可达。**结论：nil revoker 在构造期或装配期失败，不存在「运行期静默跳过吊销」的窗口。**

### B. `CodeSecrets` 用 `jwtCfg.Secret` 派生：JWT secret 轮换后旧验证码能否继续校验？

**不能。** 派生是确定性的（`HMAC-SHA256(secret, 0x00||label)`，`client_auth_extra.go:1557-1570`），
`secret` 一变，`target_hash` 与 `code_hash` 全部变。后果已在【中-2】展开：
存量挑战行（用旧密钥写的）全部校验失败，表现为「验证码错误」。这是**缺陷而非有意设计**——
至少没有任何注释或文档说明这是期望行为，且与「旧系统用 `app.key`」不同源（迁移期断裂）。

**判断**：如果发码也由 Go 负责（同一密钥），轮换只会影响**在途**验证码（5 分钟窗口），
影响可接受，但必须在 `docs/deployment/` 记录。如果发码仍由旧系统负责，则是**永久性断裂**，
必须让 `CodeSecrets` 可配置为 `APP_KEY`。

### C. 发码「未接入」桩能否被配置成「看似成功但实际没发」？

**当前不能**：`codeSender == nil` 时 `handleSendCode:1976-1981` 直接返回
`422 PLT_VALIDATION_FAILED` + `detailCodeSenderUnwired`，不伪造 202。
`TestHTTPSendCodeWithoutSender:1685-1709` 钉住了这一点。

**但接入后可以**：`SendCode` 只要返回 nil 就回 202（`client_auth_extra.go:1983-1993`），
handler **不校验**「挑战是否真的落库」。一个「发短信成功但没写
`identity_verification_challenges`」的实现会回 202，用户收到码但永远校验不过。
这个约束只写在接口注释里（`client_auth_extra.go:497-499`、`1962-1964`），没有类型强制。
见【中-4】。

**另一个隐性风险**：`buildHandlers:997-1006` 的装配是**无条件**的——只要 DB 可用，
`authExtra` 就构造成功，13 条路由全部挂载且 `wired=true`。也就是说：
**发码端点永远返回 422「未接入」，而下游 5 个验证码端点永远返回 422「验证码错误」**，
但路由表与 `verifyRouteTable` 都认为它们「已接线」。用户/客服看到的是两个不同的 422，
很难联想到「整个验证码链路根本没通」。建议在启动日志里显式打印
「验证码投递未接入：5 个验证码端点当前不可用」。

### 【中-6】`Rotate` 不校验令牌主体类型：admin ID 与会员 ID 碰撞会换出会员 access token

**位置**

- `internal/identity/client_auth_extra.go:712-719`（`refreshClaims` **没有 principal / typ 字段**，
  只有 `Type: "refresh"`）
- `internal/identity/client_auth_extra.go:618-628`（`Rotate` 用 `parseRefreshSubject` 解析成
  `uint64`，再用 `s.users.Get(ctx, userID)` 查 **`identity_users`**）
- `internal/identity/client_auth_extra.go:1813`（签发时硬编码 `authz.TypClient`）
- `cmd/adapter/identity_auth_extra.go:763-774`（撤销查询固定 `authz.TypClient`）

**攻击路径（当前不可触发，但接口没有防止）**

1. 假设将来 admin 登录也接入 refresh（`TODO REFRESH-LOGIN:2549-2551` 已指出会员口令登录
   待补，admin 侧同样可能补）。
2. `RefreshTokenCodec.IssueRefreshToken(ctx, subject, at)` 的 `subject` 是**任意字符串**
   （`client_auth_extra.go:733`），不携带「这是 admin 还是 client」。
3. 若用 admin ID（数字）签发，`Rotate` 会把它当会员 ID 查询 `identity_users`。
   `identity_admin_users.id` 与 `identity_users.id` 是**两套独立自增序列**，
   admin #5 大概率存在会员 #5。
4. 结果：**用 admin 的 refresh token 换出会员 #5 的 client access token**。
   这不是提权（拿到的是普通会员权限），而是**身份混淆**：管理员会话可以静默变成
   任意同号会员，反之亦然。若某个会员 ID 恰好是高权限测试账号，影响放大。

**当前状态**：`buildHandlers:997-1006` 只把 `RefreshTokens: refreshCodec` 传给 `AuthExtraDeps`，
而 `writeLoginTokens` 只服务会员登录/注册，admin 登录（`handleAdminLogin:383-411`）不签发
refresh。因此**当前不可触发**。但 `RefreshTokenCodec` 是导出接口，`IssueRefreshToken` 的
签名允许任何调用方传入任意 subject，没有任何装配期或类型层面的防护。

**建议**：在 `refreshClaims` 增加 `prn`（principal）字段，`IssueRefreshToken` 的签名改为
`IssueRefreshToken(ctx, principal, subject string, at time.Time)`，`Rotate` 校验
`prn == authz.TypClient` 且撤销查询用该值。这是**低成本、防未来回归**的改动，应在发码/刷新
正式上线前完成。

---

### 【中-7】并发重置密码：第二个请求死在验证码，而不是 CAS

**位置**

- `internal/identity/client_auth_extra.go:1246-1248`（验证码先消费）
- `internal/identity/client_auth_extra.go:1263-1270`（CAS 0 行 → 422）

**回答任务问题**：如果攻击者同时触发两次重置：

- 若两次用**同一个验证码**：第一条消费成功，第二条在 `s.codes.Verify` 就得到
  `ErrVerificationCodeInvalid` → 422「验证码错误或已过期」。CAS 根本不会被执行。
- 若两条**不同**的验证码（用户重发了码，或攻击者拿到两条）：第一条 CAS 成功并吊销会话，
  第二条读到的是**旧哈希**（`findByChannel` 在 CAS 之前完成），CAS 0 行 → 422
  「口令已被并发修改，请重新发起重置」。**不会覆盖第一条写入的新口令**，这是正确的。

**结论**：CAS 语义实现正确，`TestResetPasswordCASConflict:815-833` 覆盖了第二种场景。
但注意：第一种场景下第二条请求返回的是「验证码错误」而不是「已被使用」，与
「验证码不存在」同形（刻意的防枚举），用户无法区分「码错了」与「码已被自己用掉」。
这是可接受的取舍，但客服话术需要知道。

---

### 【低-10】注册的耗时侧信道（需有效验证码）

**位置**：`client_auth_extra.go:1079-1093`

**回答任务问题**：注册已存在账号返回 `422 PLT_VALIDATION_FAILED` + detail「该账号已被注册」
（`client_auth_extra.go:1088-1090`）；成功返回 201 + Location + TokenPair。

耗时差异：

- 失败路径若命中 `CountUsersByPhone > 0`，**不执行 INSERT**，比成功路径少一次写；
- 若并发导致 `uk_account` 1062，则多一次回滚。

差异约「一次 INSERT + 一次事务提交」，在毫秒级，且**需要先持有有效验证码**
（否则两条路径都在 `Verify` 处同形返回）。相对于「detail 直接告诉你已注册」，
时序信道的额外信息量为零。**不构成实际风险**，仅记录。

---

## 运维风险

1. **JWT secret 轮换的双重副作用**（见中-2）：refresh 全部失效（期望） + 在途验证码全部失效
   （非期望）。轮换需要选在低峰，并准备「用户重新获取验证码」的客服话术。
2. **`MemoryRevoker` 在非 prod 的多副本环境下失效**：`newAuthManager:82-89` 在
   `env != "prod"` 且未注入 Redis 时落到 `MemoryRevoker`。staging 若跑 2 个副本，
   「禁用用户 / 改密踢会话」只在处理该请求的实例上生效，其余实例仍放行 —— 而 staging 的
   测试人员会看到「有时生效有时不生效」的玄学。`auth_wiring.go:33-34` 的注释把 staging
   归为「本地开发」，但 staging 在实践中常是多副本。建议 staging 也强制 Redis，
   或至少在启动日志里打一条显眼的 WARN（现在没有）。
3. **Redis 故障 = 认证全挂**：`Rotate` 的 `RevokedRefresh` 故障返回 500
   （`client_auth_extra.go:610-613`），与 `authz.Verify` 的 fail-closed 一致。这是正确的
   安全取舍，但意味着 Redis 抖动会让**所有**刷新与已认证请求 500。需要 `/readyz` 覆盖
   Redis（`readinessFor` 已有，确认 prod 生效）与告警。
4. **审计空白**（见高-3）：安全事件无数据源。这是合规风险，不只是功能缺失。
5. **水位 1 小时 TTL 的隐性语义**（见严重-2）：运维若按「改密即踢人」写应急预案，会在
   1 小时后失效。必须写进 runbook。
6. **校验表无写入方**（见中-2 第 3 条）：部署到新库后，5 个验证码端点 100% 失败。上线前
   必须确认发码链路由谁写入挑战表。当前 `docs/planning/tasks/` 下没有对应任务文件
   （仓库里只有 `open-api-auth.md` / `sms-domain-readonly.md` 等，未见本批次的 task 文件），
   这一缺口没有被登记。
7. **`apiRoutes` 表 13 条全部 `wired=true`**（`routes.go:305-318`）：一旦某个能力在运行时
   退化（例如 `NewRefreshTokenService` 未来被改成可选），路由会挂 503 桩而不是 404。
   这是对的，但意味着「端点存在但不可用」会被客户端当作临时故障不断重试。

---

## 测试盲区

按「删掉这条测试会不会让某个真实缺陷漏过去」排序：

1. **没有并发用例**：`memAccounts` 无锁、`InTx` 同步执行（`client_auth_extra_test.go:255-261`），
   注册/改绑的判重竞态（高-1）在现有测试里**结构上不可能被发现**。需要 `-race` +
   真实 DB（`//go:build integration`）的并发用例，或至少一个能表达「两个事务读同一快照」的
   假存储。
2. **没有「水位过期后 refresh 复活」用例**（严重-2）：现有 `TestRefreshRotateRejectsRevoked`
   是静态 `revoked: true`，测不到 TTL。
3. **没有「登出后 refresh 仍可用」用例**（严重-1）：也就没有人会因此变红。
4. **没有限流用例**（高-2）：没有 429 路径。
5. **没有审计完整性用例**（高-3）：`TestHTTPChangePhoneSuccess:1788-1804` 断言了 action 与
   脱敏，但没有一张「6 个安全动作各自必须写审计」的表；`ActionSecurityPasswordReset`
   因此能长期不被引用。
6. **PII 断言的覆盖面不足**：`TestAuthExtraResponsesCarryNoSecrets:1822-1862` 只检查了
   login/code、偏好、支付宝；**未覆盖** register（201 响应含 TokenPair）、password/reset、
   me/phone、me/email 的成功响应。虽然它们实际不含 PII，但「安全专项」的说服力依赖覆盖完整。
   另外只断言了 phone（`13900002222`），**没有断言 email 的完整地址不出现在审计里**
   （`TestHTTPChangeEmailSuccess:1806-1816` 只查 204）。
7. **鉴权边界覆盖不全**：`TestHTTPExtraAuthBoundary:1439-1452` 只测了
   `notification_preferences` 缺令牌 401；`me/phone`、`me/email`、`me/alipay_account`
   的正反向都只有单一场景。
8. **没有「旧密钥挑战行」兼容用例**（中-2）：读不到「用 `app.key` 写的行」会失败这条。
9. **没有 4 位码的爆破预算用例**：`TestCodeDigestIsKeyed` 测了摘要性质，但没有测
   「N 条并存挑战 × 5 次」的总预算。
10. **`TestSQLVerifyCodeWrongBumpsAttempts`** 只覆盖单条候选；多条候选时的「打掉一条后
    下一条补位」语义没有用例。

---

## 与第 1 道可能重叠的点（不展开）

以下大概率第 1 道（常规代码审查）已覆盖，这里只列名，避免重复：

- `NewRefreshTokenService` / `NewClientAuthService` / `NewAuthExtraHandler` 的 fail-closed 构造
  与零值检查（`client_auth_extra.go:562-579, 912-932, 1718-1738`）。
- 验证码失败同形（422 + 固定 detail + 字段清单）与「先验码后查账号」的顺序。
- access / refresh 的密钥与 typ 双分离（`TestRefreshTokenDomainSeparation`）。
- 脱敏函数口径（`MaskPhoneNumber` / `MaskEmail` / `MaskAccount` / `MaskRealName`）。
- `writeError` / `writeCodeAuthFailure` / `writeRefreshFailure` 的错误出口收敛。
- `InTx` 的 ctx 作用域传事务、`LockUser` 显式拒绝非事务调用。
- `contactUserRow` 指针转换的同构前提（`cmd/adapter/identity_auth_extra.go:357-366`）——
  这条第 1 道一定会提，且确实是个隐患：sqlc 改列清单时编译期不报错。

另外两点第 1 道可能没提、但属于「非攻击面」，放在这里备案：

- `client_auth_extra.go:2536-2551` 的 4 个 TODO 都对应真实缺口，其中 `TODO REFRESH-ATOMIC`
  与 `TODO ALIPAY-REAUTH` 的安全影响已在本报告严重/中级别吸收；`TODO ALIPAY-REAL-NAME`
  是提现链路的隐患（填了账号但 `alipay_real_name` 为空会导致打款失败），需要在
  finance 侧确认容忍度。
- `client_auth_extra.go:253-277` 把 `verified` 语义从「账号+姓名都非空」放宽为「账号非空」，
  与旧系统 `hasBoundAlipayAccount()` 不同。这是有意的（契约没有明文姓名字段），但属于
  **迁移等价性差异**，按 `rules/migration.md` 必须显式记录，目前只在代码注释里。
