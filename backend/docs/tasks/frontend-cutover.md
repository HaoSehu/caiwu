# 批次 frontend-cutover

**状态**：TODO（前置：后端端口稳定）
**建立**：2026-11-21

## 1. 目标

把三个前端从旧的 `/v2/*` 调用切到 `/api/v1/*`，并删除旧路径。

## 2. 现状盘点（2026-11-21 实测）

会员控制台 `frontend-user-v4-console/src/api/` 里仍有 **114 条** `/v2/*` 调用
（分布在 11 个文件）。

对照 `backend/api/openapi.yaml` 的 327 条路径：

| 类别 | 数量 | 说明 |
| --- | --- | --- |
| ✅ 高置信对应 | 24 | 路径几乎一致，改前缀即可 |
| ⚠ 中置信 | 69 | **命名风格差异**（`login-by-code` vs `login/code`、`reset-password` vs `password/reset`），需逐条核对字段 |
| ❌ 无对应 | 21 | **新契约确实没有**，见下表 |

完整映射表：[docs/architecture/frontend-v2-to-v1-mapping.md](../architecture/frontend-v2-to-v1-mapping.md)

## 3. 21 条契约缺口（必须先补契约或确认下线）

| 旧路径 | 判断 |
| --- | --- |
| `/v2/client/auth/phone/verify-bound-code` | 改绑前的「验证已绑定手机」——新契约无 |
| `/v2/client/auth/email/verify-bound-code` | 同上 |
| `/v2/client/orders/${id}/cancellations` | 取消订单——新契约只有 `admin` 端的取消 |
| `/v2/client/password` | 改密码——新契约是 `PATCH /client/auth/me/password`，**疑似能对应** |
| `/v2/client/recharge` | 充值——新契约有 `clientCreateRecharge`，**待第六批产出** |
| `/v2/client/recharge/${paymentNo}/status` | 充值状态轮询——新契约无独立端点 |
| `/v2/client/recharge/gateways` | 充值渠道列表——新契约无 |
| `/v2/client/referral/account-logs` | 推荐账户流水——新契约只有 `ledger_entries`，**疑似能对应** |
| `/v2/client/referral/direct-referrals` | 直推列表——新契约无 |
| `/v2/client/services/${id}/config` | 服务配置——新契约无 |
| `/v2/client/services/${id}/monitor` | 监控——新契约是 `metrics`，**疑似能对应** |
| `/v2/client/services/${id}/monitor/batch` | 批量监控——新契约无 |
| `/v2/client/services/${id}/name` | 改服务名——新契约是 `PATCH /client/services/{id}`，**疑似能对应** |
| `/v2/client/services/${id}/remark` | 改备注——同上，**疑似能对应** |
| `/v2/client/services/${id}/runtime` | 运行态——新契约是 `connection`/`module_status`，**待确认** |
| `/v2/client/sms/send-options` | 发信选项——新契约无 |
| `/v2/client/sms/signatures/${id}/upstream-syncs` | 签名上游同步——**BLOCKED**（需上游客户端） |
| `/v2/client/tickets/${id}/closures` | 关闭工单——新契约是 `POST /client/tickets/{id}/close`，**疑似能对应** |
| `/v2/client/tickets/service-options` | 关联服务选项——新契约无 |
| `/v2/client/tickets/upload-images` | 上传图片——新契约是 `attachments`，**待确认** |
| `/v2/client/vnc-tokens/${token}` | VNC token 兑换——**BLOCKED**（需上游） |

**其中 8 条「疑似能对应」**，只需改路径 + 核对字段，不需要补契约。
**其余 13 条**要么走 BLOCKED，要么需产品确认下线。

## 4. 执行顺序

1. **先做 24 条高置信**：只改前缀 `/v2/` → `/api/v1/`，跑 e2e 验证
2. **再做 69 条中置信**：逐条核对请求/响应字段（这是主要工作量）
3. **最后处理 21 条缺口**：能对应的改路径，不能的标 `TODO` 或下线

## 5. 硬规则

- **不要**为旧路径保留别名（`CLAUDE.md` 明确禁止）
- 改路径的同时必须核对字段：`openapi.yaml` 是唯一真源，`shared/types/api/openapi.d.ts` 是生成的类型
- 每改一批跑 `npm run typecheck:frontends` + `npm run test:e2e:go --workspace caiwu-user-v4-console`
- 三个前端都要处理：`frontend-user-v4-console`、`frontend-admin-v4`、`frontend-user-v3-www`

## 6. 为什么现在不能直接做

后端仍有 135 个端点未接线（其中 18 个 services 端点是前端高频路径）。
现在切前端会导致大量 503。**建议等后端到 90% 以上再切**。
