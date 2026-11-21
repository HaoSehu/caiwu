# 批次 client-auth-remaining 命令回执

**执行**：2026-11-21
**状态**：代码完成、测试全绿、第 2 道（红队）审查的严重项已修

## 1. 实现范围

13 个 operation 全部挂载：

| 分类 | 端点 |
| --- | --- |
| 纯数据库 | `POST /client/auth/token/refresh`、验证码登录、注册、重置密码、改绑手机/邮箱、通知偏好读写、支付宝账号读写 |
| 显式拒绝桩 | `POST /client/auth/codes/sms`、`POST /client/auth/codes/email`（先做完整入参校验，再返回「未接入」，**不伪造 202**） |
| 配置 | `GET /client/auth/captcha/config`（无 provider 时返回 `enabled:false, provider:none`，契约合法值） |

## 2. 验证

```text
go build ./...      通过
go vet ./...        通过
go test ./...       全部 ok
go test -race ./internal/identity/   通过（408s，无 DATA RACE）
spectest            166 条路由 / 331 spec 路径，双向一致
sqlc diff           无差异
```

## 3. 第 2 道（红队）审查的修复

报告：`docs/reviews/review-client-auth-remaining-2.md`，结论 REQUEST_CHANGES。

### 严重-1：登出不吊销刷新令牌 —— 已修

**问题**：`handleClientLogout` 只 `Revoke(access 的 jti)`。刷新令牌按**自己的 jti
与主体水位**校验，两者都没变，所以被偷的 refresh token 在用户「退出登录」后
仍能续期到 7 天后。

**修复**：登出时额外调用 `RevokeAllForSubject` 写主体水位，覆盖该用户已签发的
全部凭据（access + refresh）。

`TokenRevoker` 接口随之扩展两个方法，注释说明为什么两者都必须有。
水位写失败只记日志、不改变响应——jti 已吊销，当前令牌必然失效；
水位失败是需要运维介入的降级状态，不该让用户看到「登出失败」而反复重试。

**回归测试**：`TestClientLogoutRevokesRefreshTokens` 断言两件事都发生了。

### 严重-2：主体水位 TTL（1 小时）短于 refresh 寿命（7 天）—— 已修

**问题**：`RevokeAllForSubject` 的 `expireAt = now + accessTTL + clockSkew`
（约 16 分钟，存储侧抬到 1 小时）。水位条目过期后 `iat < waterline` 就失去
依据，所有签发时刻早于水位的凭据全部复活——**包括刷新令牌**。

```
t0        用户改密码（写水位 now+1h）
t0+1h     水位过期，条目消失
t0+1h+ε   被盗的 refresh token（iat < 水位）重新通过校验 → 续期成功
```

这正好落入 openapi 在「重置密码」处批判的坑：「access/refresh 全部失效，
而不是等 refresh 自然到期」。

**修复**：`Manager` 增加 `credentialTTL`，水位 TTL 改用它；新增
`authz.WithCredentialTTL(ttl)` Option，`newAuthManager` 传入
`cfg.JWT.RefreshTTL`。默认值保持 `accessTTL`（不设置时不改变原行为）。

**回归测试**：
- `TestWaterlineTTLCoversLongerCredentials`：推到 `refreshTTL/2` 时水位仍应有效。
  **不设 WithCredentialTTL 时这条会失败**——它是修复有效性的证明。
- `TestWaterlineTTLDefaultIsAccessTTL`：反向保护，默认值不能被意外改大。

### 高-3：安全审计完全未接线 —— 部分修复

- `audit()` 的 nil 分支补上 `user_id` 与 `detail`（原先只有 action，生产上无法追查「是谁」）
- `ActionSecurityPasswordReset` 从死常量变为真正被使用：`ResetPassword` 改为返回
  被重置的用户 ID，handler 写审计

**未完成**：仓库没有通用的认证安全审计表（只有 `platform_archive_audit_logs`），
`Auditor` 仍为 nil。补齐需要新迁移 + 适配器，属独立批次。

### 高-1（判重竞态）与 高-2（零限流）—— 未修，已记录

| 编号 | 问题 | 为什么不修 |
| --- | --- | --- |
| 高-1 | phone/email 无唯一索引，`CountUsersByPhone` 不持锁；两个用户并发改绑同一号码可双双成功，之后验证码登录会路由到 `ORDER BY id ASC LIMIT 1` 的那个账号 | 修复需要**表结构变更**（给 phone/email 加唯一索引或用独立唯一表）+ 加锁策略，超出本批边界。已入 QUEUE BLOCKED |
| 高-2 | 认证链路零限流；验证码允许 4 位；`captcha` 字段收下但不校验 | 需要接入 `platform/ratelimit` 并确定策略（按 IP / 按 target / 按组合）。发码仍是桩，风险暂未开放。已入 QUEUE |

## 4. 装配要点（协调者补充说明）

- `newAuthManager` 改为返回 `(Manager, Revoker, error)`：刷新令牌服务需要
  与 Manager **共用同一个**吊销存储。两套互不相通的存储会让「登录时吊销的 jti」
  与「刷新时查询的 jti」对不上，表现为「改完密码后刷新令牌仍能换出新 access token」。
- `apiDeps` 新增 `JWT` 与 `Revoker` 两个字段，由 `run()` 注入，
  不在装配层重新读环境变量。
- `testJWTConfig()` 补上 `RefreshTTL`：刷新令牌服务会校验它在 1h..2160h 区间内，
  零值被判为非法配置（有意的 fail-closed）。

## 5. 契约缺口（待裁决）

| 项 | 说明 |
| --- | --- |
| `billing_status` 枚举 | 领域真源输出 `ok/insufficient`，契约枚举是 `active/suspended/observation` |
| `source_type` 有损合成 | 把 `channel_type + sign_type` 压成一个枚举，丢失「个人主体」档 |
| 已闭环返回 422 vs spec 409 | 实现返回 422，spec 声明 409 |

---

## 6. 第 1 道审查的修复

报告：`docs/reviews/review-client-auth-remaining-1.md`，结论 REQUEST_CHANGES（8 项阻断）。

| 编号 | 问题 | 处置 |
| --- | --- | --- |
| **B1** | 水位寿命 = `accessTTL + skew`，而 refresh TTL 7 天；水位过期后 refresh 复活 | **已修**（与第 2 道「严重-2」同一问题）：`Manager.credentialTTL` + `WithCredentialTTL`，`newAuthManager` 传 `RefreshTTL`。回归测试 `TestWaterlineTTLCoversLongerCredentials` |
| **B2** | 登出不吊销 refresh | **已修**（与第 2 道「严重-1」同一问题）：登出额外写主体水位。回归测试 `TestClientLogoutRevokesRefreshTokens` |
| **B3** | 轮换非原子：`SETNX` 第二次静默返回 nil → 并发都认为作废成功 → 同一 refresh 换出两组令牌 | **已修**：`Revoker.Revoke` 与 `RefreshRevoker.RevokeRefresh` 改为返回 `(first bool, err error)`，`Rotate` 检查 `first`。回归测试 `TestRefreshRotationIsAtomic` |
| **B4** | `FOR UPDATE` 锁错对象（锁自己那行，约束不到目标号码）；判重是快照读 | **未修**：需表结构变更（唯一索引/独立唯一表）+ 加锁策略，超出批次边界。已入 QUEUE BLOCKED |
| **B5** | 支付宝收款账号改绑无二次验证（资金打款目标） | **已修**：契约新增 `AlipayAccountUpdate`（`account` + `code` 必填，`current_password` 可选），handler 强制校验口令。**先验证因子再校验账号格式**——反过来会泄露「session 已通过口令校验」 |
| **B6** | 注册 1062 的 cause 把完整账号写进日志 | **已修**：不再 `%w: %v` 拼接驱动错误，直接返回哨兵 `ErrAccountTaken`。MySQL 1062 原文含 `Duplicate entry '13800005678'`，会被 `WriteProblem` 落到 WARN 日志 |
| **B7** | 验证码校验无限流；额度按挑战行而非 target，可被重发重置；允许 4 位码 | **未修**：需接入 `platform/ratelimit` 并确定策略；发码仍是桩所以风险未开放。已入 QUEUE |
| **B8** | 安全审计未接线 | **部分修复**：nil 分支补 `user_id`/`detail`；`ActionSecurityPasswordReset` 从死常量变为真实使用（`ResetPassword` 改返回 userID）。**落库能力仍缺**（无通用审计表），已入 QUEUE |

### 审查指出的测试有效性问题（已处理）

| 问题 | 处置 |
| --- | --- |
| `memRevocation.RevokeRefresh` 无状态，测不到作废失败（B3 无覆盖） | 改为模拟 SETNX：同一 jti 第二次返回 `first=false` |
| 无「水位过期后 refresh 复活」测试（B1 无覆盖） | 补 `TestWaterlineTTLCoversLongerCredentials`（不设 `WithCredentialTTL` 时失败） |
| 注册 1062 的 PII 泄露无断言 | 修复后错误链不再含驱动原文（原断言会依赖泄露行为，故未加） |
| `LockUser` 内存 no-op（B4 无覆盖） | B4 未修，测试缺口随之存在 |
| 测试自建 router 不经生产 `mountAPIRoutes` | `TestBuildHandlersWithLazyDB` 与 `probeCovered` 覆盖装配；路由分组归属由 `main_test.go` 的 `TestAPIRoutesAuthAndNotWired` 逐条验证 |

### 审查建议的「一次性修 B1+B2+B3」已执行

三者同属 refresh 生命周期。修后重新验证了 `RevokeAllForSubject` 的全部调用点
（`user.go:357,417`、`admin.go:257`、`http.go:457`）——它们都不依赖水位 TTL 的
具体值，`WithCredentialTTL` 对它们透明（只是让条目活得更久）。

### 最终验证

```text
go build ./...      通过
go vet ./...        通过
go test ./...       全部 ok
spectest            166 条路由 / 331 spec 路径，双向一致
gen:api-types       无漂移
```
