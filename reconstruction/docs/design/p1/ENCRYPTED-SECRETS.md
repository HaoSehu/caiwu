---
status: draft-for-review
updated: 2026-11-17
owner: 独立设计者（工作流子会话）
phase: P1
task: P1-ENCRYPTED-SECRETS（红队 N-1 / N-6，对应 C-OPS-011、DOMAIN-MODEL R-23）
---

# 加密列迁移与密钥体系

> 本文只出**设计**，不含实现。所有 `文件:行` 均来自 `E:/caiwu/backend/` 的实测 grep/read
> （2026-11-17，Laravel 12.70.1，PHP ≥8.2，`config/app.php:26` cipher=`AES-256-CBC`）。
> 旧库结构引用 `backend/database/schema/mysql-schema.sql`（基线导出 2026-11-15，
> `baseline-meta.json` 记 111 表 / 324 迁移 / source_commit `508c27b4`）。

---

## 0. 结论先行

**核心问题不是"怎么加密"，而是"怎么让「从未配置」和「配过但打不开」在结构上不可能同形"。**
旧系统这两者在 7 处被压成同一个零值（`''` / `[]` / `null` / 密文原文），
且其中 4 处会**把零值回写进库**，把「读失败」升级成「永久丢数据」。

新方案用五道彼此独立的机制把两者分开（任一道失效，其余仍能区分）：

| # | 机制 | 解决什么 |
| --- | --- | --- |
| 1 | **存储层三态**：无行 / 非空密文 / **禁止空串**（CHECK 约束） | `''` 不再可能是「未配置」的表示 |
| 2 | **自描述信封** `cw1.<kid>.<alg>...` | 密钥 id 在带内，不必试解；「格式不认识」是独立错误 |
| 3 | **类型化 Go API**：返回 `(值, error)` + 哨兵错误，**没有**返回零值的重载 | 编译器层面堵死静默退化 |
| 4 | **调用点声明语义**：`Require`（失败即 5xx）/ `Optional`（必须显式处理 `Unreadable`） | 「可选」也要显式，不是 `catch {}` |
| 5 | **持续普查 + 告警 + 管理端三态** | 即使代码退化，也有 `scope + kid + reason` 的告警，而不是「看起来没配」 |

**另一个结论（红队视角，优先级高于 N-1 本身）**：旧系统的静默读失败会与**紧接着的写回**组合成
数据销毁路径——见 §1.3 的 D1~D4。ETL 与新系统都必须先修这条，否则「加密列迁移」会先把密文抹掉再谈迁移。

---

## 1. 取证表

### 1.1 加密写入点（`grep -rln "Crypt::encryptString" app/ --include=*.php` = **14 文件 / 14 调用点**，另有 **2 处**在 `database/migrations/`）

| # | 文件:行 | 存储点（列） | 列类型（schema dump 行号） | 备注 |
| --- | --- | --- | --- | --- |
| W1 | `app/Casts/EncryptedApiSecret.php:48` | `api_keys.secret_ciphertext` | `varchar(512)`（:171） | **fail-closed**，唯一做对的 |
| W2 | `app/Casts/LegacyEncrypted.php:37` | `users.id_card`、`verification_histories.id_card`、`sms_message_recipients.recipient` | `varchar(512)`（:2917）、`varchar(255)`（:2318） | 三表共用同一 cast（`User.php:47`、`VerificationHistory.php:28`、`SmsMessageRecipient.php:81`） |
| W3 | `app/Models/Setting.php:125` | `settings.item_value`，值加 `enc:` 前缀（常量 :19） | `text`（:2188） | 敏感键白名单 `Setting.php:28-36`，7 个键 |
| W4 | `app/Services/Auth/AdminMfaService.php:103` | `admin_users.mfa_secret` | `varchar(512)`（:121） | **未绑定为 NULL**（语义正确） |
| W5 | `app/Services/Provisioning/ProvisionService.php:1543-1552`（调用点 :350） | `services.provision_data` JSON 内的 `connection_secret` 键 | `json`（:2136） | **密文藏在 JSON 里**，无列级类型保护 |
| W6 | `app/Services/User/Concerns/HandlesAdminUserServices.php:1351-1366`（调用点 :663） | 同上 | 同上 | 第二个写口，逻辑重复 |
| W7 | `app/Services/ClientServiceConsole/ServiceTransformService.php:618-627` | 同上 | 同上 | 第三个写口 |
| W8 | `app/Services/Automation/ServiceStatusSyncService.php:858-867` | 同上 | 同上 | 第四个写口（上游状态同步） |
| W9 | `app/Services/Integrations/Plugins/PluginConfigRepository.php:381-388` | `integration_plugin_configs.secret_json`（整块 JSON） | `longtext`（:854） | 空数组 → `null` |
| W10 | `app/Services/Integrations/Plugins/UpstreamBindingWriter.php:288-296` | `supplier_plugin_bindings.secret_json` | `longtext`（:2609） | 含 `web_session_cookie`，**允许 4000 字符**（`:48-52`） |
| W11 | `app/Services/Integrations/Plugins/ServiceUpstreamBindingWriter.php:498-506` | `service_connection_snapshots.secret_json` | `longtext`（:1993） | 与 W5~W8 同一份凭据的第二份密文副本 |
| W12 | `app/Services/Messaging/MessageConfigurationRepository.php:83` | `message_configurations.configuration_encrypted` | `mediumtext`（:1135） | 整条场景配置 |
| W13 | `app/Services/Messaging/MessageDispatcher.php:410-412` | `message_deliveries.payload_encrypted` | `mediumtext`（:1153） | Outbox 载荷 |
| W14 | `app/Services/Messaging/MessageRepository.php:104` | 同上 | 同上 | 第二个写口 |
| W15 | `database/migrations/2026_10_28_000001_move_alipay_settings_to_plugin_config.php:154` | 一次性迁移写 `secret_json` | — | **迁移里调 Crypt**：迁移与活密钥绑定 |
| W16 | `database/migrations/2026_11_10_000003_remove_admin_sms_channels.php:75` | 一次性迁移写 `configuration_encrypted` | — | 同上 |

补充：`integration_plugin_bindings.secret_json`（schema dump 约 :831）**全仓无解密方**
（`grep -rn "secret_json" app/Services/Integrations/Plugins/{IntegrationPluginService,PluginInstaller}.php` 零命中），
属「有列无读方」的休眠面，迁移时按原样搬运并标注。

### 1.2 解密读取点（`grep -rn "Crypt::decryptString" app/ --include=*.php` = **13 文件**）

| # | 文件:行 | 读取对象 | 失败时 |
| --- | --- | --- | --- |
| R1 | `app/Casts/EncryptedApiSecret.php:36` | `api_keys.secret_ciphertext` | **抛出**（调用方 `AuthenticateOpenApi.php:104-110` 转 401 签名失败，内部 `logFailure('secret_decrypt_failed')`） |
| R2 | `app/Casts/LegacyEncrypted.php:24` | 三表三列的 cast | **回退密文原文**（:25-26） |
| R3 | `app/Models/Setting.php:144` | `settings.item_value` | **返回 `''`**（:145-146） |
| R4 | `app/Services/Auth/AdminMfaService.php:230` | `admin_users.mfa_secret` | `Log::error` 后 **返回 `null`**（:231-238） |
| R5 | `app/Services/Automation/ServiceStatusSyncService.php:850` | `provision_data.connection_secret` | **返回 `[]`**（:851-853） |
| R6 | `app/Services/ClientServiceConsole/ServiceTransformService.php:606` | 同上 | **返回 `$directConnection`**（:607-609，即退回明文/旁路字段） |
| R7 | `app/Services/Provisioning/AdminServiceListService.php:383` | 同上 | **返回 `[]`**（:384-386） |
| R8 | `app/Services/Integrations/Plugins/PluginConfigRepository.php:400` | `integration_plugin_configs.secret_json` | **返回 `[]`**（:401-403） |
| R9 | `app/Services/Integrations/Plugins/UpstreamBindingWriter.php:251` | `supplier_plugin_bindings.secret_json` | **返回 `[]`**（:252-254） |
| R10 | `app/Services/Integrations/Plugins/PluginBindingResolver.php:830` | `supplier_plugin_bindings.*` 与 `service_connection_snapshots.secret_json`（调用 :132、:719） | **返回 `[]`**（:831-833） |
| R11 | `app/Services/Messaging/MessageConfigurationRepository.php:96` | `message_configurations.configuration_encrypted` | **抛出** → `all()`(:22-35) 整表列表全挂、`get()`(:41-56) 单条挂 |
| R12 | `app/Services/Messaging/MessageRepository.php:151` | `message_deliveries.payload_encrypted` | **抛出**，由 `DispatchDelivery.php:27-32` 的 `catch (Throwable)` 兜住 → `markUndecryptable`(:171-183) |
| R13 | `app/Console/Commands/ReencryptIdCardsCommand.php:217` | 三表三列（迁移工具） | 判据 `isDecryptable`（:212-221），靠**长度猜测**明文/密文（阈值 30 / 100，:38-42） |
| R14 | `database/migrations/2026_10_28_000001...:137`、`2026_11_10_000003...:48` | 迁移内解密 | 迁移期即依赖活密钥 |

### 1.3 红队新增发现：静默读失败 → 写回 → **密文被抹除**（D1~D4）

这四条不在原 R-23 清单里（原文只统计了「读失败被误判为没配置」），但严重度更高：
读者拿到 `[]`/`null` 后当成「当前没配置」，**保存时把原密文覆盖为 NULL 或残缺结构**。

| # | 路径 | 机制 | 后果 |
| --- | --- | --- | --- |
| **D1** | `PluginConfigRepository.php:153-170` → `partitionConfigPayload:186-234` | `$existing = $this->resolvedConfig($plugin)` 在解密失败时是 `[]`；管理员**只改非密钥字段**提交时，`:214-216` 走 `$existing[$schemaKey] ?? null` → `null` → `encodeSecrets([])`(:381-385) → `secret_json = NULL` | 一次无关的保存就把插件支付/短信/存储凭据**清空**，且无任何报错 |
| **D2** | `UpstreamBindingWriter.php:20-56` → `existingSupplierSecrets:233-257` | 同理：`api_key`/`web_session_cookie`/`provider_config` 全部回落到 `null`，`encryptSecrets`(:288-296) 过滤后为空 → `secret_json = NULL` | 供应商绑定凭据被清空；上游调用随之下线 |
| **D3** | `ServiceStatusSyncService.php:844-856` + `:636-700`（写回在 `:680`） | 读失败 → `$cachedConnection=[]` → `resolveConnectionPassword`(:869-879) 拿不到旧密码 → 重组 `$mergedConnection` 后**重新加密回写** | 本来只是一次读取失败，同步任务把它变成「密码永久丢失」（上游返回掩码时尤其必然） |
| **D4** | `ServiceDetailService.php:406-460`（读 `:413`，写 `:454`）→ `ServiceTransformService::readCachedConnection:589-616` | 同 D3，且 `:600-609` 在解密失败时**退回明文 `$directConnection`** | 同上，并且可能把明文旁路字段的旧值写回加密列 |

> **设计强制要求**：任何「读 → 合并 → 写回」路径，读失败时**必须中止整条写回**，
> 不允许以「读到的空值」为基线重建。即：`Require` 语义，而不是 `Optional`。

### 1.4 `APP_KEY` 派生的**哈希**（不可重加密，只能重算，属易漏项）

| # | 文件:行 | 派生 | 轮换影响 |
| --- | --- | --- | --- |
| H1 | `app/Models/SmsMessageRecipient.php:117-134` | `hash_hmac('sha256', 归一化号码, config('app.key'))` → `sms_message_recipients.recipient_hash`（`char(64)`，:2323）、`sms_guard_events.recipient_hash`（:2301） | 换 key 后新写入的哈希与历史行**不在同一桶**：防刷计数(`SmsGuardService.php:235,250`)、异常聚合(`SmsAnomalyService.php:330-344`)、查询筛选(`SmsQueryService.php:448-450`) 全部静默失效。**`sms_guard_events` 没有可解密的原值列，无法重算** |
| H2 | `app/Services/Messaging/VerificationChallengeService.php:28-38` | `hash_hmac('sha256', …, config('app.key'))` → `target_hash`/`binding_hash`/`code_hash` | 轮换使在途验证码全部失效（TTL 5 分钟，`ATTEMPT_TTL_MINUTES`，:17），可接受但必须写进切换检查单 |

### 1.5 旧系统的既有防线与缺口（公平记录）

- **已做对**：`EncryptedApiSecret` 明确 fail-closed（类注释 :11-19）；`LegacyEncrypted::set` 拒绝密文超长时回退明文（:40-52）；`MessageRepository::markUndecryptable`(:171-183) 有心处理毒消息；`AdminMfaService::forceDisable`(:193-216) 提供运维逃生门。
- **半成品**：`config/app.php:28-32` 已接 `APP_PREVIOUS_KEYS`（`.env.example:30-31` 有说明），但 `.env` 中**该变量不存在**（`:31` 为空注释态）→ 实际从未启用。
- **缺口**：Laravel 密文**不带 kid**。多把 key 时只能按顺序试解；「密钥不对」与「密文损坏」抛的都是同一个 `DecryptException`，无法区分。这正是新格式必须带 `kid` 的直接理由。
- **迁移与活密钥耦合**：两个历史数据迁移（R14）在 `up()` 里调 `Crypt::decryptString`。这意味着**任何轮换都必须在「所有迁移已跑完」之后**，否则新环境回放迁移会失败。

### 1.6 体量上界（schema dump 的 `AUTO_INCREMENT`，**是上界不是行数**）

| 表 | 上界 | 表 | 上界 |
| --- | --- | --- | --- |
| `settings` | 800（敏感键为子集） | `supplier_plugin_bindings` | 105 |
| `api_keys` | 3 | `integration_plugin_bindings` | 13 |
| `admin_users` | 335（`mfa_secret` 非空者为子集） | `service_connection_snapshots` | 246 |
| `message_configurations` | 36 | `services` | 352 |
| `message_deliveries` | 95 | `users` | 517 |
| `integration_plugin_configs` | 11 | `verification_histories` | 130 |
| `sms_message_recipients` | **2** | | |

**推算：全部密文行合计 < 2,700 行。** 这个数字决定了 §2.2 的选型：**现阶段不需要信封加密（DEK/KEK）**，
全量重加密是一分钟内的事；信封的复杂度（密钥表、wrap/unwrap、KMS 依赖）留到量级变化时再上（§6 O-3）。

---

## 2. 新方案

### 2.1 目标与不变量

| # | 不变量 | 违反后果 |
| --- | --- | --- |
| S1 | 密文列**永不为空串**；缺省语义只能是 `NULL`（列可空时）或无行 | 「空」与「未配置」再次同形 |
| S2 | 每条密文带 `kid` 与算法；**未知 kid / 未知算法 / 校验失败 / 非本格式** 是 4 个不同错误 | 又回到「试解 + 猜」 |
| S3 | 解密 API **不返回零值**；没有 `GetString() (string)` 这种重载 | 静默退化在编译期被堵死 |
| S4 | 「读失败」永不作为「写回」的基线 | D1~D4 类数据销毁 |
| S5 | 「未配置」由**写入事实**（是否存在配置行 / 是否 NULL）判定，不由解密结果判定 | 核心问题本身 |
| S6 | 任何一把密钥都可从环境变量构造出；密钥**不入库、不进日志、不进镜像**（`ENGINEERING.md:139`） | 红线 |
| S7 | 重加密幂等、可断点续跑、带租约；单行更新用 `WHERE ciphertext = ?` 乐观条件 | 并发写被覆盖 |

### 2.2 密钥层级（选型：**单层 keyring，暂不做信封**）

```
环境变量（/etc/caiwu/*.env，0600）
  CAIWU_SECRET_ACTIVE_KID = v2
  CAIWU_SECRET_KEYRING    = v2:<base64 32B>,v1:<base64 32B>
        │
        └─ 启动时解析 → Keyring{active, keys[kid]=[32]byte}
             └─ SecretCipher：AES-256-GCM，AAD = scope 字符串
```

理由：
- **满足 S6**：密钥材料只在 env，DB 里只有密文（无 wrapped DEK，杜绝「密钥入库」争议）。
- **S7 可行**：<2700 行，重加密一次全量即完成，不需要「只换包装不动数据」的信封能力。
- **可验证**：`kid` 在带内，`crypto:verify --require-kid=v2` 能给出确定的「还有几行不是 v2」。

字段解析规则（启动即校验，缺项/非法即失败退出，与 `platform/config` 的既有风格一致，
`internal/platform/config/config.go:88-186`）：keyring 每项必须解出 **32 字节**；`active` 必须在 keyring 中；
`local` 环境允许只有一把 key，`prod` 要求至少 1 把且长度严格 32。

### 2.3 密文信封格式（`cw1`）

```
cw1.<kid>.<alg>.<b64url_nopad(nonce)>.<b64url_nopad(ciphertext||tag)>
 │    │     │            │                         │
 │    │     │            └ 12B GCM nonce           └ 密文与 16B tag 拼接
 │    │     └ A256GCM（唯一允许值，编译期常量）
 │    └ [a-z0-9]{1,16}，如 v1 / v2
 └ 格式版本；将来换算法必须换版本号
```

- **AAD = `scope`**（如 `identity.admin_users.mfa_secret`）。作用：同一把 key 下，把一个低价值列的密文
  搬到高价值列会校验失败。**不绑定行 id**（插入前不知 id，且 Laravel 迁移来的密文无 AAD，见 O-5）。
- **长度**：`len ≈ 12 + 2*len(scope) + ceil(4*(P+16)/3)`。`P=4000`（`web_session_cookie`）时约 **5.4KB**。
  因此 **`VARBINARY(2048)` 不够**（`SCHEMA-DESIGN.md:534` 现有写法必须改，见 §7）。
- **与旧格式的可判别性**（迁移必须靠这个，不靠长度猜）：

  | 前缀/形态 | 判定 | 处理 |
  | --- | --- | --- |
  | `cw1.` | 新格式 | 正常解 |
  | `enc:` 后接 base64 | 旧 `Setting` 包装（`Setting.php:19`） | 去前缀再按下一行判 |
  | base64 → JSON 且含 `iv`+`value`+`mac` 或 `iv`+`value`+`tag` | Laravel `Crypt::encryptString` | 用旧 APP_KEY 解 |
  | 空串 | **非法**（S1） | 报 `ErrSecretEmpty`，普查单列告警 |
  | 其它 | **未知格式** | `ErrSecretFormat`，隔离，**禁止当明文重加密** |

> 最后一行是硬规则：把「解不开的密文」当明文再加密一次，会产出一段**永久不可恢复**的垃圾，
> 且看起来像「迁移成功了」。`ReencryptIdCardsCommand.php:38-42` 靠长度区间（30/100）猜，
> 只能作历史参考，不能作为新规则。

### 2.4 Go API（`internal/platform/secret`，新包）

```go
type Scope string                       // 编译期常量表，禁止运行时拼接

var (
    ErrNotConfigured = errors.New("secret: 未配置")          // 无行 / NULL —— 唯一的“正常缺省”
    ErrEmpty         = errors.New("secret: 空串密文")        // 违反 S1，视为损坏
    ErrFormat        = errors.New("secret: 未知密文格式")
    ErrUnknownKeyID  = errors.New("secret: 密钥不在 keyring")
    ErrCorrupt       = errors.New("secret: 认证失败/密文损坏")
    ErrScopeMismatch = errors.New("secret: AAD 与列不匹配")
)

type Keyring struct{ /* active kid + 每 kid 32B */ }

func NewKeyring(activeKID string, raw map[string][]byte) (*Keyring, error) // 启动校验
func (k *Keyring) Seal(scope Scope, plaintext []byte) ([]byte, error)      // 只用 active kid
func (k *Keyring) Open(scope Scope, ciphertext []byte) ([]byte, error)     // 哨兵错误见上
func (k *Keyring) KID(ciphertext []byte) (string, error)                   // 只读头部，不解密

// 唯一允许的两种调用点写法（没有“返回零值”的第三种）
func Require(ctx, store, scope, owner) ([]byte, error)   // 任何非 nil error → 请求失败
func Optional(ctx, store, scope, owner) (State, error)   // State ∈ {Absent, Present, Unreadable}
```

`State` 是**值对象**，不是 `[]byte`：

```go
type State struct {
    Kind   Kind   // Absent | Present | Unreadable
    Value  []byte // 仅 Present 时非 nil
    KID    string // 仅 Present 时填充
    Reason error  // 仅 Unreadable 时填充（ErrUnknownKeyID / ErrCorrupt / ErrFormat）
}
```

`Optional` 调用方**必须** `switch st.Kind` 三分支，`Unreadable` 分支必须至少：写审计 + 打指标 + 对外标状态。
`nilerr` / `exhaustive` 两个已启用的 linter（`.golangci.yml:27,38`）会强制这件事。

### 2.5 存储模型（两种形态，语义不同，不可混用）

**形态 A —— 「配置类机密」（长期、低频、可管理）：独立行，存在性即配置性**

```sql
CREATE TABLE platform_secrets (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  scope          VARCHAR(128) NOT NULL COMMENT '如 identity.admin_users.mfa_secret',
  owner_kind     VARCHAR(32)  NOT NULL COMMENT 'admin/user/plugin/supplier/service/setting',
  owner_id       BIGINT UNSIGNED NOT NULL,
  secret_name    VARCHAR(64)  NOT NULL COMMENT '同一 owner 下的字段名，如 api_key',
  ciphertext     VARBINARY(8192) NOT NULL COMMENT 'cw1 信封；永不为空串',
  key_id         VARCHAR(16)  NOT NULL COMMENT '冗余自信封，供普查与索引',
  version        BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '写入序号，乐观锁',
  configured_at  DATETIME(3) NOT NULL,
  configured_by  BIGINT UNSIGNED NULL COMMENT '操作者 id；系统写入为 NULL',
  last_verified_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_owner_secret (scope, owner_kind, owner_id, secret_name),
  KEY idx_kid (key_id),                       -- crypto:verify 的扫描入口
  CONSTRAINT ck_not_empty CHECK (OCTET_LENGTH(ciphertext) >= 40)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='加密机密：无行=未配置；有行=配过（能否打开看 keyring）';
```

- **删除 = 删除行**（表示「回到未配置」）；**禁用 = 不删行、加状态列**（后续批次）。
- 空串被 `CHECK` 物理拒绝（MySQL 8.0.29 强制 CHECK）→ S1 落到 schema。
- 用于：`platform_settings` 的 7 个敏感键、`api_keys.secret_ciphertext`、`admin_users.mfa_secret`、
  `integration_plugin_configs.secret_json` 的逐键展开、`supplier_plugin_bindings` 的逐键展开、
  `service_connection_snapshots` 的凭据。
- **收益**：这六类存储点收敛到一个读口/写口/普查口，`[]` 与 `''` 在结构上不可能出现。

**形态 B —— 「行内密文」（每行一份，生命周期随业务行）**

```sql
-- 例：notification_message_deliveries
payload_ciphertext VARBINARY(16384) NOT NULL COMMENT 'cw1 信封',
payload_key_id     VARCHAR(16) NOT NULL,
CONSTRAINT ck_payload_not_empty CHECK (OCTET_LENGTH(payload_ciphertext) >= 40)

-- 例：identity_users.id_card（可空表示“未实名/未填”）
id_card_ciphertext VARBINARY(1024) NULL,
id_card_key_id     VARCHAR(16) NULL
```

- 只允许 `NULL`（语义上的「本来就没有」）或**非空 `cw1`**；`NULL` 与 `key_id` 必须同时成立/同时为空，
  用 `CHECK ((id_card_ciphertext IS NULL) = (id_card_key_id IS NULL))` 锁死。
- 用于：`message_deliveries.payload`、`message_configurations`（整条配置）、`users/verification_histories.id_card`、
  `sms_message_recipients.recipient`、`services` 的连接凭据。

**`services.provision_data` 的处置（关键）**：新系统**不再把密文放进 JSON**。
连接凭据只存在于 `provisioning_service_connection_snapshots`（形态 A 或 B），
`provision_data` 变纯业务 JSON。这直接消灭 `ServiceTransformService.php:600-616` 的「明文 direct 覆盖解密值」
共存模型和 4 个重复写口（W5~W8）——**一个事实源，一个写口**。

### 2.6 各存储点 → 新方案映射

| 旧存储点 | 新载体 | 形态 | 缺省表示 |
| --- | --- | --- | --- |
| `settings` 7 个敏感键（`Setting.php:28-36`） | `platform_secrets` scope=`platform.settings.<group>.<key>` | A | 无行 |
| `api_keys.secret_ciphertext` | `platform_secrets` scope=`identity.api_keys.secret` | A | 无行（密钥必有，缺即数据错） |
| `admin_users.mfa_secret` | `platform_secrets` scope=`identity.admin_users.mfa_secret` | A | 无行 = 未绑定（与 `mfa_enabled_at` 双写同事务） |
| `integration_plugin_configs.secret_json` | `platform_secrets` 逐键，scope=`plugin.<domain>.<slug>.<key>` | A | 无行 |
| `supplier_plugin_bindings.secret_json` | `platform_secrets` 逐键，scope=`upstream.supplier.<id>.<key>` | A | 无行 |
| `service_connection_snapshots.secret_json` | `platform_secrets` 逐键，scope=`provisioning.snapshot.<id>.<key>` | A | 无行 |
| `services.provision_data.connection_secret` | 同上（**从 JSON 移出**） | A | 无行 |
| `message_configurations.configuration_encrypted` | 行内 `configuration_ciphertext` | B | NOT NULL（行存在即有配置） |
| `message_deliveries.payload_encrypted` | 行内 `payload_ciphertext` | B | NOT NULL |
| `users.id_card` / `verification_histories.id_card` | 行内 `id_card_ciphertext`（NULL 允许） | B | NULL |
| `sms_message_recipients.recipient` | 行内 `recipient_ciphertext` | B | NOT NULL（行存在即有号码） |
| `recipient_hash` / `*guard_events.recipient_hash` | **专用不轮换 key**（见 §6 O-1） | — | — |

### 2.7 对外契约：把三态暴露到 API

旧契约里所有「是否已配置」都是布尔，物理上无法表达「配了但打不开」。新契约：

| 端点 | 旧 | 新 |
| --- | --- | --- |
| `GET /admin/settings`（`SettingService::formatSettingPayload:548-563`） | `is_secret` + `has_value`（由解码值算，:664-675） | `secret_state: "absent"｜"configured"｜"unreadable"`；保留 `masked_value` 但仅 `configured` 时有值 |
| `POST /admin/settings/{group}/{key}/reveal`（`SettingService::revealSensitiveSetting:209-229`） | 打不开 → 422「敏感配置尚未填写」 | 打不开 → **503** `OPS_SECRET_UNREADABLE`（详情不含明文） |
| `GET /admin/integration-plugins/{plugin}/config`（`PluginConfigRepository::displayConfig:55-73`） | `has_secret_values: map[string]bool` | `secret_states: map[string]enum`（同上三态） |
| `POST .../secrets/{key}`（`revealSecret:117-147`） | 422「密钥尚未配置」 | 同上 503；`absent` 仍 422 |
| `GET /admin/services`（`ServiceUpstreamBindingWriter.php:479` 的 `has_connection_secret`） | bool | `connection_secret_state` 三态 |
| 开放 API 验签失败（`AuthenticateOpenApi.php:104-110`） | 401 单一码（**保持**：`API-DESIGN.md:160` 明令不得细化） | **对外不变**；内部审计区分 `secret_decrypt_failed`（已存在） |
| 管理员 MFA（`AdminMfaService.php:166-176` → `AuthService.php:819-830`） | 「验证码不正确」 | 密钥不可用时 **503** `OPS_SECRET_UNREADABLE`「双因素密钥不可用，请联系运维」；恢复码路径仍放行（它是独立因子） |

新增错误码（需在 `internal/platform/errs/errs.go` 登记，本文不修改代码）：
`OPS_SECRET_UNREADABLE`(503)、`OPS_SECRET_KEY_UNAVAILABLE`(503，启动期不适用，仅运行时)、
`PLT_SECRET_FORMAT_INVALID`(500，写入期自检)。

### 2.8 持续验证与告警（第 5 道机制）

| 组件 | 职责 | 频率 |
| --- | --- | --- |
| `/readyz` 新增 `crypto` checker | **只**做内存自检：active kid 存在、各 key 32B、固定向量 seal→open 往返 | 每探针 |
| `crypto:verify`（scheduler 任务） | 逐表逐列普查，输出五种状态计数 `absent/ok/legacy/kid_missing/corrupt`，写 `platform_audit_logs` | 每日 + 轮换后强制 |
| 指标 | `caiwu_secret_open_failures_total{scope,reason}`、`caiwu_secret_rows{scope,kid}`（Gauge） | 实时 |
| 告警 | 任一 `reason` 5 分钟内 >0 即告警；`rows{kid!=active}` 在轮换窗口外 >0 即告警 | — |
| 管理端 | `GET /admin/crypto-health`：每 scope 的行数、kid 分布、最近一次普查时间 | 按需 |

**这五项是本设计对「7 处静默退化」的最终答案**：即便某条业务路径仍选择降级，
`caiwu_secret_open_failures_total{scope="provisioning.snapshot.*",reason="kid_missing"}` 会立刻可见，
运维看到的是「3 行 key 不对」，不是「用户说密码没了」。

### 2.9 旧数据迁移（P5 ETL，逐列判据）

对每个密文列，**逐行**执行且**必须**落审计（禁止只看行数）：

```
1. NULL / 无行            → absent（合法）
2. 空串                   → corrupt（非法，S1），隔离
3. cw1.*                  → 用新 keyring 解（理论上不该出现，出现即 ETL 重跑）
4. enc:* / Laravel base64 → 用旧 APP_KEY 解 → 用 active kid 重封 → 校验「解出值 == 重解值」
5. 解不开                 → corrupt，隔离，**不得**当明文
6. 形态像明文且通过领域校验（身份证校验位 / 手机号 E.164 / 非 JSON）
                          → legacy-plaintext：按需重加密，单独计数并留档
```

判据 6 的「领域校验」是硬要求：只按长度判会把 base64 密文误判成明文（见 §2.3 末注）。

---

## 3. 密钥轮换流程

### 3.1 前置条件（缺一不可）

| # | 条件 | 检查方式 |
| --- | --- | --- |
| P1 | 所有迁移已跑完（避免 R14 类迁移回放） | `migrate version` == 最新 |
| P2 | 当前 `crypto:verify` 为全绿（`corrupt=kid_missing=0`） | 任务输出 |
| P3 | 已完成一次全量备份并**演练过恢复**（红线第 8 条） | `ROLLBACK.md` §3 |
| P4 | 旧 APP_KEY 已安全留档（离线，非 git，非镜像） | 人工双人确认 |
| P5 | 维护窗口与回滚窗口都已确认 | 变更单 |

### 3.2 七步（单次轮换，不中断服务）

| 步 | 动作 | 判据 |
| --- | --- | --- |
| 1 | **新增**密钥：生成 32B 随机（`openssl rand -base64 32`），写入 keyring 为 `v2`，**`ACTIVE_KID` 仍为 `v1`** | 所有实例 reload；`/readyz` 的 `crypto` = ok；`caiwu_secret_rows{kid="v1"}` 不变 |
| 2 | 观察 24h | `caiwu_secret_open_failures_total` 无新增 |
| 3 | `crypto:rewrap --to=v2 --batch=200 --dry-run` | 输出「待重封 N 行 / 隔离 M 行」；**M>0 必须先处理**，不得带病进入下一步 |
| 4 | `crypto:rewrap --to=v2 --batch=200 --lease=900s` | 每批 `WHERE id IN (...) AND ciphertext = :old`（S7）；进度写 `platform_crypto_rewrap_runs`（append-only）；可 Ctrl-C 后原命令续跑 |
| 5 | `crypto:rewrap` 二次执行（幂等） | 输出「0 行」，证明收敛 |
| 6 | **切换写入**：`CAIWU_SECRET_ACTIVE_KID=v2`，滚动重启 | 新写入行 `key_id=v2`；`caiwu_secret_rows{kid="v1"}` 单调下降到 0 |
| 7 | `crypto:verify --require-kid=v2` | 必须 `v1 行数 = 0`（排除 §6 O-2 的归档例外清单），否则**禁止退役 v1** |

### 3.3 重加密任务的设计约束

- **租约**：`platform_crypto_rewrap_runs` 记 `(run_id, scope, table, from_kid, to_kid, last_id, rows, status, lease_until)`；
  同一 scope 同时只允许一个 run（借鉴 `services.provision_lease_*` 的既有模式，`2026_10_21_000027`）。
- **只重封不重解语义**：重封后立即 `Open` 一次做回读校验；不一致 → 该行隔离并中止该批（fail-fast）。
- **禁止在交易写路径上做重封**：重封是离线批任务；业务写入永远用 active kid，不做「顺手升级」。
- **归档例外**：`ARCHIVE-STRATEGY.md:214` 规定归档物保持密文原样。因此归档批次里的行**不会**变成 v2，
  必须在 manifest 里记录 `key_kids`，并把 `crypto:verify` 的期望改为「在线表 = active kid，归档 = 声明过的 kid 集合」。

### 3.4 退役旧密钥（独立变更，不与轮换同批）

1. `crypto:verify` 连续 7 天 0 行 v1；
2. 旧密钥转离线托管（记录 `kid`、启用/退役日期、负责人，**不入库不入 git**）；
3. 从 keyring 移除 v1，滚动重启；
4. 观察 7 天；任何 `ErrUnknownKeyID` 都意味着还有未发现的密文 → 立即回滚第 3 步并重新普查。

---

## 4. 回滚

### 4.1 分层回滚表

| 层 | 操作 | 时限 | 数据影响 |
| --- | --- | --- | --- |
| **L0 密钥** | 把 `ACTIVE_KID` 改回 `v1`（v1 仍在 keyring 中） | 重启即可 | 无（新旧密文都能解） |
| **L1 写入口** | 灰度开关关掉新写入口，流量回旧路径 | 分钟级 | 新写入的 v2 行仍在，可被 v1 读（前提是 v1 未退役） |
| **L2 读取路径** | 双读：先新列 `*_ciphertext`，失败**带计数器**回落旧列 `*_legacy_ciphertext` | 分钟级 | 无 |
| **L3 数据** | 从备份恢复（`ROLLBACK.md` §3 条件） | ≤120 分钟 | 回退到备份点 |

**L0 是首选**：只要旧 kid 还在 keyring，密钥轮换的回滚成本是「一次配置变更 + 滚动重启」。
这也是 §3.4 要求「退役是独立变更」的原因——一旦退役，L0 就不存在了。

### 4.2 迁移期双读（允许，但**禁止静默**）

ETL 切换后到验证通过前，允许保留旧列（`*_legacy_ciphertext` / `*_legacy_key_id`）：

- 读：先新列；新列 `absent` 且旧列非空 → 读旧列，并 `caiwu_secret_legacy_reads_total{scope}++`；
- **不允**：新列 `Unreadable` 时回落旧列（那是掩盖损坏）；
- 退场条件：`legacy_reads_total` 连续 7 天为 0 且 `crypto:verify` 全绿 → 下一批次 drop 旧列（独立迁移）。

### 4.3 禁止的回滚方式

| 禁止 | 理由 |
| --- | --- |
| 把新密文用旧代码读（旧代码会 `catch` 成 `''`/`[]` 并**回写**） | D1~D4：回滚代码会销毁数据 |
| 退役 v1 后靠「重新生成密钥」恢复 | 已加密数据永久不可解 |
| 用 ETL 反向脚本把 `cw1` 转回 Laravel 格式 | 纯属自造风险；回滚只需保留旧列 |
| 在回滚窗口内删除旧列（红线第 6 条） | 窗口内不得删旧结构 |

---

## 5. 失败姿态矩阵

图例：`A`=absent（合法未配置）、`F`=open 失败、`K`=kid 缺失、`X`=格式/损坏。
**任何单元都不允许出现「返回零值继续跑」**。

### 5.1 运行时

| 存储点 | 调用点 | A | F / K / X | 对外 | 运维信号 |
| --- | --- | --- | --- | --- | --- |
| `admin_users.mfa_secret` | 管理员登录 | MFA 未启用（由 `mfa_enabled_at` 判） | **503 `OPS_SECRET_UNREADABLE`**；恢复码路径照常可试 | 「双因素密钥不可用，请联系运维」 | 审计 + 指标 + P1 告警；Ops 用 `forceDisable` 逃生 |
| `api_keys.secret` | 开放 API 验签 | 数据缺失 → 500（密钥必有） | **401 单一码**（对外不可区分，`API-DESIGN.md:160`） | 「签名验证失败」 | `logFailure('secret_decrypt_failed')` + 指标 `reason` |
| `platform.settings.*` | 后台列表 | `secret_state=absent` | `unreadable` | 列表显示「已配置（不可读）」 | 指标 + 每日普查 |
| `platform.settings.*` | reveal 接口 | 422「尚未填写」 | **503 `OPS_SECRET_UNREADABLE`** | 不含明文 | 审计（谁在什么时候试图读取） |
| `platform.settings.*` | 业务消费（支付/短信/验证码） | 视为未配置 → 该能力禁用并明确报错 | **5xx，能力不可用**，**禁止回落默认值** | 「支付通道未配置」→ 区分「配置损坏」 | 指标 + 告警 |
| `plugin.*.<key>` | 列表/预览 | `absent` | `unreadable` | 三态 | 指标 |
| `plugin.*.<key>` | reveal | 422 | 503 | — | 审计 |
| `plugin.*.<key>` | 运行时（支付/短信/存储/验证） | 未配置 → 明确报「插件未配置」 | **5xx**，`assertConfigReady` 抛明确异常（不是「缺少必填项」） | 区分文案 | 告警 |
| `upstream.supplier.<id>.*` | 供应商列表投影 | `has_api_key=false` + `secret_state=absent` | `unreadable`，**`has_api_key` 不得为 false** | 列表显示「不可读」 | 指标 |
| `upstream.supplier.<id>.*` | 上游调用 | 未配置 → 业务错误 | **中止请求**；**禁止回写**（S4） | 明确 5xx | 告警 |
| `provisioning.snapshot.<id>.*` | 客户/管理端连接信息 | 无凭据 → 只显示主机/端口 | **中止该字段组装**，接口返回 `connection_secret_state="unreadable"` | 明确状态 | 指标 |
| `provisioning.snapshot.<id>.*` | 状态同步回写（D3） | 跳过写回 | **整条写回中止**（不得用空值重建） | 同步标记失败 + 错误码 | P1 告警：同步失败含 `secret_unreadable` |
| `notification.message_deliveries.payload` | 投递领取 | 不适用（NOT NULL） | **判终态** `payload_undecryptable` + 审计 + 指标 | 该条消息失败，可见原因 | 告警；**必须区分**「解密失败」与「DB/租约异常」 |
| `notification.message_configurations` | 发信前取配置 | 该场景未配 → 明确「未配置」 | **该场景不可发**，列表接口**只让该行报错**（不是整表 500） | 明确 5xx | 指标 |
| `identity.users.id_card` | 列表/详情 | `absent`（未填） | `unreadable`；**禁止把密文当证件号展示**（LegacyEncrypted 的坑） | 显示「不可读」，掩码位保留 | 指标 + 审计（隐私读取需 `privacy.view_raw`） |
| `sms_message_recipients.recipient` | 导出/合规查看 | 不适用 | 导出该行标 `unreadable`，不中断整批 | 导出文件含状态列 | 指标 |

### 5.2 写入期（自检，全部 fail-fast）

| 场景 | 行为 |
| --- | --- |
| 明文为空 / 密文为空 | 拒绝（S1） |
| 密文长度 > 列宽 | **拒绝并报错**，不得截断（MySQL 非严格模式下会静默截断 → 恰好是旧 `LegacyEncrypted` :40-52 已修的问题） |
| `kid` 不在 keyring | 拒绝写入（active kid 配置错） |
| 目标列 scope 与 AAD 不符 | 拒绝写入 |
| 启动时 keyring 非法 | **进程失败退出**（与 `config.Load` 同风格） |

### 5.3 明令禁止的旧行为（逐条对应旧代码）

| 禁止 | 旧代码 |
| --- | --- |
| 解密失败返回空串 | `Setting.php:145-146` |
| 解密失败返回密文原文 | `LegacyEncrypted.php:25-26` |
| 解密失败返回 `[]` | `PluginConfigRepository.php:401-403`、`UpstreamBindingWriter.php:252-254`、`ServiceStatusSyncService.php:851-853`、`AdminServiceListService.php:384-386`、`PluginBindingResolver.php:831-833` |
| 解密失败退回明文旁路 | `ServiceTransformService.php:607-609` |
| 解密失败返回 `null` 并继续 | `AdminMfaService.php:237` |
| 以读到的空值作为写回基线 | D1~D4（§1.3） |
| 把 `catch (Throwable)` 当作「解密失败」 | `DispatchDelivery.php:27-32`（会把 DB 抖动也判死） |

---

## 6. 未决项

| # | 问题 | 现状 | 建议 | 阻塞谁 |
| --- | --- | --- | --- | --- |
| **O-1** | `recipient_hash` / `sms_guard_events.recipient_hash` 用 `APP_KEY` 派生，且 guard 表**无原值可重算** | 若随密钥轮换 → 防刷计数静默失效，且不可修复 | **新增专用不轮换 key**：`CAIWU_PHONE_HASH_KEY`（独立 env，独立轮换流程：轮换时需全量重算 `sms_message_recipients.recipient_hash`，并对 guard 表按时间窗做双哈希兼容期）。**上线前必须裁决** | SMS 域、P5 ETL |
| **O-2** | 归档物保持旧 kid（`ARCHIVE-STRATEGY.md:214`）导致 `crypto:verify --require-kid` 永远不为 0 | manifest 已记 `encrypted_columns`，未记 kid | manifest 增 `key_kids`；verify 增加「归档例外清单」参数；`platform_archive_audit_logs` 增加 `key_kids` 列 | 归档域 |
| **O-3** | 是否上信封加密（DEK/KEK）或外部 KMS | 现量 <2700 行，不需要 | 维持单层 keyring；当密文行数 >10⁵ 或合规要求「密钥不离开 KMS」时再评估，届时只需换 `Seal` 内部实现（信封格式 `cw1` 已留版本位） | 架构 |
| **O-4** | 净密钥是否随 `APP_KEY` 一起留在环境 | 新方案引入 `CAIWU_SECRET_*`，与 `APP_KEY` 分离 | 迁移完成后 `APP_KEY` 仅用于「解历史迁移残留」与 `Laravel` 兼容期；**新系统不得读 `APP_KEY` 做业务加解密**。切换检查单须显式列出 | 运维 + P5 |
| **O-5** | 是否绑定行级 AAD（`table:id:column`） | 现仅 scope 级 | 插入前不知 id；可用「插入后二次封装」实现，但会破坏单事务原子性。**建议不做**，改为 scope 级 + AAD（已实现跨列搬运防护） | 安全 |
| **O-6** | `integration_plugin_bindings.secret_json`（休眠列，无读方） | 有列、有数据可能、无代码 | ETL 原样搬运并**标记为 dormant**；新系统不建模（或建为 `platform_secrets` 但无读口）；需产品确认该能力是否已废弃 | 插件域 |
| **O-7** | Laravel `previous_keys` 的实际生效语义未经实测 | `config/app.php:28-32` 已接，`.env` 未设；`vendor/` 未安装，无法读 `Illuminate/Encryption/Encrypter` 源码 | P5 前在测试环境实测三件事：① 旧 key 解密成功？② 解密后是否自动重加密（预期**否**）？③ 多 key 时试解顺序与失败异常类型。结果写入 `RUNLOG` | P5 ETL |
| **O-8** | 存量是否存在「密文被历史命令当明文重加密」的垃圾行 | `ReencryptIdCardsCommand` 靠长度猜测（:38-42），无审计留存 | ETL 前置普查（只读 SQL，见 §6.1），把可疑行清单交人工裁决 | P5 ETL |
| **O-9** | `message_configurations` 单行损坏导致整表列表 500 | `all()` :22-35 无行级隔离 | 新实现在仓储层做**行级**错误隔离：`each` 返回 `{revision, state, configurations}`，坏行 `state=unreadable` | 通知域 |
| **O-10** | 列宽：`SCHEMA-DESIGN.md:534` 写的 `secret_encrypted VARBINARY(2048)` 不够 | `web_session_cookie` 允许 4000 字符（`UpstreamBindingWriter.php:48-52`） | 改为 `VARBINARY(8192)`；JSON 汇总类用 `MEDIUMBLOB`。**必须在 SCHEMA-DESIGN 定稿前改** | P1 schema |

### 6.1 只读普查 SQL（迁移前必跑，结果入 RUNBOOK）

```sql
-- ① 哪些敏感键真的存在密文（Setting 的 7 个键）
SELECT group_key, item_key,
       CASE WHEN item_value IS NULL THEN 'null'
            WHEN item_value = '' THEN 'empty'
            WHEN item_value LIKE 'enc:%' THEN 'enc'
            ELSE 'plain?' END AS state,
       COUNT(*) AS n
FROM settings
WHERE item_key IN ('verification_key','email_password','sms_access_key',
                   'sms_secret_key','geetest_captcha_key',
                   'alipay_private_key','alipay_public_key')
GROUP BY group_key, item_key, state;

-- ② 三表三列的「密文 vs 明文」分布（粗略，精判需应用层校验）
SELECT 'users' t, COUNT(*) n FROM users WHERE id_card <> '' AND id_card NOT LIKE '{%'
UNION ALL SELECT 'verification_histories', COUNT(*) FROM verification_histories WHERE id_card <> ''
UNION ALL SELECT 'sms_message_recipients', COUNT(*) FROM sms_message_recipients WHERE recipient <> '';

-- ③ 空串密文 = 违反 S1，必须为 0
SELECT COUNT(*) FROM admin_users      WHERE mfa_secret IS NOT NULL AND mfa_secret = ''
UNION ALL SELECT COUNT(*) FROM api_keys WHERE secret_ciphertext = ''
UNION ALL SELECT COUNT(*) FROM message_deliveries WHERE payload_encrypted = ''
UNION ALL SELECT COUNT(*) FROM message_configurations WHERE configuration_encrypted = '';

-- ④ provision_data 里 connection_secret 的覆盖情况
SELECT COUNT(*) total,
       SUM(JSON_EXTRACT(provision_data,'$.connection_secret') IS NOT NULL) has_secret
FROM services WHERE provision_data IS NOT NULL;

-- ⑤ 明文凭据旁路（D4 的源头）：provision_data 里是否有 password/hostname 明文
SELECT COUNT(*) FROM services
WHERE JSON_EXTRACT(provision_data,'$.password') IS NOT NULL
   OR JSON_EXTRACT(provision_data,'$.connection.password') IS NOT NULL;
```

---

## 7. 落地顺序与文档联动

### 7.1 建议任务包切分（每包 ≤400 行 diff）

| 包 | 内容 | 依赖 |
| --- | --- | --- |
| E1 | `internal/platform/secret`：格式、Keyring、哨兵错误、`Require/Optional`、单元测试（含 kid/格式/损坏/AAD 四类） | — |
| E2 | `platform_secrets` 迁移 + 仓储 + 三态 API 契约（`secret_state`） | E1 |
| E3 | 逐域接入（identity：mfa/api_keys → plugin → upstream → provisioning → notification → sms），每域一包 | E2 |
| E4 | `crypto:verify` + `crypto:rewrap` + 指标 + `/readyz` checker + 管理端 `/admin/crypto-health` | E2 |
| E5 | P5 ETL 加密列专项（按 §2.9 判据，逐列审计） | E3、E4 |

### 7.2 需要主会话更新的文档（**本设计不改这些文件**）

| 文件 | 需要的修改 |
| --- | --- |
| `docs/SCHEMA-DESIGN.md` | §0 原则 6 增补三态与 `cw1` 格式；§4.3 的 `VARBINARY(2048)` → `8192`（O-10）；新增 `platform_secrets` 定义 |
| `docs/MIGRATION-MAP.md` | §13.2 规则 5 增补 §2.9 的六条判据与「禁止把解不开的当明文」 |
| `docs/ARCHIVE-STRATEGY.md` | R-23 行增补 manifest `key_kids`（O-2） |
| `docs/ENGINEERING.md` | §10 不变量 6 增补「未配置 vs 不可读必须是两个状态」 |
| `docs/DECISIONS.md` | 新增 ADR：单层 keyring、不引入信封/KMS（O-3 的裁决） |
| `docs/ASSUMPTIONS.md` | 登记 O-1（专用 hash key）、O-7（previous_keys 未实测） |
| `docs/QUEUE.md` | `P1-ENCRYPTED-SECRETS` 状态与 E1~E5 拆分（由主会话统一改） |

### 7.3 验收判据（可执行、可证伪）

1. `grep -rn "Crypt::decryptString" reconstruction/` **零命中**（新系统不依赖 Laravel）。
2. `grep -rniE "return \\[\\]|return \"\"|return nil" reconstruction/internal/**/secret*` **零命中**（无零值退化）。
3. 单测覆盖：`absent / present / unknown_kid / corrupt / format / aad_mismatch / empty` 七态，每态一条。
4. D1~D4 各有回归测试：构造「读失败」，断言**写回被中止**且库中原密文不变。
5. `crypto:verify --scope=all` 在迁移后的库上输出 `corrupt=0 & kid_missing=0`，且**逐 scope 行数**与 §1.6 上界相符（差异需解释）。
6. 轮换演练一次（测试环境）：`v1→v2` 全流程，`crypto:verify --require-kid=v2` 为 0；回滚 `ACTIVE_KID=v1` 后业务不中断。
