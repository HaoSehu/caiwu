---
status: draft-for-review
updated: 2026-11-17
owner: Claude Code 会话（编排 + 执行）
phase: P1
task: P1-SSO + P1-SESSION-REVOKE（合并）
---

# 跨站登录态 + 会话吊销设计（合并 P1-SSO / P1-SESSION-REVOKE）

> 本文是**设计稿**，不含代码改动。落地在 P3 `identity` 域 + P4 三端前端。
> 所有「现状」结论都带 `文件:行`；凡未取证的一律写进 §9「未决项」，不写成事实。

---

## 0. 结论摘要（先看这张表）

| # | 决策 | 理由（详见） |
| --- | --- | --- |
| D1 | **access token = 现有 HS256 JWT（15min，`internal/platform/authz` 不改）** | §2.1、§4 |
| D2 | **refresh token = 不透明随机串（32 字节），库里只存 SHA-256 摘要**，不是 JWT | §3.2。JWT refresh 无法「按会话」吊销，也无法做轮换/重用检测 |
| D3 | **Web（官网 + 用户中心）refresh token 走 `Domain=.coyjs.cn` 的 `HttpOnly; Secure; SameSite=Lax` Cookie；access token 只存内存** | §5。消除 `shared/runtime/session.ts:31-42` 自述的 XSS 可读残余风险 |
| D4 | **原生 App（`app_flutter`）保持 Bearer + 响应体下发 refresh token**，与 Web 分支互斥 | §5.5。App 无 Cookie 参与，`app_flutter/lib/core/store/session.dart:1-18` 用 Keystore 存 token |
| D5 | **禁用 / 改密码 / 管理员强制下线三个触发点，全部调用 `Manager.RevokeAllSessions` + 撤销 refresh 行**，禁止只调 `Manager.Revoke` | §4。`Revoke` 只覆盖「当前一个令牌」（`authz.go:202-219`） |
| D6 | **prod 拒绝 `MemoryRevoker` 已实现**，P3 只需把 `cache.RevokerAdapter` 注入 `newAuthManager` | §7.1。`cmd/api/auth_wiring.go:27-44`；`cmd/api/main.go:72` 目前传 `nil` |
| D7 | **多实例必须 NTP 对时（δ<1s）+ 时钟偏移告警**；另建议把「本机与 Redis 时钟差」纳入 `/readyz` | §6 |
| D8 | 跨站共享用**同主域 Cookie（方案 A）**；若未来官网/控制台不在同一 registrable domain，退化为**统一身份子域跳转（方案 B）** | §5.2、§5.5 |

**与 ADR-001 的关系**：ADR-001 只合并了 `console-v5` → `user-v4-console`；它明文声明「跨站登录态必须单独设计」（`docs/DECISIONS.md:33-39`）。本文就是那次「单独设计」。

---

## 1. 旧机制取证

### 1.1 事实（全部来自只读旧代码）

| 事实 | 证据 |
| --- | --- |
| 官网与控制台是两个独立部署站点，域名不同 | `frontend-user-v3-www/.env:3`（`VITE_PUBLIC_SITE_URL=https://www.coyjs.cn`）、`:4`（`VITE_CONSOLE_SITE_URL=https://console.coyjs.cn`） |
| 两端把 Bearer token 写进 **同主域脚本 Cookie**，靠 `domain=.coyjs.cn` 共享 | `frontend-user-v3-www/.env:5`、`frontend-user-v4-console/.env:6`（`VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn`）；`shared/runtime/session.ts:5-13`（`cookieDomain` 注释）、`:60-78`（`writeCookie`） |
| Cookie 名固定 `client_token`，另存 `client_last_active_at` 做空闲判定 | `frontend-user-v4-console/src/app/runtime/session.ts:5-9`、`frontend-user-v3-www/src/app/runtime/session.ts:3-7` |
| 凭证必须能被 JS 读到（塞 `Authorization` 头），因此 Cookie **不能** HttpOnly | `shared/runtime/session.ts:31-34`（注释自述）；`shared/runtime/http/client.ts:163-166`（`runtimeConfig.headers.Authorization = 'Bearer ' + token`） |
| Cookie 存活期写死 24h | `shared/runtime/session.ts:28`、`:69` |
| `SameSite=Lax` 是实测选择（Strict 会让外链落地首屏显示未登录） | `shared/runtime/session.ts:36-42` |
| 空闲超时（默认 3h）**在客户端判断**：过期就删本地 Cookie，服务端毫不知情 | `shared/runtime/session.ts:116`、`:160-176`；`backend/config/sanctum.php:7`（`idle_timeout` 默认 10800s） |
| 服务端另有 24h token 过期 + 按 `last_used_at` 的服务端 idle 兜底 | `backend/config/sanctum.php:6`；`backend/app/Providers/AppServiceProvider.php:141-161` |
| 后端是**纯 Bearer**（Sanctum `stateful` 为空），CORS 明确**不允许带凭证** | `backend/config/sanctum.php:4`；`backend/config/cors.php:57`（`'supports_credentials' => false`） |
| 登出只删**当前** token | `backend/app/Http/Controllers/Client/V2/AuthController.php:189-193`；`.../Admin/V2/AuthController.php:137-142` |
| 改密码删**全部** token（服务端唯一「全踢」路径） | `backend/app/Services/Auth/AuthService.php:659`（`$lockedUser->tokens()->delete()`，事务内 `:641`）、`:428`（重置密码） |
| 管理员改**自己**密码时**保留当前设备** | `backend/app/Services/Admin/Rbac/AdminStaffService.php:213-228`（`:220` 取 `currentAccessToken()->id`，`:225` 排除当前） |
| 禁用会员**不**吊销 token：只改 `status`，下次请求由中间件 403 拦住 | `backend/app/Services/User/UserService.php:233-238`（`toggleStatus` 仅 `update`）；`backend/app/Http/Middleware/EnsureClientAuthenticated.php:26-32` |
| 管理员启停员工**会**删全部 token | `backend/app/Services/Admin/Rbac/AdminStaffService.php:175-190` |
| 站内跨站跳转是「带查询参数的整页跳转」，不是服务端 SSO | `frontend-user-v3-www/src/utils/consoleUrl.js:1-60`（`buildConsoleUrl`）、`:127-135`（`navigateToConsole` 用 `window.location.assign`） |

### 1.2 旧机制的缺陷（新系统必须逐条闭合）

| # | 缺陷 | 后果 | 对应能力 |
| --- | --- | --- | --- |
| E1 | 凭证是非 HttpOnly 脚本 Cookie，XSS 可直接偷 24h 有效期的 token | 一次 XSS = 全天账号接管 | `C-IDN-022`、`R-18`（`DOMAIN-MODEL.md:576`） |
| E2 | 禁用会员**不吊销**已签发 token，最长存活 24h | 封号后仍可用 | `C-IDN-025`（`CAPABILITY-MATRIX.md:249`） |
| E3 | 空闲超时在客户端判断，攻击者改写本地 Cookie 即可绕过 idle；服务端 idle 只对「有 `last_used_at` 更新」的 token 生效 | idle 语义不可靠 | `C-IDN-022` |
| E4 | 无「管理员强制下线」能力 | 处置盗号/越权只能改密码 | `review-P0-2.md` 已记为 HIGH |
| E5 | token 生命周期与站点耦合（Cookie `max-age` 写死 24h，与后端过期各自为政） | 前后端超时语义漂移 | `shared/runtime/session.ts:28` |
| E6 | 跨站共享依赖「同一主域 + 两站都读同一个 JS 可读 Cookie」 | 任一站点 XSS 波及全站；换域名即失效 | `C-IDN-023` |

> 新系统**不复制** `client_token` 语义：`personal_access_tokens` 的 43 行数据按 `MIGRATION-MAP.md:144` 丢弃，用户重新登录（`MIGRATION-MAP.md:258`）。

---

## 2. 目标令牌模型

### 2.1 access token（沿用现有实现，不改）

`internal/platform/authz` 的对外契约（照抄源码，未臆造）：

```go
func (m *Manager) Issue(subject, principal string, scopes []string) (*IssuedToken, error) // authz.go:169
func (m *Manager) Verify(ctx context.Context, token string) (*Claims, error)             // authz.go:181
func (m *Manager) Revoke(ctx context.Context, c *Claims) error                           // authz.go:211
func (m *Manager) RevokeAllSessions(ctx context.Context, principal, subject string, current *Claims) error // authz.go:235
func (m *Manager) RevokeAllForSubject(ctx context.Context, principal, subject string) error                // authz.go:255
func (m *Manager) AccessTTL() time.Duration                                              // authz.go:166
```

`Claims` 字段固定为 `sub/typ/jti/iss/iat/exp/scopes`（`codec.go:82-90`），`typ` 只能是 `authz.TypAdmin` / `authz.TypClient`。吊销两级粒度见 `ASSUMPTIONS.md` A-11：

| 粒度 | 键 | 判定 |
| --- | --- | --- |
| 单令牌 | `authz:revoked:jti:<jti>`（`revoke.go:29`） | key 存在即失效（`revoke.go:179-181`） |
| 主体水位 | `authz:revoked:sub:<typ>:<sub>`（`revoke.go:30`、`:50-52`） | `iat < waterline` 即失效（`revoke.go:190`、`:317`） |

### 2.2 为什么 refresh 不能也是 JWT

1. **吊销粒度不够**：JWT refresh 只能靠同一套水位按 `iat` 一刀切，无法「只踢某一台设备」——旧系统「退出本设备」语义会丢失（见 §4.6）。
2. **无法做轮换/重用检测**：refresh 一旦泄露，攻击者可无限续期，服务端看不到「同一个 refresh 被用了两次」。
3. **无法承载会话级元数据**：设备、IP、`last_used_at`、撤销原因要能查、要能审计。

因此 refresh 采用**服务端有状态**设计（下一节）。

---

## 3. refresh token 设计

### 3.1 形态与存放

| 项 | 取值 | 说明 |
| --- | --- | --- |
| 生成 | `crypto/rand` 32 字节 → `base64.RawURLEncoding`（43 字符） | 与 `authz.newJTI`（`codec.go:338-344`）同源的随机性要求 |
| 传输（Web） | `Set-Cookie: __Secure-caiwu_rt=<raw>; Domain=.coyjs.cn; Path=/api/v1/client/auth; Expires=…; HttpOnly; Secure; SameSite=Lax` | 见 §5.3 |
| 传输（原生 App） | 登录/刷新响应体 `refresh_token` 字段 | App 不用 Cookie（`app_flutter/lib/core/store/session.dart:1-18` 用 Keystore） |
| 存储 | **只存 `sha256(raw)` 的 hex**，`UNIQUE KEY` | 库泄露不等于会话泄露 |
| 轮换 | 每次 `/token/refresh` 换新串，旧行标 `rotated_at` | §3.3 |
| 绝对有效期 | `JWT_REFRESH_TTL`（默认 7d，`config.go:170`） | 与 access `JWT_ACCESS_TTL` 的 `<` 关系已被配置校验强制（`config.go:194-196`） |
| 空闲有效期 | 建议 3h（沿用旧 `idle_timeout`，`sanctum.php:7`） | 落库 `last_used_at`，**服务端判断** |

### 3.2 表结构（identity 域，P1-SCHEMA-REST 落地）

> `SCHEMA-DESIGN.md:43` 现写 identity 10 表（`TABLE-MAP.md:36-45` 列 10 张）。本设计新增第 11 张，需同步更新两处台账（本文不修改它们）。

```sql
CREATE TABLE identity_refresh_tokens (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id       BIGINT UNSIGNED NOT NULL COMMENT 'identity_users.id / identity_admin_users.id',
  principal     VARCHAR(16) NOT NULL COMMENT 'admin / client',
  family_id     CHAR(32) NOT NULL COMMENT '会话家族（一次登录一个），轮换不变',
  token_hash    CHAR(64) NOT NULL COMMENT 'sha256(raw) hex',
  issued_at     DATETIME(3) NOT NULL,
  expires_at    DATETIME(3) NOT NULL,
  last_used_at  DATETIME(3) NULL COMMENT '服务端 idle 判定依据',
  rotated_at    DATETIME(3) NULL COMMENT '被轮换时刻；非空即不可再次使用（宽限见 §3.3）',
  revoked_at    DATETIME(3) NULL,
  revoke_reason VARCHAR(32) NULL COMMENT 'logout/password_change/disabled/admin_revoke/reuse_detected',
  replaced_by   CHAR(32) NULL COMMENT '轮换后的新 token_hash 前 16 位（仅诊断用）',
  ua_hash       CHAR(64) NULL,
  ip            VARBINARY(16) NULL,
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_token_hash (token_hash),
  KEY idx_user_active (user_id, principal, revoked_at),
  KEY idx_family (family_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='refresh 会话；只存摘要';
```

约束：无金额列；时间列 `DATETIME(3)` + UTC（`SCHEMA-DESIGN.md` §0 原则 2/3）；域内不建跨域外键（`user_id` 指向 identity 自己的表，可建 FK；`principal` 区分两端）。

### 3.3 轮换、重用检测与并发

```
POST /api/v1/client/auth/token/refresh
1. 取 refresh 串（Web: Cookie；App: body.refresh_token）
2. SELECT * FROM identity_refresh_tokens WHERE token_hash=sha256(raw) FOR UPDATE
3. 行不存在            → 401 IDN_UNAUTHENTICATED（不区分「伪造」与「已删」）
4. revoked_at 非空      → 401；若 revoke_reason='reuse_detected' 另计安全指标
5. expires_at <= UTC_TIMESTAMP(3) → 401（用**数据库时钟**判定，见 §6）
6. rotated_at 非空：
     6a. 距 rotated_at <= RefreshGraceWindow(10s) → 允许再换一次（同一 family），
         生成新行；仍把旧行 replaced_by 更新为最新
     6b. 超出宽限         → **重用检测**：整条 family 全部 revoked_at=now,
                            revoke_reason='reuse_detected'，写安全审计 + 告警，401
7. 重查用户状态（fail-closed）：不存在 / status 非启用 / deleted_at 非空 → 401
   （错误码对外统一 IDN_UNAUTHENTICATED，真实原因只进日志）
8. last_used_at 与上次相差 > IdleTimeout → 视为空闲过期：撤销 family，401
9. 事务内：旧行 rotated_at=now、新行插入、last_used_at=now
10. 签发 access token（Manager.Issue）+ 下发新 refresh（Cookie 或响应体）
```

三条硬性要求：

1. **第 2 步必须行锁**：两个标签页并发刷新时，无锁会生成两条有效 refresh。
2. **第 5、8 步必须用 DB 时钟**（`UTC_TIMESTAMP(3)`）比较，不把 `now` 传进 SQL 再比对——应用时钟偏移会让会话提前/延后过期。
3. **宽限窗口只放行「刚被轮换的上一代」**：不能实现成「任何已用过的都能再用」，否则重用检测形同虚设。

前端配套（P4 硬约束）：access token 过期前 60s 主动刷新，刷新请求必须**单飞**（同一时刻只允许一个 refresh 在途，其余等待同一 Promise），否则多标签页会互相触发重用检测。

---

## 4. 三个吊销触发点的确切调用

> 三个触发点都必须同时做两件事：**① 撤销 `identity_refresh_tokens` 行（DB 事务内）**、**② 调用 `Manager.RevokeAllSessions` 写 access token 水位（Redis）**。
> 只做 ① 会让已签发的 access token 活到 15min；只做 ② 会让 refresh 继续换出新的 access token（水位挡不住 refresh，因为 refresh 不是 JWT）。
> **绝不允许只调 `Manager.Revoke`**：它只写 `authz:revoked:jti:<jti>`（`authz.go:202-219`），只影响当前设备。

### 4.1 触发点 ①：禁用用户（`C-IDN-024` / `C-IDN-025`）

端点：`PATCH /api/v1/admin/users/{id}/status`（`api/openapi.yaml:4415-4451`，`operationId: adminUpdateUserStatus`；描述已要求「禁用即吊销」，`:4421-4425`）。

```go
// P3 identity 域服务层（示意；签名照抄 authz）
func (s *UserAdminService) Disable(ctx context.Context, userID int64, reason string, actor audit.Actor) error {
    // 1) DB 事务：改状态 + 撤销该用户全部 refresh 行
    err := s.tx.Do(ctx, func(ctx context.Context) error {
        if err := s.users.SetStatus(ctx, userID, StatusDisabled, reason); err != nil {
            return err
        }
        return s.refresh.RevokeAllForUser(ctx, userID, authz.TypClient, "disabled")
        // UPDATE identity_refresh_tokens
        //    SET revoked_at=UTC_TIMESTAMP(3), revoke_reason='disabled'
        //  WHERE user_id=? AND principal='client' AND revoked_at IS NULL
    })
    if err != nil {
        return err
    }

    // 2) Redis 水位：必须在事务提交之后
    if rerr := s.auth.RevokeAllSessions(ctx, authz.TypClient, strconv.FormatInt(userID, 10), nil); rerr != nil {
        // 见 §4.4「错误语义」：此时 refresh 已死，access 最多残留 AccessTTL
        s.metrics.RevokeFailure.WithLabelValues("disable").Inc()
        return errs.New(errs.CodePLTInternal, "").WithCause(rerr)
    }
    return nil
}
```

要点：

- **`current` 传 `nil`**：管理员禁用会员时，被禁用户手里的令牌由水位覆盖，无需 jti 级补充。这正是 `RevokeAllSessions` 注释里的用法（`authz.go:222-241`）。
- **顺序不能反**：若先写水位、事务随后失败，用户仍启用但所有设备被踢（用户可见伤害、且由于 refresh 行未撤销，攻击者仍能刷新），安全上零收益。因此**事务先、水位后**。
- **启用不解除水位**：水位单调上升（`authz.go:269`、`revoke.go:200-214`），解禁后新登录签发的 `iat` 必大于水位，因此天然可用；历史令牌不会复活。
- `principal` 必须是 `authz.TypClient`；`subject` 是十进制用户 ID 字符串（`validateSubject` 限制 ≤64 字节，`codec.go:69`）。

### 4.2 触发点 ②：改密码（`C-IDN-004b`）

端点：`PUT /api/v1/client/auth/me/password`（`api/openapi.yaml:280-315`，描述已写「吊销该用户的全部会话」）。

**错误写法（禁止）**：

```go
// ❌ 只踢当前设备：其它设备上的令牌仍可用到 exp
_ = s.auth.Revoke(ctx, currentClaims)
```

**正确写法**：

```go
func (s *PasswordService) ChangeClientPassword(ctx context.Context, userID int64, current *authz.Claims,
    oldPwd, newPwd string) error {
    // 1) 事务：行锁用户 → 校验旧密码 → 改 hash → 撤销全部 refresh 行
    err := s.tx.Do(ctx, func(ctx context.Context) error {
        u, err := s.users.GetForUpdate(ctx, userID)          // SELECT ... FOR UPDATE
        if err != nil { return err }
        if !s.hasher.Verify(u.PasswordHash, oldPwd) {
            return errs.New(errs.CodeIDNForbidden, "当前密码不正确") // 对外 409，见下
        }
        if err := s.users.SetPassword(ctx, userID, s.hasher.Hash(newPwd)); err != nil { return err }
        return s.refresh.RevokeAllForUser(ctx, userID, authz.TypClient, "password_change")
    })
    if err != nil { return err }

    // 2) access token：水位 + 当前 jti 一起写（唯一推荐入口）
    if rerr := s.auth.RevokeAllSessions(ctx, authz.TypClient,
        strconv.FormatInt(userID, 10), current); rerr != nil {
        s.metrics.RevokeFailure.WithLabelValues("password_change").Inc()
        return errs.New(errs.CodePLTInternal, "").WithCause(rerr)
    }
    return nil
}
```

要点：

- **必须传 `current`**：这里传不是「为了踢当前设备」（水位已经踢了），而是按 `RevokeAllSessions` 的设计补一条 jti 级条目兜住水位秒级边界（`authz.go:222-241`）。
- **`current` 的来源**：`Manager.Verify` 的返回值（`authz.go:181-201`）。**禁止自行构造 `Claims`**（`ASSUMPTIONS.md` A-11 的 L-8）。
- **现状缺口（P3 必须先补）**：`cmd/api/auth_wiring.go` 的 `requireAuth`（`:67-89`）校验完 claims 后**没有**放进 `request.Context()`，`grep` 全仓只有 `errs` 的 requestID 用了 context value（`internal/platform/errs/problem.go:88`）。P3 必须在装配层增加 claims 传递（例如 `withClaims(ctx, claims)` + `ClaimsFromContext`），否则本触发点拿不到 `current`，只能退化为 `nil`（可接受但少一层兜底），**且后续所有「本人操作」接口都需要它**。
- 改密码后当前设备也会下线（水位覆盖当前 token）。这与 `api/openapi.yaml:285-287` 的「全部会话已吊销」一致；前端应跳转登录页而不是弹错误。
- **管理员改自己密码**：`openapi.yaml` 目前**没有**该端点（只有超管重置他人密码 `:4998-5010`）。旧系统用「排除当前 token」（`AdminStaffService.php:213-228`）保留当前设备；新方案若统一全踢，属于行为差异，列入 §9 未决项 U-5。

### 4.3 触发点 ③：管理员强制下线（新能力，`C-IDN-024` 配套）

旧系统完全没有（`review-P0-2.md:93`）。本设计新增：

```
POST /api/v1/admin/users/{id}/sessions/revoke
权限：user.manage（沿用旧权限码风格；命名争议见 API-DESIGN.md:584 的 D-2）
请求：{ "reason": "账号疑似被盗" }   // 必填，≤500，写审计
响应：204
```

```go
func (s *SessionAdminService) ForceRevoke(ctx context.Context, userID int64, reason string, actor audit.Actor) error {
    // 1) DB 事务：只撤销会话，不改用户状态
    if err := s.tx.Do(ctx, func(ctx context.Context) error {
        return s.refresh.RevokeAllForUser(ctx, userID, authz.TypClient, "admin_revoke")
    }); err != nil {
        return err
    }
    // 2) 水位：踢掉全部已签发 access token
    if rerr := s.auth.RevokeAllSessions(ctx, authz.TypClient, strconv.FormatInt(userID, 10), nil); rerr != nil {
        return errs.New(errs.CodePLTInternal, "").WithCause(rerr)
    }
    // 3) 审计（append-only；ActorType=admin）
    return s.audit.Record(ctx, &audit.Entry{
        ActorType: audit.ActorAdmin, ActorID: actor.ID,
        Action: "identity.sessions.revoke", TargetType: "user", TargetID: strconv.FormatInt(userID, 10),
        Result: audit.ResultSuccess, Detail: "reason=" + reason,
        RequestID: httpx.RequestIDFromContext(ctx),
    })
}
```

同类触发点（同批实现，同一套调用，不再单列设计）：

| 触发 | 调用 |
| --- | --- |
| 管理员重置会员密码（`AuthService.php:423-429` 旧路径） | 事务内撤销 refresh 行 + `RevokeAllSessions(ctx, TypClient, uid, nil)` |
| 管理员重置员工密码（`openapi.yaml:4998`，旧 `AdminStaffService.php:199-211` 删全部 token） | 同上，`principal=authz.TypAdmin` |
| 管理员启停员工（`openapi.yaml:4973-4996`，旧 `:175-190`） | 同上，`principal=authz.TypAdmin` |
| 删除/软删用户（`identity_users.deleted_at`，`SCHEMA-DESIGN.md:27`） | 同上，`revoke_reason='deleted'` |

### 4.4 错误语义与失败模式（必须按这个口径实现，不能自创）

`RevokeAllSessions` 的返回 error 语义是：**先写水位、再写 jti；jti 失败会返回 error，但当前令牌已被水位覆盖**（`authz.go:227-241`；`ASSUMPTIONS.md` A-11 的 L-10）。因此：

| 场景 | 期望行为 |
| --- | --- |
| Redis 写失败，DB 事务已提交 | 返回 `PLT_INTERNAL`（500），**不回滚**已完成的禁用/改密；记指标 + 告警。残留 access token ≤ `JWT_ACCESS_TTL`（默认 15min），且 refresh 已死、refresh 端点复查状态会拒绝 |
| 写水位成功、jti 写失败 | 同上返回 500，但**已实际全踢**；不得向用户提示「吊销失败，令牌仍可用」 |
| DB 事务失败 | 直接返回错误；**不调用** `RevokeAllSessions`（保持「状态未变则会话未变」） |
| Redis 完全不可用 | 所有已认证请求 fail-closed → `PLT_INTERNAL`（`authz.go:186-197`），`/readyz` 应把实例摘流（§7.2） |

### 4.5 为什么水位挡不住 refresh（这是设计必须显式写出的边界）

`Verify` 只在 access token 上跑（`authz.go:181-201`）；refresh 端点不经过 `Verify`，只查 `identity_refresh_tokens`。因此：

- **禁用一个只依赖水位的实现**：攻击者仍可拿未撤销的 refresh 换新 access token（新 token 的 `iat` 晚于水位 → 放行）。
- **所以每个触发点都必须撤销 refresh 行**（§4.1-4.3 的第 1 步），水位只是「补齐已签发 access 的剩余 15min」。

### 4.6 允许使用单令牌 `Revoke` 的唯一场景

| 场景 | 调用 | 结果 |
| --- | --- | --- |
| 「退出本设备」（`openapi.yaml:197-206`） | `Revoke(ctx, current)` + 撤销**该 family** 的 refresh 行 | 其它设备不受影响 |
| 「退出所有设备」（可选新增） | `RevokeAllSessions(ctx, typ, sub, current)` + 撤销该用户全部 refresh 行 | 全部下线 |

---

## 5. 跨站共享方案（官网 ↔ 用户中心）

### 5.1 现状语义必须保留的部分（`C-IDN-023`）

1. 在官网登录后进入控制台，**不需要二次登录**。
2. 任一站退出登录，另一站也应失效（旧机制是删共享 Cookie，天然成立；新机制靠 refresh 行撤销 + 共享 Cookie 删除）。
3. 外链进入（邮件、搜索结果）首屏不能显示「未登录」（`shared/runtime/session.ts:36-42` 的实测结论）。

### 5.2 方案 A（推荐）：同主域 HttpOnly refresh Cookie

```
浏览器
 ├─ www.coyjs.cn      (官网 SPA)
 ├─ console.coyjs.cn  (用户中心 SPA)
 └─ api.coyjs.cn      (Go API)
        ▲
        └─ __Secure-caiwu_rt  Cookie: Domain=.coyjs.cn; Path=/api/v1/client/auth; HttpOnly; Secure; SameSite=Lax
```

登录流程（任一站）：

```
POST https://api.coyjs.cn/api/v1/client/auth/login      (credentials: 'include')
  ← 200 { access_token, expires_in, token_type }       (body)
  ← Set-Cookie: __Secure-caiwu_rt=…; Domain=.coyjs.cn; Path=/api/v1/client/auth; HttpOnly; Secure; SameSite=Lax
     access_token 只放内存（Zustand / 模块变量），不落 localStorage、不落 Cookie
```

进入另一站：

```
POST /api/v1/client/auth/token/refresh  (credentials: 'include'，无 body)
  ← 200 { access_token, expires_in }
  → 该站拿到 access token，继续用 Authorization: Bearer 调业务接口
```

`SameSite=Lax` 为什么够用：`www.coyjs.cn` 与 `api.coyjs.cn` 属于**同一 site**（registrable domain 都是 `coyjs.cn`），跨 origin 但同 site 的 XHR 会携带 Lax Cookie。Lax 真正拦的是**跨 site** 的 POST/子资源；refresh 是 POST，因此跨站页面无法发起带 Cookie 的刷新（CSRF 主要面被结构性消除）。

### 5.3 Cookie 属性表（逐项定死，实施时照抄）

| 属性 | 值 | 理由 |
| --- | --- | --- |
| Name | `__Secure-caiwu_rt`（client）/ `__Secure-caiwu_admin_rt`（admin） | `__Secure-` 前缀强制 Secure；`__Host-` 要求不带 Domain，与跨子域共享互斥 |
| Domain | `.coyjs.cn`（client）/ admin 端不设 Domain（同源单站） | 对齐旧 `VITE_SESSION_COOKIE_DOMAIN`（`frontend-user-v4-console/.env:6`） |
| Path | `/api/v1/client/auth`（client）/ `/api/v1/admin/auth`（admin） | 限制外泄面；refresh/logout 都在该前缀下 |
| HttpOnly | 是 | 消除 `shared/runtime/session.ts:31-34` 自述的 XSS 可读风险 |
| Secure | 是 | 生产全站 HTTPS（`ops/nginx/caiwu.conf:74-82`） |
| SameSite | `Lax` | 见 §5.2；不用 `Strict`（`shared/runtime/session.ts:39-42` 实测理由） |
| Max-Age/Expires | 跟随 `JWT_REFRESH_TTL`，服务端每次刷新重发 | 不再写死 24h（现状 `shared/runtime/session.ts:28`） |
| 清除 | 同一 Domain/Path/SameSite/Secure 组合下发 `Max-Age=0` | 旧代码已踩过「属性不一致导致删不掉」（`shared/runtime/session.ts:83-108`） |

### 5.4 配套的后端/前端改动（P3/P4 必做，这里只登记）

| # | 改动 | 现状证据 |
| --- | --- | --- |
| C1 | CORS 允许携带凭证且 origin 精确白名单 | 旧 `backend/config/cors.php:57` 为 `false`；新 `reconstruction/` 无 CORS 中间件（grep 零命中） |
| C2 | refresh/logout 端点校验 `Origin`/`Referer` 属于 `*.coyjs.cn` 白名单 | 防 Lax 的边界情况（Chrome 的 Lax+POST 2 分钟宽限） |
| C3 | 前端 `fetch` 全部 `credentials: 'include'`（仅 auth 端点需要） | 旧 `shared/runtime/http/client.ts:163-166` 只设 Authorization |
| C4 | access token 存内存 + 启动时静默 refresh | 旧实现存 Cookie/localStorage（`shared/runtime/session.ts:120-137`） |
| C5 | 多标签页 refresh 单飞 + BroadcastChannel 同步登出 | §3.3 第 3 条 |
| C6 | 官网 SSR（若 P4 采用）转发 Cookie 换取 access token | 见 §9 U-4（框架未定） |

### 5.5 备选方案 B（不同 registrable domain 时）：统一身份子域跳转

若未来官网迁到不同主域（如 `.example.com`），Cookie 无法共享，退化为：

```
https://id.coyjs.cn/authorize?redirect_uri=https://console.coyjs.cn/callback&state=…
  → 登录（或复用 id 域 Cookie）
  → 302 redirect_uri?code=<一次性交换码>
  → 站点后端 POST /oauth/token 换 access+refresh（refresh 随后写本站 Cookie）
```

与现有 `login-as` 的一次性交换码模式同构（`openapi.yaml:4453-4511` `adminCreateLoginAs` / `adminExchangeLoginAs`），可复用其审计与过期语义，**不引入 OIDC 依赖**。

**不采纳方案 C**：用 `postMessage` 传递 access token。它把凭证重新暴露给 JS（与 D3 目标相悖），且来源校验难做对。

### 5.6 原生 App 分支（不能忽略）

`app_flutter` 是 Bearer 客户端，无 Cookie（`app_flutter/lib/core/net/api_client.dart:32-35`、`lib/core/store/session.dart:1-18`）。规则：

1. 登录/刷新请求带 `client_kind: "native"`（或 `X-Client-Kind: native`），响应**体**下发 `refresh_token`，**不** Set-Cookie。
2. Web 分支带 `client_kind: "web"`，响应**不**含 `refresh_token`（避免被 XSS 读到），只 Set-Cookie。
3. 两个分支的 refresh 行、轮换、重用检测、吊销语义完全一致。
4. 现有 `TokenPair` 把 `refresh_token` 列为 required（`api/openapi.yaml:10293`），需改为「web 模式省略 / native 模式必填」——见 §8。

---

## 6. 时钟偏斜处理

### 6.1 代码里所有依赖时钟的点（逐点列出，避免「以为只有一处」）

| # | 位置 | 依赖 | 偏斜后果 | 现状保护 |
| --- | --- | --- | --- | --- |
| T1 | `codec.go:153-154` | `iat=now`、`exp=now+TTL` | 实例快 δ → 令牌寿命实际缩短 δ | 无（设计接受，δ<1s 时影响 <0.01%） |
| T2 | `codec.go:289` | `iat` 最多超前 `clockSkew=60s`（`codec.go:34`） | 签发实例快 >60s → 自己签的 token 被别的实例判 401 | 60s 容忍 |
| T3 | `codec.go:292` | `now >= exp` 即过期 | 验证实例快 δ → 提前 δ 失效 | **刻意不放宽 exp**（`API-DESIGN.md:212`） |
| T4 | `authz.go:215` | `Revoke` 用 `claims.exp` 作条目过期时刻 | 无（绝对时刻，存储侧判定） | `cache.go:92-117` 用 `EXAT`；注释 `:97-105` 明确不做本机过期判断 |
| T5 | `authz.go:262-263`、`:286` | 水位值 `before = 本机 now + 1` | 禁用实例快 δ → 之后 δ 内新登录被误杀；慢 δ → δ 内旧令牌漏吊销 | **未修复，已记录**（`ASSUMPTIONS.md` A-11 L-1 ③） |
| T6 | `authz.go:270` | 水位条目 `expireAt = now + accessTTL + clockSkew` | 快实例 → 条目多留 δ；慢实例 → 可能算到过去 | 存储侧下限保护：`MinWaterlineTTL=1h`（`revoke.go:44`）+ Lua `TIME`（`cache.go:169-176`、`revoke.go:213`） |
| T7 | `revoke.go:342-346`（Memory 实现） | 同样抬到 `now+MinWaterlineTTL` | 仅测试路径 | 有 |
| T8 | refresh 行 `expires_at` / `last_used_at` | 应用时钟 vs DB 时钟 | 会话提前/延后过期 | **要求**：SQL 用 `UTC_TIMESTAMP(3)` 比较（§3.3 第 2 条），不传应用 `now` |
| T9 | refresh 轮换宽限（10s） | 应用时钟 | 宽限窗口抖动 | 用 DB 时钟算差值（`TIMESTAMPDIFF`） |

### 6.2 强制运维要求（升级 `ENGINEERING.md §6` 的落地方式）

1. **NTP 必须启用**：Linux 用 `chrony`（或 `systemd-timesyncd`），配置 2 个以上内网/公网源；容器内不得关闭宿主时钟同步。
2. **告警阈值**：
   - `|offset| > 500ms` → warning（持续 5min）
   - `|offset| > 5s` → critical（立即；此时水位精度已不可接受）
   - `chronyd` 处于 `Not synchronised` 状态 → critical
3. **指标**：导出 `node_timex_offset_seconds`（node_exporter）或应用内 `clock.offset_seconds` gauge。
4. **建议新增就绪检查**（需裁决，见 U-9）：`/readyz` 增加 `clock` 检查项——用 Redis `TIME` 与本地 `time.Now()` 比对，`|δ| > 60s`（即 `clockSkew`）时返回 503。理由：T2/T5 的容忍上限就是 60s，超过它「校验与吊销的语义都不可信」。当前 `readinessCheckers` 为空（`cmd/api/main.go:141`），`/readyz` 固定 503（`cmd/api/health.go:35-43`）。
5. **不做的妥协**：不把 `exp` 放宽成 `exp + skew`（会让令牌寿命超出契约，且掩盖时钟故障）；不把水位改成「存储侧时钟」——`RevokeAllForSubject` 拿不到存储侧时钟，要改必须同时改 `Revoker` 接口（`authz.go:81-85`），属于跨批改动，列入 U-10。

### 6.3 设计上的兜底逻辑（即使 NTP 失效也不至于长期失守）

- 禁用/改密码**同时撤销 refresh 行**（§4），因此水位漏吊销的最坏影响被 `JWT_ACCESS_TTL`（15min）封顶，而不是 refresh 的 7d。
- refresh 端点每次**复查用户状态**（§3.3 第 7 步），所以「水位漏、refresh 行也没撤」的双重故障下，仍会在下一次刷新（≤15min）被拒。
- 水位条目有 1h 下限（`revoke.go:44`），不会因时钟偏移而「刚写就消失」。

---

## 7. 装配与运维

### 7.1 吊销实现的装配（现状 + P3 动作）

现状（已实现，证据）：
- `newAuthManager` 在 `APP_ENV=prod` 时：`nil` → 报错；**类型检查**拒绝 `*authz.MemoryRevoker`（`cmd/api/auth_wiring.go:27-44`）。
- 测试锁定：`TestNewAuthManagerRejectsMemoryInProd`、`TestNewAuthManagerRejectsMemoryRevokerInProd`、`TestNewAuthManagerAcceptsRedisRevokerInProd`、`TestNewAuthManagerAllowsMemoryOutsideProd`（`cmd/api/auth_wiring_test.go:29/57/66/37`）。
- `main.go:72` 目前传 `nil` → **prod 会启动失败**（预期，P3 前未接 Redis）。

P3 动作：
```go
rdb, err := cache.Open(ctx, &cfg.Redis)
adapter, err := cache.NewRevokerAdapter(rdb)   // cache.go:79
authMgr, err := newAuthManager(cfg, adapter)  // 传入真实实现
```
并保留编译期断言 `var _ authz.RedisClient = (*cache.RevokerAdapter)(nil)`（`auth_wiring.go:95`）。

### 7.2 `/readyz` 必须包含 Redis

- 吊销是 fail-closed（`authz.go:192-196`），Redis 不可用时**所有**已认证请求 500。若实例仍留在负载均衡里，表现为「全站登录态炸裂」。
- 因此在 `readinessCheckers`（`main.go:132-141`）加入 `cache.Check(ctx, rdb, …)`（`cache.go:56`），失败即摘流；`/healthz` 保持只查进程（`health.go:1-11` 的语义区分必须保留）。

### 7.3 多实例

| 项 | 要求 |
| --- | --- |
| 吊销状态 | 只能 Redis（`MemoryRevoker` 仅本地/测试，`revoke.go:240-246` 注释） |
| 时钟 | NTP + 告警（§6.2） |
| jti 唯一性 | `crypto/rand` 128bit（`codec.go:338-344`），实例间无需协调 |
| issuer / secret | 全实例同一 `JWT_ISSUER` / `JWT_SECRET`（`config.go:166-171`，prod ≥32 字节 `:191`） |
| 水位上限 | `MinWaterlineTTL=1h` 存储侧兜底（`revoke.go:44`、`cache.go:160-180`） |
| refresh 行 | 单一 MySQL，行锁即可；无需分布式锁 |

### 7.4 密钥轮换（不在本批实现，登记）

`authz` 不支持 `kid`、单密钥（`DECISIONS.md` ADR-009 影响段）。轮换 `JWT_SECRET` 会让所有已签发 access token 立即 401（15min 内自然消失），refresh 不受影响（不是 JWT）→ 可接受，但需要发布手册写清「轮换窗口内用户需重新获取 access token（静默 refresh 即可）」。

---

## 8. 契约变更清单（OpenAPI，P3 实施）

| # | 位置 | 现状 | 需要的变更 |
| --- | --- | --- | --- |
| A1 | `api/openapi.yaml:197-206` `clientLogout` | 只吊销当前 jti | 增加「撤销当前 family 的 refresh 行」；Set-Cookie 清除 |
| A2 | `api/openapi.yaml:209-233` `clientRefreshToken` | 请求体 `required: [refresh_token]`（`:221-223`），200 返回完整 `TokenPair` | Web 模式改为**无 body + Cookie**；响应只需 `access_token/expires_in/token_type`；native 模式保留 body |
| A3 | `api/openapi.yaml:10291-10304` `TokenPair` | `refresh_token` 为 required | 拆成 `AccessToken`（access 部分）+ `TokenPairNative`（含 refresh）；或把 `refresh_token` 改为 optional 并注明「仅 native」 |
| A4 | `api/openapi.yaml:157-195` `clientLogin` | 200 → `TokenPair` | Web: Set-Cookie + access 体；native: 原样 |
| A5 | `api/openapi.yaml:9567-9606` `adminLogin`、`:9608-9635` `adminLoginMfa` | 响应体内联 `refresh_token`（`:9599`） | 改为 Set-Cookie（admin 专用 Cookie，无 Domain） |
| A6 | `:4415-4451` `adminUpdateUserStatus` | 描述已要求吊销 | 无需改契约，实现按 §4.1；补充「返回 500 表示存在未完成动作」的说明 |
| A7 | 新增 `POST /api/v1/admin/users/{id}/sessions/revoke` | 不存在 | §4.3 |
| A8 | 新增（可选）`POST /api/v1/client/auth/logout-all` | 不存在 | §4.6；用于「退出所有设备」 |
| A9 | `:280-315` `clientChangePassword` | 描述已要求全吊销 | 实现按 §4.2；补 500 语义说明 |
| A10 | 错误码 | `errs.go:71-75` 已有 `IDN_*` | refresh 失败统一 `IDN_UNAUTHENTICATED`，**不新增**可枚举错误码 |

---

## 9. 未决项

| # | 问题 | 影响 | 建议 | 需谁裁决 |
| --- | --- | --- | --- | --- |
| U-1 | `identity_refresh_tokens` 已超出 `SCHEMA-DESIGN.md:43` 的「identity 10 表」口径 | 需同步 `SCHEMA-DESIGN.md` 与 `TABLE-MAP.md`（本文按约束不改台账） | P1-SCHEMA-REST 落地时一并更新为 11 表 | 编排会话 |
| U-2 | 新工程**没有 CORS 中间件**（`reconstruction/` grep 零命中），旧配置 `supports_credentials=false`（`backend/config/cors.php:57`） | 未实现前，Cookie 方案在浏览器中直接不可用 | P3 增加 `platform/httpx/cors.go`：精确 origin 白名单 + `Access-Control-Allow-Credentials: true` + `Vary: Origin` | 编排会话 |
| U-3 | `requireAuth` 未把 claims 放入 context（`auth_wiring.go:67-89`） | 改密码/强制下线拿不到 `current`；所有「本人操作」接口受阻 | P3 装配层加 `ClaimsFromContext`（不要给 `platform/authz` 引入 `net/http` 依赖） | 编排会话 |
| U-4 | 官网框架未定：`docs/tasks/P4-FRONTEND.md:1-15` 写「三端 React + Vite」，`DOMAIN-MODEL.md:519` 写「www: Next.js 15 + TDesign」 | 影响 SSR 下 Cookie 转发与首屏登录态 | P4 开工前裁决；若 SSR，则服务端转发 Cookie 调 refresh（Cookie 可用，localStorage 不可用） | 用户 |
| U-5 | 管理员改自己密码是否踢当前设备：契约里**无该端点**，旧行为保留当前（`AdminStaffService.php:213-228`） | 影响管理员体验 | 建议统一全踢（与会员一致），前端跳登录；若要保留当前，需令牌版本号方案（超本批） | 用户 |
| U-6 | 权限码命名 `user.manage` vs `admin:user:manage`（`API-DESIGN.md:584` D-2） | 影响 A7 端点契约 | 沿用旧 `user.manage`，避免前端权限码二次迁移 | 编排会话 |
| U-7 | refresh 轮换宽限窗口取值（建议 10s） | 太短：多标签页互相踢；太长：被窃 token 可用窗口变大 | 10s + 前端单飞；P4 实测多标签页行为后定稿 | 编排会话 |
| U-8 | 空闲超时是否启用：旧系统客户端 3h（`shared/runtime/session.ts:116`）+ 服务端 24h（`sanctum.php:6`） | 影响「免登录体验」与安全 | 建议 refresh 绝对 7d、idle 3h（落库判定）；需确认业务是否接受 | 用户 |
| U-9 | `/readyz` 是否加「时钟偏移 >60s 即 503」 | 可能因 NTP 抖动误摘流 | 建议先只告警（5s critical），观察 1 个发布周期后再决定是否 503 | 编排会话 |
| U-10 | 是否把水位数值改为「存储侧时钟」 | 可消除 L-1 ③，但要改 `Revoker` 接口与 `SetMaxIntAt` 语义 | 不建议本批改；先靠 §4 的 refresh 撤销把影响封顶 15min | 用户 |
| U-11 | 管理员「强制下线」是否需要通知被踢用户（邮件/站内信） | 影响用户体验与审计完整性 | 建议只写审计 + 安全日志，不发邮件（避免暴露管理员处置动作） | 用户 |
| U-12 | `refresh` 端点限流策略（按 session + 按 IP） | 防暴力枚举 refresh 串（43 字符，空间足够，但限流仍是纵深） | 建议 `platform/ratelimit`：每 session 10/min、每 IP 120/min | 编排会话 |
| U-13 | 官网 iframe/嵌入式场景是否要求 `SameSite=None` | 若存在需要跨站嵌入的页面，Lax 会阻断 | 本设计默认无此需求；若出现，需单独评估（`None` 必须配 CSRF token） | 用户 |

---

## 10. 验收建议（P3 实现时按此写测试，不记数字）

| # | 用例 | 断言 |
| --- | --- | --- |
| 1 | 禁用用户：DB 状态 + refresh 行 + 水位 | 旧 access 立即 401；旧 refresh 换不到 access；解禁后旧令牌仍不可用；新登录可正常用 |
| 2 | 改密码：`RevokeAllSessions` 被调用且带 current | 当前与其它设备的 access 均 401；全部 refresh 行 `revoked_at` 非空；审计写入 |
| 3 | 改密码**不**只调 `Revoke` | 变异：把调用改成 `Revoke(ctx,current)` 必须让用例 2 变红 |
| 4 | 强制下线只影响目标用户 | 目标 401；其它用户与其 refresh 不受影响 |
| 5 | 退出本设备不影响其它设备 | 仅当前 family 的 refresh 撤销 |
| 6 | refresh 轮换与重用检测 | 首次成功；宽限内二次成功；宽限外二次 → family 全灭 + 审计 |
| 7 | 并发刷新 | 两个并发请求最多产生一条有效新 refresh（行锁生效） |
| 8 | 禁用后 refresh 复查状态 | 即便 refresh 行漏撤，`status != active` 时仍 401 |
| 9 | prod 拒绝 MemoryRevoker | 已有测试（`auth_wiring_test.go:29/57`）保持绿 |
| 10 | Redis 故障 | 业务 401/500 fail-closed；`/readyz` 503 |
| 11 | Cookie 属性 | 集成测试断言 `HttpOnly/Secure/SameSite=Lax/Domain/Path` 与 §5.3 表逐项一致 |
| 12 | native 分支 | 响应体含 `refresh_token`、无 Set-Cookie；web 分支相反 |

---

## 附：证据索引（只读旧代码，便于复核）

| 主题 | 文件:行 |
| --- | --- |
| Cookie 共享实现 | `shared/runtime/session.ts:3-13`、`:44-108`、`:115-137` |
| XSS 可读自述 | `shared/runtime/session.ts:31-42` |
| Authorization 头注入 | `shared/runtime/http/client.ts:163-166` |
| 两端域名配置 | `frontend-user-v3-www/.env:3-5`、`frontend-user-v4-console/.env:3-6` |
| 旧允许凭证 = false | `backend/config/cors.php:57` |
| 旧 Bearer-only | `backend/config/sanctum.php:4-8` |
| 改密全踢 | `backend/app/Services/Auth/AuthService.php:641-679`（`:659`） |
| 管理员改自己密码保留当前 | `backend/app/Services/Admin/Rbac/AdminStaffService.php:213-228` |
| 禁用会员不吊销 | `backend/app/Services/User/UserService.php:233-238` |
| 禁用靠中间件拦 | `backend/app/Http/Middleware/EnsureClientAuthenticated.php:26-32` |
| 登出只删当前 | `backend/app/Http/Controllers/Client/V2/AuthController.php:189-193` |
| 客户端 idle | `shared/runtime/session.ts:116`、`:160-176` |
| 服务端 idle 兜底 | `backend/app/Providers/AppServiceProvider.php:141-161` |
| 受限接口 | `internal/platform/authz/authz.go:81-84`、`:166-287` |
| jti/水位键 | `internal/platform/authz/revoke.go:28-52` |
| 存储侧下限保护 | `internal/platform/authz/revoke.go:33-44`、`:213`；`internal/platform/cache/cache.go:160-201` |
| 时钟容忍 | `internal/platform/authz/codec.go:34`、`:289-294` |
| 装配拒绝 Memory | `cmd/api/auth_wiring.go:27-44`、`:95`；`cmd/api/main.go:72` |
| 就绪检查 | `cmd/api/main.go:132-141`；`cmd/api/health.go:1-11` |
