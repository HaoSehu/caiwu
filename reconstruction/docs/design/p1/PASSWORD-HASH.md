---
status: draft-for-review
updated: 2026-11-17
owner: 独立设计者（工作流子会话）
phase: P1
task: P1-PASSWORD-HASH（红队 N-5；对应 DOMAIN-MODEL R-28、MIGRATION-MAP §5）
---

# 口令哈希迁移：三层方案（bcrypt / ZJMF `###`md5 / 惰性收敛）

> 本文只出**设计**，不含实现。所有 `文件:行` 来自对 `E:/caiwu/backend/` 的只读 grep/read
> （2026-11-17；`composer.lock` 锁定 `laravel/framework v12.70.1`，本机 PHP 8.3.8）。
> 旧库列定义见 `backend/database/schema/mysql-schema.sql:2834`：
> `` `password` varchar(255) NOT NULL COMMENT '登录密码哈希（框架 hashed 转换）' ``。
>
> 本设计的所有口令向量均在**两个运行时**上实测（PHP 8.3.8 与 Go 1.26.5 + `golang.org/x/crypto v0.58.0`），
> 复现命令见 §10.3。凡未实测的推断，正文标注「推断」并给出待复核动作。

---

## 0. 结论先行

「三层」指**三种存储形态 × 三个动作层**。三者缺一即上线阻塞：

| 层 | 职责 | 旧系统对应物 | 新系统要求 |
| --- | --- | --- | --- |
| **L1 bcrypt 校验层** | 校验 `$2y$`/`$2a$`/`$2b$` 哈希 | `Hash::check`（`AuthService.php:1107`） | 自实现格式闸门 + `x/crypto/bcrypt`；**必须**只认三种真实前缀 |
| **L2 legacy 校验层** | 校验 ZJMF `###`+32 位 md5 | `ZjmfLegacyPasswordVerifier`（插件内） | 提升为 identity 域**一等能力**，不得依赖插件启用状态 |
| **L3 收敛层** | 登录/确认成功后惰性重哈希 | `&$needsPasswordRehash` → `Hash::make`（`:1169-1170`） | CAS 条件更新 + **只写 `$2y$`** + 成本不下调 + 绝不阻塞登录 |

### 0.1 五条不可协商的裁决（审查重点）

| # | 裁决 | 依据 |
| --- | --- | --- |
| **D-1** | 新系统生成的口令哈希**一律 `$2y$` 前缀**，严禁落 `$2a$`（Go 默认输出） | 旧 Laravel `BcryptHasher::check` 在 `verify=true` 时对 `$2a$` **抛 RuntimeException**（§1.3 F-3），落 `$2a$` 等于断掉回滚路 |
| **D-2** | 格式识别**只看内容，不看 `password_algo` 列** | ETL 可能贴错标；列只用于普查/告警，任何鉴权判定不得依赖它 |
| **D-3** | 未知/畸形/超成本哈希 → **401 + 告警**，禁止 500、禁止回落到其它算法 | 旧系统此处会 `Hash::check` 抛异常（§1.3 F-3），是现存的 500 面 |
| **D-4** | 惰性重哈希用 **CAS**（`WHERE password_hash = 旧值`），失败不影响登录 | 旧系统无条件 `update`，与并发改密存在覆盖竞态（§1.3 F-5） |
| **D-5** | legacy 校验**必须**在插件未安装/未启用时也可用 | 现状该能力由 `zjmf_finance` 插件注册（§1.3 F-1），插件一关这批用户全部登不上 |

### 0.2 一句话风险陈述

`users.password` 里同时存在**两种互不兼容**的形态：Laravel `hashed` cast 产出的 bcrypt，
以及 ZJMF 迁移遗留的 `###`+md5。**只实现 bcrypt 的那一批用户（L2 缺失）会全部无法登录、无法改密、
无法做提现改绑二次确认**；反过来，**只实现 md5 而不做 L3 收敛**，则这批弱哈希永久留存，
且一旦改密就永久丢失旧语义。二者都是「上不了线」级别。

---

## 1. 取证

### 1.1 旧链路全图（口令从写入到校验到收敛）

```
写入（四条，全部经 Eloquent hashed cast → Hash::make → bcrypt $2y）
  register        AuthService.php:238-246      User::create(['password' => 明文])
  自助改密        AuthService.php:655-657      $lockedUser->update(['password' => 新明文])
  验证码重置      AuthService.php:423-429      $user->update(['password' => 新明文])
  管理端增改密    AdminStaffService.php:199-211（重置）、:213-226（改自己）

校验（两条入口，必须同源）
  密码登录        AuthService.php:88-99        verifyPassword(…, &$needsPasswordRehash)
  敏感操作确认    ClientLoginFlowService.php:80-96 → AuthService::verifyClientPassword
                                              → verifyPassword（:1100-1108）
  管理端登录      AuthService.php:704-708      Hash::check（无 legacy，管理员无 md5 存量）
  管理端改密/解绑 AdminStaffService.php:213-217 / AdminMfaService.php:129-136  Hash::check

聚合 legacy 链
  AppServiceProvider.php:53-56   LegacyPasswordVerifier = tagged('auth.legacy_password_verifiers')
  LegacyPasswordVerifier.php:18-28  依次调用，首个非 null 结果胜出
  ZjmfFinanceServiceProvider.php:38,47  唯一注册方（插件内）

收敛（惰性 rehash）
  AuthService.php:88      $needsPasswordRehash = false
  AuthService.php:90      校验成功时出参置 true
  AuthService.php:117     passwordToRehash: $needsPasswordRehash ? $password : null
  AuthService.php:1132-1145  app()->terminating（响应后执行）
  AuthService.php:1161-1183  persistClientLoginState → Hash::make → 无条件 update
```

### 1.2 关键码片段（逐字摘录）

**A. 聚合校验入口（`AuthService.php:1100-1108`）**

```php
private function verifyPassword(string $plaintext, string $stored, bool &$needsPasswordRehash = false): bool
{
    $legacyMatched = $this->legacyPasswordVerifier->verify($plaintext, $stored, $needsPasswordRehash);
    if ($legacyMatched !== null) {
        return $legacyMatched;
    }

    return Hash::check($plaintext, $stored);
}
```

**B. ZJMF legacy 校验器（`plugins/servers/zjmf_finance/lib/ZjmfLegacyPasswordVerifier.php:11-31`）**

```php
public function verify(string $plaintext, string $stored, bool &$needsPasswordRehash = false): ?bool
{
    if (! $this->isZjmfMd5Hash($stored)) {
        return null;                       // 不适用 → 交给链上其它校验器
    }
    if (! hash_equals(substr($stored, 3), md5($plaintext))) {
        return false;                      // 适用但错 → 直接判负，不回落 bcrypt
    }
    $needsPasswordRehash = true;
    return true;
}

private function isZjmfMd5Hash(string $stored): bool
{
    return str_starts_with($stored, '###')
        && strlen($stored) === 35
        && preg_match('/^###[a-f0-9]{32}$/i', $stored) === 1;
}
```

**C. 敏感操作二次确认（`ClientLoginFlowService.php:80-96`）**

```php
// 密码二次确认统一走 AuthService::verifyClientPassword（D5A-01）：
// 旧哈希（ZJMF ###md5）用户必须经 LegacyPasswordVerifier 校验，否则登录可用但改绑必失败。
if (! $this->authService->verifyClientPassword($password, (string) $user->password)) {
    $this->loginRiskControlService->recordFailedAttempt($account, $ip);
    throw new BusinessException('登录密码错误', 42200, 422);
}
```

**D. 惰性重哈希（`AuthService.php:1169-1175`）**

```php
if ($passwordToRehash !== null && $passwordToRehash !== '') {
    $payload['password'] = Hash::make($passwordToRehash);
}

User::query()
    ->whereKey($userId)
    ->update($payload);          // ← 无条件写：没有 CAS
```

**E. 模型 cast（`User.php:64`、`AdminUser.php:38`）**

```php
'password' => 'hashed',
```

`hashed` cast 的语义（`vendor/.../Concerns/HasAttributes.php:1110-1113, 1471-1486`）：
`Hash::isHashed($value)` 为真则原样保留并 `verifyConfiguration`，否则 `Hash::make`。
**注意**：`HashManager::isHashed` 实现是 `info($value)['algo'] !== null`（`HashManager.php:97-100`），
而 PHP 的 `password_get_info` 对 `$2a$` 返回 `algo = null`（实测，§10.3 V-9）——
所以 `$2a$` 值一旦经模型 setter 会被**二次哈希**，这是 D-1 的另一条理由。

### 1.3 取证中发现的六个缺口（不在原 R-28 描述里，但都会导致事故）

| # | 缺口 | 证据 | 后果 |
| --- | --- | --- | --- |
| **F-1** | legacy 校验能力被绑在**插件启用**上 | `PluginProviderRegistry.php:29-46`：仅当 `integration_plugins` 有 `status=ENABLED` 且 `provider_class<>''` 的行，才 `activate()` 该 provider；`ZjmfFinanceServiceProvider.php:47` 才是 `tag('auth.legacy_password_verifiers')` 的唯一来源。测试也明说这点：`ClientLegacyPasswordChangeTest.php:33-36` 用替身注册，因为「插件 provider 依赖 integration_plugins 表的启用记录」 | 插件停用/未安装/清单损坏 → 这批用户**登录、改密、改绑一起失效**，且失败形态是「密码错误」而非显式报错 |
| **F-2** | 登录入口有最小长度 6 的校验，先于任何口令比对 | `Http/Requests/Client/V2/Auth/LoginRequest.php:29`：`'password' => 'required|string|min:6'`；`api/openapi.yaml:179` 同样 `minLength: 6` | **若**存量中存在 <6 字节的旧口令，即使 L2 正确也永远登不上（md5 无法反推长度，只能靠普查时的「从未成功登录」人群发现）。**前提未证实**：仓库内没有 ZJMF 侧的口令长度策略证据，需在 §7.4 的普查里加一项「存量 `###`md5 用户中长期零成功登录」统计来验证或排除
| **F-3** | 未知格式哈希会**抛异常**而非判负 | framework `BcryptHasher.php:82-90`：`verify=true` 且 `isUsingCorrectAlgorithm` 为假时 `throw new RuntimeException('This password does not use the Bcrypt algorithm.')`。`verify` 的取值链：`backend/config/` 无 `hashing.php`（26 个配置文件已逐个确认）→ 框架基配置合并（`LoadConfiguration.php:81-88`、`Application.php:202` 默认合并）→ `vendor/laravel/framework/config/hashing.php:33` 为 `env('HASH_VERIFY', true)`，`.env`/`.env.example` 均无 `HASH_VERIFY` → **true**（推断链完整，落地前用 §10.3 V-10 复核） | 任何 `$2a$`/argon2id/畸形行 → 该用户每次登录 **500**，且日志无结构化线索 |
| **F-4** | 时序防护哈希的成本与实际哈希**不一致** | `AuthService.php:45` 的 `PASSWORD_TIMING_GUARD_HASH` 实测 `cost=10`（§10.3 V-7），而框架默认 `rounds=12`（`config/hashing.php:32`，`.env` 无 `BCRYPT_ROUNDS`）；实测 cost10 ≈ 50ms、cost12 ≈ 200ms（§10.3 V-6） | 「用户不存在」比「用户存在」**快 4 倍**，时序防护形同虚设，可枚举账号 |
| **F-5** | 惰性重哈希**无条件覆盖** | `AuthService.php:1169-1175` 只按主键 update | 并发窗口：登录成功（明文 A）→ 响应已发出 → 用户立刻在另一设备改密为 B → terminating 回调把 A 的哈希写回 → **B 失效，A 复活** |
| **F-6** | 只有「密码登录」会收敛，其余成功验密路径都不收敛 | `AuthService.php:117` 仅 `clientLogin` 传 `passwordToRehash`；`clientLoginByCode`（`:150-174`）无口令可比；`verifyClientPassword`（`:1115-1118`）没有出参。另：框架自带的「登录时自动 rehash」走 `SessionGuard::attempt`（`AuthManager.php:128`、`SessionGuard.php:286, 440`），本项目登录自管（`Hash::check` + 手工 rehash），**该机制从不触发** | 只用验证码登录、或只用「改绑支付宝」确认的用户，md5 哈希永久留存 |

**F-2/F-3 的量级判断**：F-2 只影响「存量里有 <6 字节口令」的那部分；F-3 只在存量出现非 bcrypt 非 md5 的行时触发。
两者都必须在新系统**结构性地不可能发生**，而不是靠数据恰好干净。

### 1.4 新系统既有资产（复用，不重复造）

| 资产 | 位置 | 与本设计的关系 |
| --- | --- | --- |
| `password_hash` / `password_algo` 列 | `docs/SCHEMA-DESIGN.md:467-498` | 已建模；本设计补语义与新增列（§7） |
| 身份错误码 | `internal/platform/errs/errs.go:71-75` | 复用 `IDN_UNAUTHENTICATED`（401）；建议新增 `IDN_PASSWORD_INCORRECT`（409，§9 U-4） |
| 全会话吊销 | `internal/platform/authz/authz.go:222-255` | 改密后调用 `RevokeAllSessions`（`docs/ASSUMPTIONS.md` A-11） |
| 审计 | `internal/platform/audit/audit.go:24-57` | 改密写 `security.password.update` |
| 指标规范 | `internal/platform/obs/obs.go:1-100` | `caiwu_` 前缀、低基数标签、`_total` 结尾 |
| 迁移编号现状 | `db/migrations/000001/000002` | **不得**复用 000003（`docs/design/p1/BILLING-LIFECYCLE.md:748-759` 已占用） |

---

## 2. 三种格式识别规则

### 2.1 判定表

| 格式 | 判定（严格、按序、互斥） | 长度 | 可接受性 | 产生方 |
| --- | --- | --- | --- | --- |
| **F1 bcrypt** | `^\$2[aby]\$(0[4-9]\|[12][0-9]\|3[01])\$[./A-Za-z0-9]{53}$` | 60 字节 | 校验；成本 > `MaxCost`(14) 视为不可用 | PHP `password_hash`（`$2y`）/ Go x-crypto（`$2a`）/ OpenBSD & Swift（`$2b`） |
| **F2 ZJMF md5** | `^###[0-9a-fA-F]{32}$` | 35 字节 | 校验；比对时两侧小写化 | ZJMF 迁移遗留 |
| **F3 unknown** | 其余一切（含空串、`$2x$`、`$2Y$`、`$2$`、argon2id、明文、尾部带垃圾） | — | **一律拒绝**，401 + 告警 | 数据损坏 / 历史异常 |

### 2.2 为什么必须自建闸门而不是直接把字符串丢给 `bcrypt.CompareHashAndPassword`

Go 的 `x/crypto/bcrypt` 解析版本号极宽松（`bcrypt.go:265-277`）：只校验首字节 `$`、
主版本 `<= '2'`，**minor 位任意字符都接受**。实测它对 `$2x$`、`$2Y$`、`$2Z$`、甚至只有 59 字节的
`$2$cost$…` 都能匹配成功（§10.3 V-9）。若直接调用：

* 会接受 PHP 明确拒绝的 `$2Y$`；
* 会把「本应判为不可用」的畸形行当成正常哈希，掩盖数据损坏；
* 无法在比对前施加**成本上限**（见 §2.4）。

所以顺序固定为：**先正则定格式 → 再按格式校验 → 不认识就拒绝**，永不「猜」。

### 2.3 为什么只认 `2a/2b/2y`，不认 `2x`

`$2x$` 是 PHP 5.3.7 之前 sign-extension bug 的产物，与 `$2a$` **在含非 ASCII 字节时结果不同**。
本仓存量由 PHP 8.x 产出（`$2y`），新系统产出（`$2y`，D-1），没有任何合法来源会产生 `$2x$`。
把它判为 F3 是**收紧**而非放宽：旧系统里这类行要么走 `Hash::check` 抛 500（F-3），要么根本不存在。
实测说明：PHP 8.3 的 `password_verify` 仍会接受 `$2x$`（V-9），Go 也接受——**两边都太宽**，必须以我方闸门为准。

### 2.4 成本语义与上限（DoS 面）

* 目标成本 `TargetCost = 12`（对齐旧框架默认，实测 ≈200ms；V-6）。
* 可接受上限 `MaxCost = 14`（≈800ms）。**成本 ≥15 的哈希直接判为不可用**：bcrypt 成本每 +1 计算量翻倍，
  一行 `$2y$31$…` 足以让单次登录尝试消耗天量 CPU——这是「数据损坏 → 登录接口被拖垮」的放大器，
  必须先于任何 `bcrypt.*` 调用拦住（正则已把成本限制在 04..31，`MaxCost` 是第二道闸）。
* 成本 > `TargetCost` 但 ≤ `MaxCost`：正常校验，**不下调**（避免为了统一而降低安全强度）。
* 成本 < `TargetCost`：正常校验，标记 `NeedRehash`。

### 2.5 `password_algo` 列的定位（D-2）

| 用途 | 允许 | 说明 |
| --- | --- | --- |
| ETL 普查 / 迁移报告 / 残留告警 | 是 | `legacy_zjmf_md5` 剩余行数必须持续可观测 |
| 运营侧筛选（「还没换哈希的用户」） | 是 | 只读查询 |
| **鉴权判定** | **禁止** | 贴错标就会锁死用户；检测永远以内容为准 |
| 写入时机 | rehash 成功时同事务更新 | 标签只是「上次写入时我们知道的事实」 |

检测结果与列不一致时：以内容为准，写 `password_algo_mismatch` 告警计数（不自动改列，避免掩盖 ETL bug）。

---

## 3. 校验顺序（唯一入口 `password.Verify`）

### 3.1 步骤

```
输入：plaintext（原始字节）、stored（DB 原值）、params{TargetCost, MaxCost}
输出：Verdict{OK, Algo, NeedRehash, Cost, Reason}；error 仅表示「存储值不可用」

S0 入参护栏
   - len(plaintext) == 0            → OK=false, Reason=empty_input（不查库、不做哈希）
   - len(plaintext) > 1024          → OK=false, Reason=too_long（先于任何哈希，防 CPU 滥用）
   - len(stored) == 0               → OK=false, Reason=no_stored_hash（+ 告警）

S1 格式识别（纯函数 Detect，可单测）
   - F1 命中 → 读 cost；cost > MaxCost → OK=false, Algo=Unknown, Reason=cost_above_cap（+ 告警）
   - F2 命中 → cost = 0
   - 否则    → OK=false, Algo=Unknown, Reason=format_unrecognized（+ 告警）
   注：F1/F2 前缀不相交（`$2` vs `###`），顺序对安全性无影响；固定 F1→F2 只为可复现。

S2 校验（各格式独立，绝不跨格式回落）
   - F1：bcrypt.CompareHashAndPassword([]byte(stored), plaintext)
         == nil → OK=true；否则 OK=false, Reason=bad_password
         （Go 与 PHP 在 72 字节处一致截断，见 §3.3；Go 比 PHP 更严的 NUL 语义见 §3.4）
   - F2：want = hex(md5(plaintext))            // 原始字节，不做 Unicode 归一化、不 trim
         got  = lower(stored[3:])             // 大小写不敏感（比旧实现宽，见 §5 M-6）
         subtle.ConstantTimeCompare([]byte(lower(want)), []byte(got)) == 1
         → OK=true；否则 OK=false, Reason=bad_password

S3 时序均一（对「失败」路径补齐成本）
   - 若本次未执行 bcrypt（即 F2 或 S1 的拒绝分支），执行一次
     bcrypt.CompareHashAndPassword(GuardHash, plaintext) 并丢弃结果
   - GuardHash 必须是 $2y$ + TargetCost 的**固定常量**（§3.5），否则又回到 F-4 的老问题

S4 口令正确后的业务判定（在 identity 域用例内，不在密码模块内）
   - 用户 status = 1？否则 IDN_ACCOUNT_DISABLED（403）
   - 该用户是否 disabled/deleted → 同前

S5 收敛决策（不改 OK，只产出建议）
   - Algo=F2                                  → NeedRehash=true（除非 §4.3 B-2 的 >72 字节分支）
   - Algo=F1 且 (cost < TargetCost)           → NeedRehash=true
   - Algo=F1 且 (prefix ∈ {2a,2b})            → NeedRehash=true（归一为 $2y，D-1）
   - Algo=F1 且 cost ≥ TargetCost 且 $2y      → NeedRehash=false
   - Algo=Unknown                             → 永不 rehash（没有明文可用之前也无法修）
```

### 3.2 失败语义（对外 / 对内分离）

| 场景 | 对外 | 对内（日志/指标，**不得进响应**） |
| --- | --- | --- |
| 用户不存在 | 401 `IDN_UNAUTHENTICATED`「账号或密码错误」 | `reason=user_not_found` |
| 口令错 | 同上（**与上一条完全同形同码**） | `reason=bad_password` |
| 存储值不可用（F3/超成本） | 同上 | `reason=format_unrecognized｜cost_above_cap` + 告警 |
| 账号禁用 | 403 `IDN_ACCOUNT_DISABLED` | — |
| 改密时当前口令错 | 409 `IDN_PASSWORD_INCORRECT`（OpenAPI `:305-312` 已声明 409） | `reason=bad_password` |

**禁止**：任何情况下把 `Reason`、成本、算法名、格式名放进响应或 problem+json 的 `detail`。
**禁止**：未知格式返回 500（F-3 的回归护栏）。

### 3.3 72 字节截断（必须与旧实现一致）

bcrypt 只使用口令前 72 字节；PHP 在 `password_hash` 与 `password_verify` 两侧都静默截断。
实测确认 Go 侧行为一致（§10.3 V-3）：

| 场景 | PHP 8.3 | Go x/crypto | 结论 |
| --- | --- | --- | --- |
| 72 字节口令 vs 其哈希 | true | true | 一致 |
| 75 字节口令（前 72 相同） | true | true | 一致（两侧都截断） |
| 73 字节（第 72 字节不同） | false | false | 一致 |
| `GenerateFromPassword(75B)` | 静默截断并成功 | **返回 `ErrPasswordTooLong`** | **不一致，必须由我方截断后再调用** |

因此**写入侧**（改密/重置/rehash）必须先 `plaintext[:72]` 再 `GenerateFromPassword`，
否则 >72 字节的新口令会直接报错，用户既改不了密也登不上（旧系统是能改的）。
该截断要打 `caiwu_password_truncated_total` 指标（仅计数，不记录任何口令片段）。

### 3.4 NUL 字节：Go 更严，方向安全

PHP 8.3 的 `password_verify("abc\x00def", hash("abc"))` 返回 **true**（把 NUL 当终止符），
Go 返回 **false**（按原始字节比对）。同时 PHP 8.3 的 `password_hash` **拒绝**含 NUL 的口令
（`Bcrypt password must not contain null character`），所以**存量中不存在来自 PHP 的 NUL 口令哈希**。

推论：Go 的严格语义只会拒绝「`abc\0任意后缀` 冒充 `abc`」这种畸形输入，不会误伤任何合法用户。
**设计裁决**：接受 Go 语义，并在 §6 加一条回归用例固定它；若未来需要与旧系统行为逐位一致（例如灰度期双跑比对），
由灰度层负责，不修改口令模块。

### 3.5 GuardHash（时序均一常量）

```
$2y$12$fqS08uA3.Vjb9WQ8H8ZOu.UQC8ibI6juTD.NbfY2ZixmUAvsxLh1G   // 明文 "caiwu-timing-guard-v1"，两运行时均验证通过
```

要求：`$2y$` + `TargetCost`；**不得**使用旧代码里 cost=10 的那个常量（F-4）。
该常量只用于「消耗等量 CPU」，其明文本身无任何授权意义；不得从配置读取（避免部署差异导致时序差）。

### 3.6 CPU 预算与并发

* 单次校验 ≈200ms（cost 12）；F2 路径因 S3 的均一化同样 ≈200ms。
* 登录接口必须先过限流再进密码模块（旧阈值：`LoginRiskControlService.php:13-36`，账号+IP 1 次/900s、IP 8 次/1800s）。
* 新系统在密码模块外加**有界并发信号量**（建议 `PASSWORD_VERIFY_CONCURRENCY`，默认 `2×GOMAXPROCS`），
  超出排队或直接 429（`PLT_RATE_LIMITED`）。理由：bcrypt 是同步 CPU 密集，几十个并发登录即可打满小机型。
* 禁止在同一个请求内对同一口令做多次 bcrypt（旧系统在 `clientLogin` 的「检查不存在用户」分支已经做到只算一次）。

---

## 4. 惰性 rehash（L3 收敛层）

### 4.1 触发点（穷举，含旧系统漏掉的）

| # | 触发点 | 旧系统 | 新系统 | 说明 |
| --- | --- | --- | --- | --- |
| T1 | **密码登录成功** | 有（`:117` → terminating） | 有 | 主力收敛路径；异步、失败不影响登录 |
| T2 | **敏感操作口令二次确认成功**（改密原密码、提现账户改绑） | **无**（F-6） | **有** | 补齐；否则只走改绑的用户永远停在 md5 |
| T3 | **改密/重置/管理端重置**（写入新口令） | 天然收敛（cast） | 天然收敛 | 不是「rehash」，是把 `NeedRehash` 直接消灭 |
| T4 | 验证码登录成功 | 无（无口令可比） | 无 | 结构上不可能；靠 T1/T2 覆盖，残留可观测 |
| T5 | token 刷新 / 登出 / 资料修改 | 无 | 无 | 无口令参与，禁止在此调哈希 |

### 4.2 执行顺序与失败姿态

```
1. 校验成功（S2 OK=true）→ 签发令牌 / 继续业务（**先**把响应做完）
2. 决策 NeedRehash（S5）
3. 若 NeedRehash：
   a. newHash = $2y$ 前缀的 bcrypt(plaintext[:72], TargetCost)
   b. CAS 写回（见 4.4）
   c. 失败只记 warning + 指标，**绝不**让登录/改密回滚
4. 改密类路径（T3）：口令写入必须与「全会话吊销 + 审计」在同一事务边界内
```

关键顺序约束：**rehash 永远在业务成功之后**。旧系统用 `app()->terminating` 实现这点
（`AuthService.php:1132-1145`），新系统等价做法是：handler 返回后再落库（或在用例末尾 best-effort），
不得把重哈希放进登录事务——一旦 bcrypt 阻塞 200ms 会拉长行锁持有时间，且失败会连累登录。

### 4.3 三个必须显式处理的边界

**B-1 只写 `$2y$`（D-1）**

`x/crypto/bcrypt` 只会输出 `$2a$`。写入前把第 3 个字节改成 `y`（`$2a$` → `$2y$`），
**不重新计算哈希**：两者算法字节完全相同，仅前缀标记不同（实测互验通过，V-4）。
若忘做这一步，回滚到旧 Laravel 后，凡是切流后登录过的用户都会在 `Hash::check` 处**抛异常**（F-3）。

**B-2 明文 > 72 字节的 legacy 用户：不 rehash**

legacy 层用完整字节算 md5；bcrypt 只能用前 72 字节。若把这类用户 rehash，之后「前 72 字节相同、尾部不同」
的口令也能登录，等于静默削弱该用户口令。
裁决：`Algo=F2 && len(plaintext) > 72` → `NeedRehash=false`，保留 md5 并计数告警。
这批用户在下一次主动改密（T3）时自然收敛，且改密后按 §3.3 截断规则生效（用户已主动设新口令，可接受）。

**B-3 未知格式：不 rehash**

`Algo=Unknown` 时没有任何可信明文—哈希对应关系（口令根本验不过），不写库；由运营按 §7.5 处置。

### 4.4 CAS 写回（D-4）

```sql
UPDATE identity_users
   SET password_hash      = ?,
       password_algo      = 'bcrypt',
       password_rehashed_at = ?,
       updated_at         = ?
 WHERE id = ?
   AND password_hash  = ?        -- 旧值，来自本次读取
   AND deleted_at IS NULL;
```

* `RowsAffected = 0` → 期间被并发改密/重置/删除：**放弃本次 rehash**（日志 debug + 计数），
  当前登录仍然有效（已签发令牌），不重试、不回滚。
* 这是修复 F-5 的唯一手段；用「读-改-写」在应用层判断会重新引入竞态。
* 不得在同一语句里顺带更新 `last_login_at`（登录状态写入是另一条路径，二者失败互不影响）。

### 4.5 指标与告警

| 指标 | 标签（低基数） | 用途 |
| --- | --- | --- |
| `caiwu_password_verify_total` | `algo={bcrypt,legacy_md5,unknown}`, `result={ok,fail,unusable}` | 登录健康度；`unusable` 非零即告警 |
| `caiwu_password_rehash_total` | `from={bcrypt,legacy_md5}`, `result={ok,conflict,fail}` | `conflict` 持续增长说明有并发改密风暴 |
| `caiwu_password_legacy_remaining` | 无（Gauge，由普查任务刷新） | 迁移进度；切流后 N 周内应趋 0（>72 字节与未登录用户除外） |
| `caiwu_password_truncated_total` | 无 | >72 字节口令出现频率，作为 §9 U-2 的决策输入 |
| `caiwu_password_cost_above_cap_total` | 无 | 数据损坏信号 |

日志字段（结构化，禁止记录口令或哈希）：`user_id`、`algo_from`、`cost_from`、`reason`、`request_id`。
**禁止**记录 `stored` 的任何前缀/后缀——`###`+md5 是弱哈希，泄露 32 位十六进制即可离线爆破。

---

## 5. 迁移期兼容矩阵

### 5.1 行类型 × 行为

图例：`旧` = 当前 Laravel；`新` = 本设计 Go；`回滚` = 切回旧系统后是否可用。

| # | 存储值形态（示例见 §6） | 旧行为 | 新行为 | 首次成功动作后 | 回滚可用 |
| --- | --- | --- | --- | --- | --- |
| M-1 | `$2y$12$…`（框架新建） | 登录 OK，不 rehash | 登录 OK，`NeedRehash=false` | 不变 | 是 |
| M-2 | `$2y$10$…`（早期默认成本） | 登录 OK，**不** rehash（项目未启用自动 rehash：`AuthService` 自己管理） | 登录 OK，`NeedRehash=true` → 重写为 `$2y$12$` | `$2y$12$` | 是 |
| M-3 | `$2a$12$…`（外部系统写入） | `Hash::check` **抛异常**（F-3） | 登录 OK（F1 接受），`NeedRehash=true` → `$2y$12$` | `$2y$12$` | 是（已归一） |
| M-4 | `$2b$12$…` | 同上（`password_get_info` 对 `$2b` 返回 unknown，实测 V-9） | 登录 OK，归一为 `$2y$12$` | `$2y$12$` | 是（已归一） |
| M-5 | `###`+32 小写 hex（ZJMF 主流形态） | 插件启用时 OK 并 rehash；插件停用时**失败**（F-1） | 登录 OK（L2 一等能力），rehash → `$2y$12$` | `$2y$12$`，`password_algo=bcrypt` | 是 |
| M-6 | `###`+32 大写 hex | 检测为 ZJMF，但 `hash_equals` 区分大小写 → **永远判负**（实测：`hash_equals('###'.strtoupper(md5), '###'.md5) === false`） | **接受**（两侧小写化，常量时间比较） | 同上 | 是（且旧系统此后认可新哈希） |
| M-7 | `###`+md5，明文 >72 字节 | 登录 OK，rehash 后只保留前 72 字节语义 | 登录 OK，**不 rehash**（B-2），持续走 md5 | 仍为 `###`md5 | 是 |
| M-8 | `###` + 非 32 hex / 长度≠35 | 非 ZJMF → `Hash::check` → **500** | F3 → 401 + 告警 | 不变（需运营处置） | 否（旧系统本就 500） |
| M-9 | `$2x$…` | PHP 可验，Go 宽松可验；但 `$2x` 与 `$2a` 在非 ASCII 下有歧义 | **F3 拒绝**（收紧），401 + 告警 | 不变 | 否（需重置） |
| M-10 | argon2id（`$argon2id$…`） | 默认 bcrypt 驱动 → **500** | F3 → 401 + 告警；走验证码重置 | 重置后 `$2y$12$` | 是（重置后） |
| M-11 | 空串 / NULL | `Hash::check` 返回 false（`AbstractHasher.php:27-31` 对空串短路） | 401，`reason=no_stored_hash` + 告警 | 不变 | 是（同失败） |
| M-12 | 明文（未哈希，历史事故） | `Hash::check` → 500 | 401 + 告警 | 不变 | 否 |
| M-13 | 成本 ≥15 的 bcrypt | 旧系统会真的算（可能几分钟） | 成本上限拦截 → 401 + 告警 | 不变 | 否 |

### 5.2 灰度窗口（新旧并行）约束

* 灰度期间**两个系统都可能写**：旧系统只写 `$2y$12$`，新系统也只写 `$2y$12$`（D-1）→ 双方互认，无「对方写的读不懂」问题。
* 唯一单向操作：新系统把 `###`md5 收敛为 bcrypt。旧系统**能**校验新哈希（`algoName=bcrypt`），故回滚不丢人。
* 反向不成立：若新系统写 `$2a$`，旧系统会 500；若新系统写 argon2id，旧系统在默认驱动下也会 500。
  这两条是 D-1 与「暂不切 argon2id」的硬理由。
* 灰度期禁止在旧系统上执行「批量强制改密」类脚本（会与新系统 rehash 抢同一条 CAS 语义，且旧系统无 CAS）。

### 5.3 口令策略的跨系统差异（需运营知会）

| 项 | 旧 | 新 |
| --- | --- | --- |
| 登录最小长度 | 6（`LoginRequest.php:29`） | 待裁决（§9 U-1） |
| 新口令最小长度 | 8（`UpdatePasswordRequest.php:11`） | 8（OpenAPI `:302`） |
| 上限 | 客户端 128 字符（OpenAPI）；服务端改密无 max | 128 字符（OpenAPI）；写入按 72 **字节**截断（§3.3） |
| 未知格式 | 500 | 401 + 告警 |

---

## 6. 测试用例（`internal/identity/password` 单测 + 契约测试）

### 6.1 固定向量（两运行时均已验证；标记 `P`=PHP、`G`=Go）

> 全部向量的生成方式与复核命令见 §10.3。表中「期望」指新设计的判定结果。

**bcrypt 向量**

| ID | stored | plaintext | P | G | 期望（新） |
| --- | --- | --- | --- | --- | --- |
| V-B1 | `$2y$10$weoC8UMHX1qkhdpkALdY6.NlV93Mdh.VEeUD.aBmh1wfpnOHSikC2` | `secret123` | ok | ok | OK, cost=10, NeedRehash=true |
| V-B2 | `$2y$12$95uWc05ke3grt74kDX/TqeNgnhegYYZdppVgu49VQ3dwpPG.vryEu` | `secret123` | ok | ok | OK, cost=12, NeedRehash=false |
| V-B3 | `$2a$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy` | `secret123` | ok | ok | OK, NeedRehash=true（前缀归一） |
| V-B4 | `$2b$12$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy` | `secret123` | ok | ok | OK, NeedRehash=true |
| V-B5 | `$2y$12$95uWc05…vryEu` | `secret124` | fail | fail | 401, `bad_password` |
| V-B6 | `$2y$04$WFM1OT0Xe4Hrq8NMjQ9gfu6p./TG/nwmz9rrCctpo3BZWY2YZKnMy` | `secret123` | ok | ok | OK, NeedRehash=true |
| V-B7 | `$2y$12$ZmHf.K2TKYPcBV7lCNe8VOM3mFGNPq9eEXI03akyUyJGDlKAo1fbW` | `strings.Repeat("a",71)+"b"`（72B） | ok | ok | OK |
| V-B8 | 同上 | 72B 后追加 `"XYZ"`（75B） | ok | ok | OK（截断语义） |
| V-B9 | 同上 | 71×`a` + `c`（第 72 字节不同） | fail | fail | 401 |
| V-B10 | `$2y$10$o8V/xb6Ede0cJ6AZLZjJ.OzrLMcLzMiqk852UUQFI0ZiBkHA4Jq3K` | `abc\x00def` | **ok** | **fail** | 401（采纳 Go 严格语义，§3.4） |
| V-B11 | `$2x$12$5Mvw…vryEu` | `secret123` | ok | ok | **401 / unusable**（F3，收紧） |
| V-B12 | `$2Y$12$5Mvw…vryEu` | `secret123` | fail | ok | 401 / unusable |
| V-B13 | `$2$12$5Mvw…vryEu`（59B） | `secret123` | fail | ok | 401 / unusable |
| V-B14 | `$2y$12$5Mvw…vryEuXYZ`（尾部垃圾，63B） | `secret123` | fail | ok | 401 / unusable |
| V-B15 | `$2y$31$…`（同 53 字符尾） | 任意 | — | 极慢 | **不调用 bcrypt**，401 / `cost_above_cap` |
| V-B16 | GuardHash `$2y$12$fqS08uA3…Lh1G` | `caiwu-timing-guard-v1` | ok | ok | OK（仅用于 S3 均一化） |

**ZJMF legacy 向量**

| ID | stored | plaintext | 期望 |
| --- | --- | --- | --- |
| V-Z1 | `###fea34f098fbb41e435e2af2d263e06d9` | `legacy-old-pass` | OK, Algo=legacy, NeedRehash=true |
| V-Z2 | `###8b96165e74f1e590152303da5d89aa18` | `Passw0rd!zjmf` | OK |
| V-Z3 | `###05a18736d7ab7fe51ec668530c64a80c` | `密码123456`（UTF-8） | OK（按字节 md5，不做归一化） |
| V-Z4 | `###FEA34F098FBB41E435E2AF2D263E06D9` | `legacy-old-pass` | OK（M-6：比旧实现宽） |
| V-Z5 | `###fea34f098fbb41e435e2af2d263e06d9` | `wrong-pass` | 401 |
| V-Z6 | `###` + 72 字节明文对应的 md5（用例内计算） | 该 72B 明文 | OK, NeedRehash=true |
| V-Z7 | 同上 | 72B + `"Z"`（>72B） | OK, **NeedRehash=false**（B-2） |
| V-Z8 | `###aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa`（32 个 `a`，合法 hex） | 任意 | 401（形状合法但值不匹配；**不得**因此回落 bcrypt） |
| V-Z9 | `###` + 31 个 `a`（34B） | 任意 | 401 / unusable（F3） |
| V-Z10 | `###` + 32 个 `z`（非 hex） | 任意 | 401 / unusable（F3） |

**边界/畸形**

| ID | stored | 期望 |
| --- | --- | --- |
| V-E1 | `""` | 401, `no_stored_hash`，**不 panic** |
| V-E2 | `secret123`（明文） | 401 / unusable |
| V-E3 | `$2y$10$short`（12B） | 401 / unusable |
| V-E4 | argon2id 样例（§10.3 V-5） | 401 / unusable |
| V-E5 | 1 MiB 随机串 | 401 / unusable，**不 panic**，耗时 < 1ms |
| V-E6 | `###`+md5，但 `password_algo='bcrypt'` | 仍 OK（内容优先，D-2）+ 计数 `mismatch` |

### 6.2 行为/性质测试（不依赖固定向量）

| # | 用例 | 断言 |
| --- | --- | --- |
| T-1 | `Hash(plaintext)` 对任意输入 | 前缀 **必须是 `$2y$`**，长度 60，cost = 12 |
| T-2 | `Hash` 的输出交给 PHP `password_verify` | true（跨语言互操作） |
| T-3 | `Hash(>72B)` | 成功且等价于 `Hash(前 72B)`；`truncated` 指标 +1（§3.3） |
| T-4 | `Verify` 对 `Algo=Unknown` | 返回业务错误 `ErrUnusableStored`，**绝不**返回 5xx 语义、绝不调用 `bcrypt`（用包装计数器断言） |
| T-5 | `Verify` 成本 31 的行 | `bcrypt` 调用次数 = 0（成本闸在调用之前） |
| T-6 | F2 失败路径 | 仍执行一次 GuardHash 比对（S3），确保两种失败路径 CPU 量同阶 |
| T-7 | 并发 CAS：两个 goroutine 各持同一旧哈希执行 rehash | 只有一个 `RowsAffected=1`，另一个 `conflict`，库中哈希只被写一次 |
| T-8 | 并发「登录 rehash」与「改密」 | 最终哈希必为改密写入的那个（CAS 保证），且改密后的口令可用 |
| T-9 | rehash 写库失败（注入错误） | 登录/确认仍成功（返回 200），指标记 `fail` |
| T-10 | legacy 校验在**插件注册表为空**时 | 仍 OK（D-5/F-1 回归护栏：不得通过插件容器解析） |
| T-11 | `password_algo` 列贴错标（V-E6） | 判定与 `password_algo` 无关 |
| T-12 | 无口令路径（验证码登录、token 刷新） | 不调用密码模块（用包装计数器断言） |
| T-13 | 改密成功 | 同事务：哈希更新 + `RevokeAllSessions` + 审计 `security.password.update` |
| T-14 | 改密时当前口令为 legacy 且正确 | 成功（T2/T3 组合），新哈希为 `$2y$12$` |
| T-15 | fuzz：随机 0..4096 字节 stored | 不 panic、不超时、返回确定性的 usable/unusable |

### 6.3 必须被变异测试捕获的 5 条防线

（登记进 `docs/MUTATION-REGISTER.md`）

| 编号 | 变异 | 必须失败的用例 |
| --- | --- | --- |
| MT-1 | `$2y$` 写入改为 `$2a$` | T-1 / T-2（跨语言 + 回滚互操作） |
| MT-2 | 值比较改为普通 `==` 而非 `ConstantTimeCompare` | 静态断言 + T-5 变体（可加 timing 检测） |
| MT-3 | 删除成本上限判断 | T-5 |
| MT-4 | CAS 改回无条件 `UPDATE` | T-7 / T-8 |
| MT-5 | 删除 S3 均一化 | T-6 |

---

## 7. Schema / ETL / 运营落地

### 7.1 `identity_users` 列语义（在既有定义上增量）

`docs/SCHEMA-DESIGN.md:469-496` 已定：

```sql
password_hash VARCHAR(255) NOT NULL,
password_algo VARCHAR(24)  NOT NULL DEFAULT 'bcrypt'   -- bcrypt / legacy_zjmf_md5（登录后惰性 rehash）
```

本设计细化（**只新增，不改已有迁移**）：

```sql
-- 建议值域：'bcrypt' | 'legacy_zjmf_md5' | 'unknown'
-- 语义：写入时的观测标签，不是鉴权依据（D-2）
ALTER TABLE identity_users
  MODIFY COLUMN password_algo VARCHAR(24) NOT NULL DEFAULT 'bcrypt'
    COMMENT '写入时观测到的存储格式；bcrypt / legacy_zjmf_md5 / unknown；鉴权只认内容',
  ADD COLUMN password_rehashed_at DATETIME(3) NULL
    COMMENT '最近一次惰性重哈希时刻（NULL=从未收敛）',
  ADD CONSTRAINT ck_password_algo
    CHECK (password_algo IN ('bcrypt','legacy_zjmf_md5','unknown'));
```

迁移文件命名：**不要**用 `000003_*`（已被 `BILLING-LIFECYCLE.md:748-759` 占用同一编号诉求）。
建议采用 golang-migrate 的时间戳惯例，如 `202611170001_identity_password_metadata.{up,down}.sql`，
并把「13 域建表迁移编号重排」并入既有未决项（BILLING U-2），不在此处自行裁决。

索引：`legacy_zjmf_md5` 的普查用现有主键扫描即可；若要做「剩余 legacy 人数」看板，
可加 `KEY idx_password_algo (password_algo)`（低基数，代价可忽略）。

### 7.2 ETL 必须做的三件事

1. **字节级原样搬运**：旧 ETL 已经是 `INSERT IGNORE` 直写、绕过 cast（`IdentityMigrationService.php:215-236`；
   `MigrateIdentityUsersCommand.php:55-85`）。新 ETL 必须**保持**这一点——一旦经 Eloquent/cast 写入，
   `###`md5 会被当成「未哈希」再包一层 bcrypt，等价于把整批用户永久锁死。
2. **按内容打标**：对每行 `password` 跑与运行时**同一份** `Detect`（共享代码，禁止复制正则），写 `password_algo`；
   把 `unknown` 行导出到隔离清单（`id, account, reason`），不阻断迁移但要人工处置。
3. **校验和**：迁移前后对 `(count(*), count(algo), md5(concat(id,'|',password) order by id))` 做快照比对；
   任何一行哈希被改写都必须让 ETL 失败（这是「不许二次哈希」的机器保证）。

普查 SQL（只读，切流前后各跑一次）：

```sql
SELECT password_algo, COUNT(*) AS n
  FROM identity_users
 WHERE deleted_at IS NULL
 GROUP BY password_algo;

-- 内容与标签不一致（D-2 的告警源）
SELECT COUNT(*) FROM identity_users
 WHERE (password_hash LIKE '###%' AND password_algo <> 'legacy_zjmf_md5')
    OR (password_hash LIKE '$2%' AND password_algo <> 'bcrypt');
```

`admin_users`（`MIGRATION-MAP.md:141`）同规则处理；管理端口令全部为 `$2y`，预期 `legacy=0`。

### 7.3 收敛进度与退场判据

| 时点 | 判据 |
| --- | --- |
| 切流日 | `unknown = 0`（否则先处置）；`legacy` 允许 >0 |
| 切流 +7 天 | `legacy` 下降且 `rehash{ok} > 0`；无 `verify{unusable}` 增长 |
| 切流 +90 天 | 剩余 `legacy` 仅由「>72 字节」与「长期未用密码登录」两类构成，二者均有指标可解释 |
| 退场（可删除 L2） | 需产品裁决：长期不活跃用户是否强制重置。**在本设计范围内 L2 永久保留**，删除属另一个决策 |

### 7.4 运维前置检查（切流前必须跑）

```bash
# 1) 插件是否启用（F-1 的现状确认；新系统不再依赖，但要知道旧系统此刻能否登录）
SELECT slug, status, provider_class FROM integration_plugins WHERE slug = 'zjmf_finance';
# 2) 旧系统实际 hashing 配置（F-3 推断的复核）
php artisan tinker --execute="var_dump(config('hashing.bcrypt'), config('hashing.driver'));"
# 期望：['rounds'=>12,'verify'=>true,'limit'=>NULL], 'bcrypt'
# 3) 存量形态普查（§7.2 两条 SQL）
# 4) 旧系统是否真能校验新哈希（回滚演练）
php artisan tinker --execute="var_dump(Hash::check('secret123', '\$2y\$12\$95uWc05…vryEu'));"  # 期望 true
# 5) 「从未成功登录的 legacy 用户」统计（用于验证/排除 F-2 的 <6 字节口令假设）
SELECT COUNT(*) FROM users
 WHERE password LIKE '###%' AND last_login_at IS NULL;
```

---

## 8. 与既有文档/代码的对接点

| 对象 | 动作 | 说明 |
| --- | --- | --- |
| `docs/DOMAIN-MODEL.md:586`（R-28） | 无需改 | 三层描述与本设计一致 |
| `docs/SCHEMA-DESIGN.md:498` | 追加一句 | `password_algo` 为观测标签、非鉴权依据（D-2） |
| `docs/MIGRATION-MAP.md:140-141` | 补「大写 hex 归一 + >72B 不 rehash」 | 见 §5 M-6 / §4.3 B-2 |
| `docs/API-DESIGN.md` / `api/openapi.yaml:169-180, 294-303, 707-720` | 待裁决 | 登录 `minLength` 是否放开（§9 U-1）、`maxLength` 与 72 字节的关系（U-2） |
| `internal/platform/errs/errs.go:71-75` | 建议新增 `IDN_PASSWORD_INCORRECT`（409） | 与 OpenAPI 改密 409 对齐；需同步 `allDeclaredCodes`（`errs_test.go:174-190`） |
| `internal/identity/password` | 新建包 | 唯一口令入口；`api.go` 只导出 `Verify/Hash/Detect/Params/Verdict/ErrUnusableStored` |
| `internal/platform/authz` | 复用 | 改密后 `RevokeAllSessions`（`authz.go:222-243`） |
| `docs/MUTATION-REGISTER.md` | 追加 §6.3 五条 | — |

依赖方向：`internal/identity` 只依赖标准库 + `platform/{errs,audit,obs}` + `golang.org/x/crypto/bcrypt`，
**不得**依赖 `plugin`（D-5）或任何其它域（`.golangci.yml:99-140` 的 depguard 已物理阻断）。

---

## 9. 未决项（需人工/审查裁决，本批不自行决定）

| # | 未决项 | 影响 | 建议 |
| --- | --- | --- | --- |
| **U-1** | 登录口令 `minLength` 保持 6 还是放开到 1（仅登录，设新口令仍 ≥8） | 存量 <6 字节的 ZJMF 用户能否登录（F-2） | **建议放开到 1**：校验应当检验「存的是什么」，长度策略只约束写入。需同步改 `api/openapi.yaml:179` 与前端校验 |
| **U-2** | >72 字节口令：静默截断（=旧行为）还是拒绝（更安全） | 与 OpenAPI `maxLength: 128` 冲突；拒绝会让老用户「原口令不能用」 | 本批**保持截断**并计数；待 `truncated` 指标有数据后再决策是否收紧到字节上限 72 |
| **U-3** | 迁移文件编号/命名 | 与 BILLING 的 000003 诉求冲突 | 建议时间戳命名；编号重排并入 BILLING U-2 |
| **U-4** | 新增错误码 `IDN_PASSWORD_INCORRECT`（409）还是复用 401/422 | 影响 OpenAPI 与前端分支 | 建议新增（改密语义与登录失败不同，前端需要可区分的 409） |
| **U-5** | ETL 是否把大写 hex 的 md5 统一小写化 | 影响「旧系统能否继续登录」的灰度口径 | 建议**不改库**（只改校验），避免灰度期两系统行为不一致 |
| **U-6** | `unknown` 行的处置：强制验证码重置 or 人工逐个核对 | 影响运营工作量 | 建议先出清单（预计 0 行），有行则强制重置并审计 |
| **U-7** | `TargetCost` 固定 12 还是提到 13 | 13 使每次校验 ≈400ms，登录 P99 与 CPU 预算翻倍 | 建议维持 12；在 `caiwu_password_verify_total` 有稳定基线后再评估 |
| **U-8** | 是否在回滚窗口关闭前切换到 argon2id | 切换后旧 Laravel（默认 bcrypt 驱动）**无法**校验 argon2 哈希（F-3 同机制），且 `hashed` cast 也会抛 | **建议窗口关闭前不切**；如需切换单独立项并设计双读 |

---

## 10. 附录

### 10.1 证据索引（全部为只读）

| 主题 | 位置 |
| --- | --- |
| 聚合校验 + rehash 出参 | `app/Services/Auth/AuthService.php:88-91, 117, 1100-1118, 1132-1145, 1161-1183` |
| 改密（含 ZJMF 注释） | `AuthService.php:641-683`（注释在 `:649-650`，`verifyPassword` 调用在 `:651`） |
| 验证码重置 | `AuthService.php:423-429`；控制器 `Http/Controllers/Client/V2/AuthController.php:430-434` |
| 验证码登录（无口令、不 rehash） | `AuthService.php:150-174` |
| 管理员登录 | `AuthService.php:690-719` |
| 时序防护常量（cost=10） | `AuthService.php:45` |
| 敏感操作确认 | `app/Services/Auth/ClientLoginFlowService.php:80-96` |
| legacy 聚合器 | `app/Services/Auth/LegacyPasswordVerifier.php:11-28`；契约 `Contracts/LegacyPasswordVerifier.php:7-9` |
| legacy 实现（唯一） | `plugins/servers/zjmf_finance/lib/ZjmfLegacyPasswordVerifier.php:11-31` |
| legacy 注册（唯一） | `plugins/servers/zjmf_finance/lib/Providers/ZjmfFinanceServiceProvider.php:35-48`；`app/Providers/AppServiceProvider.php:53-56` |
| 插件启用闸门（F-1） | `app/Services/Integrations/Plugins/PluginProviderRegistry.php:29-46`；`app/Providers/PluginServiceProvider.php:34` |
| 回归测试与替身 | `tests/Feature/ClientLegacyPasswordChangeTest.php:29-37, 39-72, 118-141` |
| cast | `app/Models/User.php:44-66`（`password` 在 `:64`）、`app/Models/AdminUser.php:38` |
| 直接 `Hash::check` 的管理端路径 | `app/Services/Admin/Rbac/AdminStaffService.php:213-217`、`app/Services/Auth/AdminMfaService.php:133-136` |
| 列注释 | `database/migrations/2026_10_28_000002_add_core_column_comments.php:43, 61` |
| 列定义 | `database/schema/mysql-schema.sql:2832-2834` |
| ETL 直写 | `app/Services/System/IdentityMigrationService.php:215-236`；`app/Console/Commands/MigrateIdentityUsersCommand.php:55-85` |
| 登录限流阈值 | `app/Services/Auth/LoginRiskControlService.php:13-36` |
| 登录/改密/重置校验规则 | `Http/Requests/Client/V2/Auth/{LoginRequest,UpdatePasswordRequest,ResetPasswordRequest}.php` |
| 框架默认 hashing | `vendor/laravel/framework/config/hashing.php:32-34, 66`；`BcryptHasher.php:17, 24, 82-90, 102, 125-150`；`HashManager.php:97-100`；`HasAttributes.php:1110-1113, 1471-1486`；`LoadConfiguration.php:81-120, 204-215`；`Application.php:202, 1250-1263` |
| 新契约 | `api/openapi.yaml:169-180, 294-312, 694-724`；`docs/API-DESIGN.md:283-296`；`docs/SCHEMA-DESIGN.md:467-498`；`docs/MIGRATION-MAP.md:136-149`；`docs/QUEUE.md:39`；`docs/DOMAIN-MODEL.md:586` |

### 10.2 三层与六项交付的对应

| 任务要求 | 本文位置 |
| --- | --- |
| ① 取证码片段 | §1.2（A~E 五段逐字摘录）+ §1.1 链路图 |
| ② 三种格式识别规则 | §2（F1/F2/F3 + 正则 + 成本 + 为何自建闸门） |
| ③ 校验顺序 | §3（S0~S5 + 失败语义 + 时序均一 + 成本上限） |
| ④ 惰性 rehash 触发点 | §4（T1~T5 + B-1~B-3 + CAS） |
| ⑤ 迁移期兼容矩阵 | §5（M-1~M-13 + 灰度约束 + 策略差异） |
| ⑥ 测试用例（含 ZJMF `###`+md5 样例） | §6（V-B1~16、V-Z1~10、V-E1~6、T-1~15、MT-1~5） |

### 10.3 向量复现命令（两运行时，均已在本机执行）

```bash
# V-1/V-2/V-4/V-5/V-7：PHP 侧生成与互验（PHP 8.3.8）
php -r '
$p="secret123";
foreach ([10,12] as $c) { $h=password_hash($p, PASSWORD_BCRYPT, ["cost"=>$c]); echo $c,":",$h,"\n"; }
echo "cost4:", password_hash($p, PASSWORD_BCRYPT, ["cost"=>4]), "\n";
echo "argon2id:", password_hash($p, PASSWORD_ARGON2ID), "\n";
echo "guard:", password_hash("caiwu-timing-guard-v1", PASSWORD_BCRYPT, ["cost"=>12]), "\n";
echo "info_2y:", password_get_info(password_hash($p, PASSWORD_BCRYPT, ["cost"=>12]))["algoName"], "\n";
'
# 期望：cost10 / cost12 / cost4 / argon2id / guard 五个串；info_2y = bcrypt

# V-3：72 字节截断（PHP）
php -r '$p=str_repeat("a",71)."b"; $h=password_hash($p, PASSWORD_BCRYPT, ["cost"=>12]);
  var_dump(password_verify($p,$h), password_verify($p."XYZ",$h));'
# 期望：true true

# V-6：成本基准（PHP）
php -r '$t=microtime(true); password_hash("x", PASSWORD_BCRYPT, ["cost"=>12]); printf("%.0f ms\n",(microtime(true)-$t)*1000);'
# 期望 ≈200ms（cost10 ≈50ms）

# V-9：前缀识别与宽松度（PHP）
php -r 'foreach (["2y","2a","2b","2x"] as $v) { $h=substr_replace("\$2y\$12\$95uWc05ke3grt74kDX/TqeNgnhegYYZdppVgu49VQ3dwpPG.vryEu",$v,2,1);
  printf("%s info=%s verify=%s\n",$v,password_get_info($h)["algoName"],var_export(password_verify("secret123",$h),true)); }'
# 期望：2y info=bcrypt；2a/2b/2x info=unknown 但 verify 均为 true  ← 这就是必须自建闸门的原因

# V-3/V-11/V-12/V-13/V-15：Go 侧（需 GOPROXY=off + 本地 module cache；go 1.26.5）
#   bcrypt.CompareHashAndPassword 对 72B/75B → nil；对 $2x/$2Y/$2$/$2Z → nil（Go 极宽松）
#   GenerateFromPassword(75B) → "bcrypt: password length exceeds 72 bytes"
#   bcrypt.Cost($2y$31$…) → "cost 99/31 …" 或超范围错误

# V-14：Laravel 真实实现复核（vendor 模拟，PHP 8.3.8）
php -r '
require "vendor/laravel/framework/src/Illuminate/Contracts/Hashing/Hasher.php";
require "vendor/laravel/framework/src/Illuminate/Hashing/AbstractHasher.php";
require "vendor/laravel/framework/src/Illuminate/Hashing/BcryptHasher.php";
$h=new Illuminate\Hashing\BcryptHasher(["rounds"=>12,"verify"=>true]);
try { var_dump($h->check("secret123","\$2a\$12\$5Mvw/Sm0zNpmze/87M2tJOiWTnhYqRdlcQoPkEKJOGXnxVHrf9YLy")); }
catch (Throwable $e) { echo get_class($e),": ",$e->getMessage(),"\n"; }'
# 期望：RuntimeException: This password does not use the Bcrypt algorithm.   ← D-1 的直接依据
#       把前缀换成 $2y$ 后同一调用返回 true

# V-10：部署环境复核（在旧系统真实环境执行，见 §7.4 第 2 条）
php artisan tinker --execute="var_dump(config('hashing.bcrypt'), config('hashing.driver'));"
```

### 10.4 本设计与「三层」的一句话总结

**L1 认 bcrypt（只认 `2y/2a/2b`，成本封顶，未知不猜）；
L2 认 ZJMF `###`md5（一等能力、不依赖插件、常量时间、大小写不敏感）；
L3 把两者收敛到 `$2y$@12`（CAS 写回、只在前 72 字节可忠实表达时才收敛、永不阻塞登录）。**
缺 L2 则这批用户全部登不上；缺 L3 则弱哈希永久留存；写 `$2a$` 则回滚即全站 500。
