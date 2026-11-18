# P2-JWT-001 第二道审查（红队）· 第 10 轮

- **审查方式**：`claude -p` 冷启动独立子会话（红队视角，无历史上下文）
- **时间**：2026-11-17 12:20–12:35
- **命令**：
  ```
  CLAUDE_CODE_GIT_BASH_PATH="D:\Program Files\Git\bin\bash.exe" \
  claude -p "<红队 brief>" --add-dir E:\caiwu --output-format json
  ```
- **原始输出**：`.tmp/reviews/jwt-2nd.md`

## 结论：**FAIL**（发现 1 条 BLOCKER 级攻击路径）

## 发现

### BLOCKER — 掉队实例可使「禁用用户」变成静默 no-op

**位置**：`authz.go:263-286`（水位线值计算）+ `revoke.go:344`（Memory 实现）

**攻击序列**（审查员给出，已核实成立）：

1. 实例 D 时钟落后 δ ≥ accessTTL（如 VM 暂停 / NTP 失败 20 分钟）
2. 受害者令牌于 11:58 签发（`iat=11:58`，`exp=12:13`，仍有效）
3. 真实时间 12:00 管理员禁用该账号，请求落在 D 上
4. D 用**自己的时钟**算 `before = 11:40`，写入水位线 `11:40+1`
5. 受害者令牌 `iat=11:58 > 11:41` → **不被吊销，继续可用**

**根因**：`expireAt`（条目寿命）已经在存储侧用 `MinWaterlineTTL` 兜住，
但水位线**值本身**（`before`）仍完全来自调用方时钟，没有下限。

代码注释里其实已经识别过这个问题的一半（"出生即死"），但只修了寿命、没修值。

## 修复

**方案**：在存储侧给水位线**值**加下限 `serverNow - maxWaterlineSkew`（5 分钟）。

| 层 | 实现 |
| --- | --- |
| Redis（Lua） | `cache.go` 的 `setMaxIntScriptSrc` 增加 `ARGV[4]`（maxSkew 秒），`if want < serverNow - maxSkew then want = floorVal` |
| Memory | `authz/revoke.go` 的 `RevokeSubject` 用自身 clock 做同样的下限 |
| 常量 | 两包各自定义 `maxWaterlineSkew = 5 * time.Minute`（不能互相 import） |

**方向性说明**：偏严安全（多吊销几秒内令牌，用户重新登录即可），偏松危险（禁用无效）。
因此下限是「抬高」而非「压低」。

## 验证

**回归测试**：`TestLaggingInstanceWaterlineValueFloor`
- 存储侧时钟 = 12:00，调用侧落后 20 分钟
- 断言：写入的水位线值 ≥ `serverNow - 5m`
- 端到端：`serverNow-10m` 签发的令牌必须被判为已吊销

**变异验证**：把下限判断改为恒假 → 测试变红，错误信息精确指出
「水位线值 = 1794915601（落后 20 分钟被原样写入），期望 >= 1794916500」✓

## 审查方法说明

单文件 + 单一攻击问题（"能否让禁用静默失效"），3 次调用。
`authz.go` 那次返回 `NO_RESULT`（超时），但 `revoke.go` 的审查员主动跨文件
读了 `authz.go:263` 并给出完整攻击链——覆盖面等价。

## 能力边界

- 仍未在真实 Redis 上验证 Lua 的 `TIME` 行为（ADR-011）
- 未验证真实 NTP 失步场景（需可控时钟环境）
