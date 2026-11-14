# MC 云短信（售卖）插件

把 MC 云短信接入 Caiwu 的**售卖**链路，作为「短信商品的上游货源」。
slug / plugin_key / provider_key 均为 `mcloud`，协议依据上游 MC 云开放 API
（`https://api.freescdn.com/api/v1/sms/send`，官方文档 <https://freescdn.com/api-docs?id=99&product=25>）。

## 所属域：`upstream`（上游开通）

本插件是 **upstream 域**插件，不是 sms 域驱动。这是本模块最核心的边界：

| | `plugins/sms/*`（stay33 / aliyun） | `plugins/servers/mcloud`（本插件） |
| --- | --- | --- |
| 域 | `sms` | `upstream` |
| 用途 | **平台自身通知短信**（验证码、工单提醒） | **对外售卖的短信**（按条计费） |
| 解析入口 | `SmsDriverManager::resolve()`，全局唯一驱动位 | `SmsUpstreamResolver`，按**通道 provider_key** 解析 |
| 管理端分类 | 集成插件 → 短信发送 | 集成插件 → 上游开通 |
| 能力声明 | `message` / `verify_code` | `ProvidesSmsSending::class` |

两条链路完全独立，因此：

- **可与 stay33 同时启用**（`upstream` 不是单启用域）；
- **启用本插件不会改变平台通知短信走哪家**；
- 平台通知短信的验证码/模板动作**不在本插件内**，调用会返回 `unsupported`。

## 目录结构

```text
backend/plugins/servers/mcloud/
├── config.php                  # 清单 + 配置表单
├── MccloudPlugin.php           # 入口（继承服务层）
├── lib/MccloudSmsClient.php    # 上游 HTTP 协议
├── lib/MccloudSmsService.php   # action 分派与结果整形
├── tests/MccloudSmsClientTest.php
└── tests/MccloudSmsServiceTest.php
```

## 配置项

| 字段 | 必填 | 加密 | 说明 |
| --- | --- | --- | --- |
| `uid` | 是 | 否 | MC 云账号 UID（控制台右上角） |
| `api_key` | 是 | 是 | 「访问控制 → API 密钥」创建；已配置时不回显 |
| `batch_enabled` | 否 | 否 | **批量开关，默认关闭** |
| `batch_chunk_size` | 否 | 否 | 批量每片号码数，默认 100 |

> 签名与发信通道**不是插件配置项**。售卖链路每次发送都由平台下发：
> 签名取租户签名（`SmsSignature`），通道取平台通道的 `provider_channel_id`。
> 插件不再保存默认值，避免升级后库里残留的旧默认值盖过平台下发值。
>
> **端点、超时、TLS 也不是插件配置项**（与 ZJMF 财务接口同一口径）：发送端点固定为
> 官方 `https://api.freescdn.com/api/v1/sms/send`，超时固定 10 秒，TLS 校验策略读系统
> 配置 `idc.sms.ssl_verify` / `idc.sms.ca_bundle`（与 stay33、aliyun 同源），
> 插件表单里改不了出站目标。`idc.sms.ca_bundle` 必须是**绝对路径且可读的 PEM**：
> `is_file()` 按 PHP 进程工作目录解析相对路径，路径无效时只会退回系统证书链并告警。

## action 契约

`execute(array $request): array`，`$request` 含 `action` / `payload` / `config` / `context`。

| action | 用途 | 出参要点 |
| --- | --- | --- |
| `sms.send_message` | 单号发送（售卖链路入口） | `data.status='success'` 或 `data.request_id` 非空即受理 |
| `sms.send_batch` | 批量发送（开关打开时由售卖侧直调） | `data.raw.results[]` 逐号结果，含 `uncertain` |
| `sms.fetch_signs` | 上游签名列表（含审核状态与驳回原因） | `data.signs[]{id,name,status,status_text,reason,carrier_ok}` |
| `sms.apply_sign` | 提交/修改签名审核（租户提交签名时直传上游，缺省落到通道 #1） | `data.provider_sign_id/provider_status/provider_status_text` |
| `sms.fetch_templates` | 上游模板列表（含审核状态与驳回原因） | `data.templates[]{id,name,scene,status,status_text,content,reason}` |
| `sms.apply_template` | 提交/修改模板审核（租户提交模板时直传上游） | `data.provider_template_id/provider_status/provider_status_text` |
| `sms.channels` | 上游通道 | `data.available` + `data.channels[]` |
| `sms.balance` | 上游剩余条数 | `data.available` + `data.balance`（取 `remaining`） |
| `sms.account_info` | 上面三项聚合 | 含 `data.unavailable[]` |
| 其它（验证码 / `sms.templates.*` / `sms.test`） | **显式 unsupported** | 验证码与平台通知模板属于 sms 域驱动；`sms.test` 已移除，通道连通性改走「短信 → 通道」 |

## 协议要点

- 发送端点固定为 `GET https://api.freescdn.com/api/v1/sms/send`（代码常量，不可配置），参数走 query；
- 鉴权走请求头 `X-Api-Key` + `X-Uid`，**凭据不进 URL**（避免进上游与代理日志）；
- 号码 `phones`（换行或英文逗号分隔），只剥大陆 `+86/0086/86` 前缀，国际号码原样保留；
- 正文 `content`，变量 `${code}`；签名走 `signature` 参数（可不带【】），
  **只从调用方 options 取**，没有插件级默认值；
- `channel_id` 为 int，空值不发送（否则会被当成通道 0），同样只从 options 取；
- 响应 `{code, message, data:{total, success, failed, blocked[], blocked_count, consumed, message_id}}`；
- **成功判定分两层**：`code===0` 只是接口调用成功；`data.success` 才是受理数。
  全部被拦截时仍是 `code=0`，不能记成功；
- 传输层失败（连接/超时/非 2xx）**直接判失败、不切备端点、不重试**；业务失败同样不重试，避免重复发送。

## 批量发送与「不确定」

上游是否返回可定位到号码的逐号明细**未经本机验证**（官方文档在本机被网络策略阻断）。
因此：

- 批量开关默认关闭，关闭时售卖链路逐号调用，结果 100% 精确；
- 打开后按 `batch_chunk_size` 分片串行请求；
- 上游给了逐号数组 → 直接采用，`uncertain=false`；
- 没给 → 按 `success/failed/blocked` 计数按号码顺序均摊，**每个号码标 `uncertain=true`**，
  由售卖侧决定记账口径。

## 未核实的端点

`sms.channels` 与 `sms.balance` 的端点（`GET /sms/channels`、`GET /sms/balance`）
未经官方文档核实。两者都做成**优雅降级**：不可用时返回 `available=false` 且 action 本身仍 `success`，
管理端据此回落到「手工登记通道」与「不展示余额」，不报错。

待官方文档可访问后按下表订正：

- [ ] 通道列表端点与字段
- [ ] 账户余额端点与字段
- [ ] 批量请求是否返回逐号明细（决定批量开关能否默认打开）
- [ ] `data.message_id` 是批次号还是号码级回执

## 启用步骤（破坏性重构后的新流程）

1. 管理端「集成插件 → **上游开通**」扫描 → 安装 `mcloud` → 填写 `uid` / `api_key`。
2. 管理端「短信 → 通道」新建通道，`provider_key` 填 `mcloud`。
   **通道是必需的**：没有可用通道，售卖发送直接 42207，不会让上游用默认通道兜底。
   通道连通性用「短信 → 通道」的测试发送验证，**需填写上游已审核通过的签名**。
3. 插件源码变更后必须回填 `source_hash`：管理端「扫描 → 升级」或
   `php artisan plugins:backfill-source-hash --execute`，否则运行时会因包完整性校验被阻断。
4. 签名提审已自动化：租户在控制台点「提交审核」时，平台调用 `sms.apply_sign`
   直传 MC 云（`POST /api/v1/sms/signatures`），上游结论由 `sms:sync-signatures`
   每 10 分钟（或在管理端/控制台账点「刷新状态」）回写。
   上游审核通过后 `sms_signatures.status=approved` 且 `provider_sign_id` 有值，
   售卖侧 `SmsSignature::isSendable()` 才会放行。

### 2.1.0 配置收缩

`sign_name` / `channel` / `ssl_verify` / `api_endpoint` / `backup_endpoint` / `ca_bundle` / `timeout_seconds`
七个配置项已移除：

- 签名与通道改由售卖链路按租户/通道下发，插件不再兜底；
- 端点、超时写死为代码常量；TLS 策略改读系统配置 `idc.sms.ssl_verify` / `idc.sms.ca_bundle`；
- 库里残留的旧值会在下一次保存插件配置时被自动丢弃（`PluginConfigRepository::save`
  按当前 schema 重建 `config_json`），运行期也不会再读它们。

升级后需在管理端「扫描 → 升级」同步 `manifest_hash`，并回填 `source_hash`。

### 从旧版（sms 域）升级

旧版把本插件装在 `sms` 域并声明 `sms_driver` 绑定。新版本是**破坏性变更**，不能原地升级：

1. 先卸载旧的 `sms` 域 mcloud（会级联删除其绑定与配置，凭据需重填）；
2. 按上面步骤在上游域重新安装；
3. 重建 `provider_key=mcloud` 的通道；
4. 确认 `integration_plugin_bindings` 中不再有 `domain='sms' / binding_key='sms_driver' / provider_key='mcloud'` 的残留行
   （残留会让 `SmsDriverManager` 候选首位指向不存在的驱动，连平台通知短信一起报错）。

## 测试

```bash
php artisan test --filter=Mccloud
# 或
vendor/bin/phpunit plugins/servers/mcloud/tests
```

覆盖：配置缺失前置失败、header 鉴权、签名去括号、`channel_id` 空值不发、
`code≠0`、`code=0 但全部被拦截`、部分成功、精简响应兼容、
国际号码保留、批量分片与 uncertain 标记、逐号明细优先、签名/通道/余额降级、
**库内残留的默认签名/通道/`ssl_verify` 不生效**、**端点不可被配置改写**、
以及「插件出参能被平台 `PluginUpstreamSmsDriver` 解析」的跨边界契约。
