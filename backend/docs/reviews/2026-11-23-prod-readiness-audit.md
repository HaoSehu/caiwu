# 生产就绪审计与修复（2026-11-23）

四路并行审计（config-startup / nil-deps-500 / data-migration / security-prod），
共 44 条发现：**10 blocker / 15 high / 15 medium / 4 low**。

本文记录每条的处置：**已修**（含提交）/ **误报**（附核实依据）/ **未实现**（架构缺口，已诚实标注）。

---

## Blocker（10 条）

| # | 问题 | 处置 |
| --- | --- | --- |
| 1 | **`referral_accounts` 全仓没有任何 INSERT**：`AddReward` / `Unfreeze` 经 `mutate → GetForUpdate`，账户不存在即报错。返利佣金没有入口，提现链路无钱可提。 | **已修** `35ec0235`：补 `EnsureAccount`（`INSERT IGNORE`，靠 `uk_user` 幂等）+ `mutate` 内「不存在 → 同事务开户 → 重读」。顺带修正测试桩用了现金账户的 `ErrAccountNotFound`（错哨兵让缺陷在单测里看不出来）。 |
| 2 | **dirty 状态无恢复路径**：提示「请人工核对后执行 force」，但二进制没有 force 子命令，服务器也没有 migrate CLI。 | **已修** `37ae5dbf`：新增 `etl migrate force --version N --yes`；参数校验先于触碰迁移器；不给 `--version` 默认值。 |
| 3 | **MFA 未回注 `AdminService`**：启用了双因素的管理员登录第一步就 500（按设计不降级为单因子），且无法自行关闭——远程锁死自己。 | **已修** `badfd7f1`：新增 `AdminService.AttachMFA`，在 MFA 服务（依赖 Redis + APP_KEY，构造晚于 AdminService）就绪后补装。 |
| 4 | **API 角色缺 `APP_ENV` 静默取 local**：prod 强校验全跳过，吊销列表退回进程内——多实例下「禁用即下线」失效且无报错。 | **已修** `badfd7f1`：API 角色必须显式声明 `APP_ENV`；非鉴权角色（scheduler / vnc-relay / worker）不受约束。同步写入 `production.md` 必配清单。 |
| 5 | **APP_KEY 缺失导致整个 API 起不来**：services 插件用例对 `plugincall.Client` fail-closed，装配层却传 nil 构造，推翻「APP_KEY 可选」的设计。 | **已修** `badfd7f1`：`pluginClient == nil` 时整块跳过构造，路由落到既有 503 桩。 |
| 6 | **sms `SendTest` 的 `phoneCipher` / `phoneHasher` 无 nil 守卫**：APP_KEY 缺失时直接解引用 panic，被 Recover 兜成 500 + 栈。 | **已修** `badfd7f1`：补成 501 并分别指明「号码无法加密 / 无法计算哈希」。 |
| 7 | **支付回调唯一键缺 `signature_ok`**：一单先收合法通知、再收伪签名通知时，`insertRejected` 撞 1062（该函数无 1062 分支）→ 伪签名可把端点打成 500。 | **已修** `48b28e96`：迁移 `000048` 唯一键扩成 `(payment_id, callback_type, signature_ok)`；适配器加 1062 降级兼容未执行迁移的部署。 |
| 8 | **验证码链路缺写入方**：发码端点未装配 CodeSender，且没有任何代码向 `identity_verification_challenges` 写挑战行——register / login/code / password/reset / codes 实际不可用。 | **已标为未实现** `48b28e96`：`x-implemented: false` + 路由 `wired=false` + 写明解除条件。补全需要网关与发码限流，属独立批次。 |
| 9 | 同 #3（另一分片独立发现） | 同 #3 |
| 10 | 同 #5（另一分片独立发现） | 同 #5 |

---

## High（15 条）

| # | 问题 | 处置 |
| --- | --- | --- |
| 1 | **回调唯一键单一维度**（同 blocker #7 的另一个视角） | 同 blocker #7 |
| 2 | **`sms.sql.go` 与 `sms.sql` 注释漂移**：CI `generate-check` 在 HEAD 上失败。 | **已修** `eba23c3d`：以 sqlc 输出为准重新生成并提交。 |
| 3 | **down 的财务闸门误判**：扫描「全部已应用的 finance 文件」，而 `000001_init_finance` 从第一期就存在 → 任何回滚都被拒，与 `rollback.md` 承诺矛盾。 | **已修** `37ae5dbf`：改为按 `--steps` 算出实际回滚区间（`rollbackFloor` 按版本号而非文件数）。 |
| 4 | **ETL 数据迁移未实现**（`archive` / `reconcile` 只有占位） | **未实现（架构缺口）**：切换前必须补齐，已记录在下方「未完成清单」。 |
| 5 | **`GET /admin/referral_withdrawals` 恒 404**：只装配了三个写动作的仓储，列表用的仓储恒为 nil。 | **已修** `a2183963`：装配 `FinanceReferralWithdrawalRepo` + `NewReferralWithdrawalService`。 |
| 6 | **验证码契约与实现不一致**（同 blocker #8） | 同 blocker #8 |
| 7 | **未配 `MEDIA_BASE_URL` 时媒体 URL 不可用**：URL 退化成站内相对路径，但 Go 侧没有静态文件 handler，nginx 也没有 uploads location。 | **未修（需产品决策）**：二选一——Go 侧加静态 handler，或 nginx `location /uploads/` + 配置 `MEDIA_BASE_URL`。已记录在文档待办。 |
| 8 | **实名审核映射到只读权限**：`approve` / `reject` → `verification.list`（RiskLow），能看列表就能替客户通过审核。 | **已修** `a2183963`：新增 `verification.review`（RiskHigh）并改映射；权限目录测试改为「旧库 80 + 1 项有意新增」并写明理由。 |
| 9 | **认证扩展端点零限流**：refresh（无鉴权即可调用、每次都是猜令牌）、换绑手机/邮箱（口令校验点）。 | **已修** `a2183963`：复用 `base.allowAuth` 的 AuthAttempt 桶口径。 |
| 10 | **支付回调未套限流**：注释一直写着「装配层需要套限流」，从未实现。 | **已修** `a2183963` + `c65981ae`：为 `CallbackHandler` 加 IP + 网关级限流（读报文之前），含「限流先于验签」与「nil 退回兜底」两条用例。 |
| 11 | **sms nil panic**（同 blocker #6） | 同 blocker #6 |
| 12 | **后台任务无执行器**：API 只创建任务，仓库内没有 worker 去 Claim。插件扫描/升级、媒体迁移、日志清理永久 pending。 | **已告警** `c65981ae`：启动时明确告警。worker 属独立能力，见下方「未完成清单」。 |
| 13 | **`TRUSTED_PROXIES` 默认空且文档未提**：`RealIP` 退化为 no-op，审计 IP 全是代理地址、按 IP 限流变成全站共享一个桶。 | **已修** `48b28e96`：prod 未配置时启动告警；`production.md` 与 `nginx.md` 补必配项与 `X-Real-IP` 头。 |
| 14 | **CORS 缺失** | **误报**：部署是同源 nginx 代理（`www.coyjs.cn/api/v1` → `127.0.0.1:8080`），不存在跨域。 |
| 15 | **s3 / 上传相关配置项缺省**（与 #7 同源） | 同 #7 |

---

## Medium / Low（19 条）分类

| 类别 | 条目 | 处置 |
| --- | --- | --- |
| 迁移可追溯性 | 000047 置 NULL 前未归档原值；DDL 非幂等 | **已修** `3a5b0e56`：新增 `identity_contact_dedup_archive` 归档原值；DDL 改 `information_schema` 探测 + 动态 SQL。 |
| 诚实降级类 | 代登录缺 `FRONTEND_URL`、数据库备份执行器未接、静态文件、CA 证书探测、临时目录 | **已是诚实降级**：均返回明确错误或启动期检查，不改。 |
| 内存降级分支 | `redisClient == nil` 时退回进程内限流/闸门 | **已闭环**：prod 由 `newRevoker` 强制连接，该分支不可达（`config.go` + `ApiDeps` 注释写明）。 |
| 校验类 | `RealIP` 头、OTel 采样默认值、dashboard CAST、dev 环境绝对路径 | **低风险**：不影响生产正确性，保留。 |
| 契约完整性 | 支付回调只有整包 payload、限流常量不可配 | 已记录，非阻塞。 |

---

## 未完成清单（架构缺口，非本次可闭）

| 项 | 影响 | 解除条件 |
| --- | --- | --- |
| **ETL 数据迁移**（`cmd/etl` 只有 `migrate`） | 切换时新库为空，历史账、订单、服务全部丢 | 实现「读老库 → TABLE-MAP 映射 → 幂等写入 → 行数/金额校验」 |
| **后台任务 worker** | 插件扫描/升级、媒体迁移、日志清理永久 pending | 新增 worker 进程或 API 内受控 goroutine 去 Claim |
| **验证码链路** | register / login/code / password/reset 不可用 | 装配 CodeSender + 实现 `InsertChallenge` + 发码限流 |
| **媒体文件 URL** | 未配 `MEDIA_BASE_URL` 时上传成功但 URL 不可访问 | Go 侧静态 handler 或 nginx `location /uploads/` |
| **混付 / 充值网关** | `POST /client/recharges`、真实支付链路 501 | 注入 `Precreator` 与 `PaymentGatewayQuerier` |
| **实名回调验签** | 端点 501 | Go 侧实现服务商签名算法，或复用插件运行时 |

---

## 验证状态

- `go build ./...` / `go vet ./...` / `go test -count=1 ./...` 全绿
- `go run ./cmd/spectest`：运行期路由 398 条与 spec 331 个路径一致
- `node .github/scripts/check-generated.mjs`：生成物一致
