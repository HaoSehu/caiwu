// Package vnc 实现 VNC 控制台的**票券兑换**（`clientRedeemVncTicket`）。
//
// # 端点
//
//	GET /api/v1/client/vnc_tickets/{ticket}    兑换 VNC 连接参数
//
// 契约（`api/openapi.yaml` 的 `clientRedeemVncTicket`）：
//
//	200 → VncConnection{relay_url, token, expires_at}
//	404 → 票据不存在
//	410 → 票据已过期或已使用
//
// # 为什么单独一个域，而不是塞进 services
//
// 签发票据（`GET /client/services/{id}/vnc_ticket`）属于 services 域：它要读服务、
// 判归属、判状态、调上游插件取票。**兑换**票据则是另一件事：它只碰自己签发的
// 票券，不读任何业务表，也不调用任何上游。两者的依赖集合没有交集，
// 合在一起会让「兑换」被迫拖入上游插件装配（未接插件的部署就连兑换都起不来）。
//
// # 票据模型（三段时间线）
//
//	t0  发行方（services）调 Issuer.Issue → 票券进存储，TTL = 票券寿命
//	t1  客户端带票券调用本端点 → Store.Take **原子取走**（GETDEL），票券立即失效
//	t2  redeem 生成一次性会话令牌，写入会话存储（TTL = 会话寿命），随响应下发
//
// 三个时间点是**单调递减**的：票券寿命（默认 5 分钟）≫ 会话寿命（默认 60 秒）。
// 票券是「换一次」的凭据，会话令牌是「连一次 relay」的凭据，两者不可混用。
//
// # 一次性语义在哪一层保证
//
// **在存储层**：`Store.Take` 的契约是「取与删是一个原子操作」。Redis 实现用
// `GETDEL`（Redis ≥ 6.2），进程内替身用互斥锁。绝不能实现成 `GET` + `DEL`
// 两步——两个并发兑换会都拿到票券，各签发一份会话令牌。
//
// # 404 与 410 如何区分
//
// 只用一张带 TTL 的键无法区分「从未存在」与「已过期」。发行时同时写一条
// **墓碑**键（TTL 比票券长 10 分钟）：
//
//	票券键命中        → 兑换
//	票券键缺失 + 墓碑 → 410（曾签发，已过期或已兑换）
//	两者都缺失        → 404（从未签发 / 伪造 / 已被清理）
//
// 墓碑不含任何凭据：值是固定的占位字节，键是票券的 SHA-256 摘要。
//
// # 越权
//
// 票据载荷带 `UserID`（签发时从 claims 取）。兑换时**必须**与当前 claims 的
// subject 相等，否则按 404 处理（越权与不存在同形，硬规则）。票据是 256 bit
// 随机值，枚举不可行，因此「取走后再判归属」不构成可利用的消耗攻击面。
//
// # 为什么票据在存储里只以摘要出现
//
// 票券是「知道就能换出控制台会话」的凭据。Redis 键列表可能被只读账号、
// 监控或备份导出；键里出现原文等于把凭据复制到另一处（与
// `adapter.IdentityMFAStore` 的 `sha256` 键、openapi nonce 的既有口径一致）。
//
// # 未接线时的行为（解除条件）
//
// 本包**不**自行读环境变量、也不自建 http.Client。装配层需要：
//
//  1. `redisClient, err := cache.Open(ctx, cfg.Redis)`（已有）；
//  2. `store, err := adapter.NewRedisVNCStore(redisClient)`；
//  3. `redeem, err := vnc.NewRedeemService(vnc.RedeemDeps{Store: store, RelayURL: <wss://…>})`；
//  4. `handler, err := vnc.NewHandler(vnc.HandlerDeps{Redeem: redeem, ClaimsFrom: authz.ClaimsFrom})`；
//  5. `cmd/api/routes.go` 的 apiRoutes 增加
//     `{http.MethodGet, "/client/vnc_tickets/{ticket}", authClient, "vnc", true, ""}`
//     并在会员端分组调用 `handlers.vnc.MountClient(r)`、`probeCovered` 同样调用。
//
// 解除条件（缺任一条，本端点只能保持 404）：
//
//   - **票券供给方**：`GET /client/services/{id}/vnc_ticket`（services 域）目前
//     直接返回**上游**票据，尚未调用本包的 `Issuer`。必须由协调者在 services
//     批次收口时注入 `vnc.TicketIssuer`（跨域经 cmd/adapter 桥接），
//     否则存储里永远没有票据，兑换恒 404。
//   - **中继进程**：仓库里没有 `cmd/vnc-relay`（`config.RoleVNCRelay` 只有角色
//     常量）。`relay_url` 指向的中继需要能按会话令牌校验并转发 WebSocket；
//     在它落地前，返回值里的 `token` 没有消费方。
//   - **relay 公网地址**：`RELAY_URL` 之类的配置项在 `platform/config` 中
//     不存在，必须由装配层作为构造参数显式传入（本包拒绝空值）。
package vnc
