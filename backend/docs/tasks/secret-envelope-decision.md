# 待裁决：`platform_secrets` 的 cw1 信封格式

**状态**：已裁决 —— **cw1 = Laravel `Crypt::encryptString` 格式**
**建立**：2026-11-22

## 裁决结果（2026-11-22）

`sms` 域的通道凭据写入（`cmd/adapter/sms_admin_write.go`）已经给出了答案：

> 与 `LaravelCryptCipher` 逐字节相同：Laravel `Crypt::encryptString` 的
> AES-256-CBC + HMAC-SHA256 信封。
> `key_id` 写 `laravel-crypt`：本实现只有一个密钥来源（`APP_KEY`），
> 没有 keyring 的密钥标识概念。

**结论：cw1 就是 Laravel 格式，"cw1" 是这套信封在 Go 侧的命名，
不是一个独立的加密方案。**

因此：
- 不需要新实现任何加密代码；
- `apauth.CryptDecrypter`（解密）与 `adapter.LaravelCryptCipher`（加解密）
  可直接用于 `platform_secrets`；
- `key_id` 列填常量 `laravel-crypt`，它表达「这一行用哪种信封」，
  而不是「用哪把具体密钥」。

## 原始问题（保留作背景）

`platform_secrets.ciphertext` 列注释写的是「cw1 信封」，但全仓没有 cw1 的实现代码：


## 影响范围

| 依赖方 | 用途 | 当前状态 |
| --- | --- | --- |
| `identity` API 密钥创建 | 加密 secret 落 `identity_api_keys.secret_ciphertext` | 端点返回「未实现」 |
| `settings` 密钥字段 | 写入 `platform_secrets` | 复用 `LaravelCryptCipher`，**格式可能不匹配** |
| `plugincall` 插件凭据 | 读 `platform_secrets` 解密后放进 Authorization 头 | 只有接口，无解析器 |
| `integration_plugins` 配置 | `secret_json` 加密 | 写入被拒（422） |

## 已有的两套加密

Go 侧目前已实现：

1. **`apauth.CryptDecrypter`** — Laravel `Crypt::encryptString`（AES-256-CBC + HMAC，base64 JSON 信封）
   用于 `identity_api_keys.secret_ciphertext`，**已用真实 Laravel 生成的向量验证兼容**。

2. **`adapter.LaravelCryptCipher`** — 同一算法的加解密，用于 MFA 的 TOTP 密钥。

两者都是 **Laravel 格式**，不是 cw1。

## 已答的三件事（原裁决清单）

### 1. cw1 是什么格式？→ **已答：Laravel 格式**

可能的答案：

- **a) 就是 Laravel 格式**（`cw1` 只是给这个信封起的名字，"caiwu v1"）→ 那么 `LaravelCryptCipher` 直接可用，只需改名/加注释
- **b) 一套新的自研格式**（如 `cw1:<keyid>:<nonce>:<ciphertext>:<tag>`）→ 需要完整规格
- **c) 从 Laravel 旧格式演进**（如加 key_id 字段以支持轮换）→ 需要迁移方案

**判定方式**：查库里现有 `platform_secrets` 行，看 `ciphertext` 的实际字节形态：

```sql
SELECT id, scope, owner_kind, secret_name, key_id,
       LENGTH(ciphertext) AS len,
       LEFT(HEX(ciphertext), 64) AS head_hex
FROM platform_secrets
LIMIT 5;
```

- 若 `head_hex` 解出来是 `{`（base64 解码后是 JSON）→ 是 Laravel 格式
- 若以 `cw1` 的 ASCII 开头（`637731`）→ 是自研格式

**当前无法执行**：需要连生产库，而 `CLAUDE.md` 禁止。

### 2. `key_id` 列怎么来的？→ **已答：填常量 `laravel-crypt`**

`platform_secrets.key_id` 注释说「冗余自信封，供普查与索引」。这说明**信封里本身带 key_id**——

- Laravel 格式**没有** key_id 概念（靠 `APP_PREVIOUS_KEYS` 逐个试）
- 所以 cw1 很可能**不是**纯 Laravel 格式，或者是扩展版

### 3. 轮换策略 → **已答：`APP_PREVIOUS_KEYS` 逐个试**

- Laravel 方式：`APP_PREVIOUS_KEYS` 逗号分隔，解密时逐个试
- cw1 若有 key_id：可按 key_id 直接选密钥，效率更高但要维护密钥表

## `plugincall` 的凭据解析器（现在可以实现了）

`internal/platform/plugincall` 已经把凭据解析抽象成接口：

```go
type SecretResolver interface {
    Resolve(ctx context.Context, pluginID uint64) (string, error)
}
```

装配时传一个**明确拒绝**的实现：

```go
type unwiredSecretResolver struct{}
func (unwiredSecretResolver) Resolve(context.Context, uint64) (string, error) {
    return "", fmt.Errorf("%w: platform_secrets 的 cw1 信封格式待裁决（见 docs/tasks/secret-envelope-decision.md）",
        plugincall.ErrCredentialUnavailable)
}
```

这样 `plugincall` 可以独立工作（测试用 stub resolver），生产装配在裁决前明确报错而不是静默发无凭据请求。

## 建议的裁决顺序

1. 用只读账号执行上面那条 SQL，确认 `ciphertext` 的字节形态
2. 若确认是 Laravel 格式 → 直接把 `LaravelCryptCipher` 接上，删掉本文档
3. 若是自研格式 → 让 cw1 的原始实现方提供规格（加解密代码或测试向量）
