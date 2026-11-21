# 批次 open-api-auth

**状态**：TODO
**建立**：2026-11-21

## 1. 目标

实现开放 API（`/api/v1/open/*`）的 **API 密钥 HMAC 鉴权**中间件。这是 23 个 open 端点的共同前置。

## 2. 背景：为什么不是 JWT

开放 API 面向第三方集成商，它们没有用户会话，用的是：
- `Authorization: Bearer <api_id>:<signature>` 或
- 签名头（`X-Api-Key` + `X-Timestamp` + `X-Nonce` + `X-Signature`）

具体格式需对照 spec 的 `securitySchemes` 与旧实现确认。

## 3. 范围（白名单）

允许新建：

- `backend/internal/platform/apauth/middleware.go`
- `backend/internal/platform/apauth/middleware_test.go`
- `backend/internal/platform/apauth/signature.go`（HMAC 计算与校验）
- `backend/internal/platform/apauth/signature_test.go`
- `backend/cmd/adapter/apikey_auth.go`（密钥查询与用量更新）

允许修改：`backend/cmd/api/routes.go`（仅新增 open 分组的中间件装配）。

禁止：`internal/gen/**`、`db/gen/**`、其它域。

## 4. 关键设计

| 项 | 决定 | 理由 |
| --- | --- | --- |
| 签名算法 | HMAC-SHA256 | 行业标准，旧实现同款（需确认） |
| 时间窗 | ±5 分钟 | 防重放，同时容忍时钟漂移 |
| nonce | 必填，去重 | 同 (key, nonce) 在时间窗内只能用一次 |
| 限速 | 按密钥的 `rate_limit_per_minute` | 表里已有该列 |
| IP 白名单 | `allowed_ips` 非空时校验 | 表里已有该列 |
| 密钥状态 | `disabled_at` / `expires_at` 任一命中即拒 | |

## 5. 与现有 JWT 的关系

open 分组**不套** `requireAuth`（那是 JWT）。它套 `apauth.RequireAPIKey(...)`。
两者互不替代：管理端/会员端是 JWT，开放 API 是 HMAC。

## 6. 安全要求

- **时间戳必须在时间窗内**，否则拒绝（防重放）
- **nonce 必须去重**：用 Redis 存 `caiwu:openapi:nonce:{keyID}:{nonce}`，TTL = 时间窗 ×2
- **签名比较必须恒定时间**（`hmac.Equal`），防时序攻击
- **错误响应不区分**「密钥不存在」与「签名错误」，统一 401（不泄露密钥有效性）
- **请求体参与签名**：开放 API 的写操作必须对 body 摘要签名

## 7. 验收

- [ ] 合法签名通过
- [ ] 时间戳越界拒绝
- [ ] nonce 重复拒绝
- [ ] 签名错误拒绝（且与密钥不存在同响应）
- [ ] 禁用/过期密钥拒绝
- [ ] IP 白名单生效
- [ ] 限速生效
- [ ] 恒定时间比较（代码审查确认）
- [ ] 四类 + 安全测试齐备

## 8. 风险

- **nonce 存储依赖 Redis**：Redis 不可用时必须 fail-closed（拒绝），不能放行
- **时钟偏差**：5 分钟窗口对 NTP 不准的集成商可能过严，需可配置
- **密钥缓存的陈旧性**：若缓存密钥，禁用后需等 TTL 才生效——必须要么不缓存，要么有主动失效
