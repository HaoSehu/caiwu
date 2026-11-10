# MC云短信 插件

该插件把 MC云短信 接入 Caiwu 的 `sms` 能力域，slug 为 `stay33`、plugin_key 为 `stay33`。插件对接 **MCloud v10 开放 API**（`https://api.freescdn.com/api/v1/sms/send`），契约依据官方开发文档 [freescdn.com/api-docs?id=99](https://freescdn.com/api-docs?id=99&product=25)。

## 目录结构

```text
backend/plugins/sms/stay33/
├── Stay33Plugin.php
├── lib/Stay33SmsService.php
├── lib/Stay33SmsClient.php
├── tests/Stay33SmsClientTest.php
├── tests/Stay33SmsServiceTest.php
└── config.php
```

## 配置项

标记为「加密」的字段保存后不会明文回显，留空表示保留旧值。

| 字段 | 类型 | 必填 | 加密 | 说明 |
| --- | --- | --- | --- | --- |
| `uid` | text | 否 | 否 | MCloud 账号 UID，控制台右上角显示的数字 ID 或用户 UUID。 |
| `api_key` | password | 否 | 是 | 控制台「访问控制 → API 密钥」创建。 |
| `sign_name` | text | 是 | 否 | 已通过审核的短信签名，不含外层【】。通过官方 `signature` 参数下发。 |
| `channel` | number | 否 | 否 | 发信通道 ID（`channel_id`）。留空表示由上游使用账号第一个可用通道。 |

（`username` 是旧版用户名的隐藏兼容字段，不出现在表单里。）

鉴权固定为 API Key：请求头 `X-Api-Key` + `X-Uid`，凭据不进 URL query。

## 协议要点

依据官方文档 `/sms/send`：

- 请求：`GET https://api.freescdn.com/api/v1/sms/send?phones=…&content=…&signature=…&channel_id=…`
- 鉴权：请求头 `X-Api-Key` + `X-Uid`，或 `X-Access-Key` + `X-Access-Secret`。
- 正文：**签名走 `signature` 参数**（可不带【】），插件不再往正文里拼【签名】。变量用 `${code}` 形式。
- 号码：多个用换行或英文逗号分隔。插件只剥离平台补上的大陆 `+86` 前缀，**国际号码原样保留**。
- `channel_id`：官方声明为 `int`，留空时不发送该参数，由上游选默认通道。
- 成功判定分两层：
  1. `code === 0` 表示接口调用成功（其余为业务失败，错误码见官方文档 1001/1002/1003/1009/3001 等）；
  2. `data.success` / `failed` / `blocked` 才是个体投递结果 —— 全部被拦截（`success:0`）或部分失败都会按失败上报，不会记成发送成功。
- 回执号取 `data.message_id`。

## 模板与签名

MC Cloud 按正文 API 直发，**模板只在本地使用，不向服务商提交审核**。模板参数在发送时本地替换：

- 验证码文案（插件自有模板）支持参考包的 `@var(name)` 与平台 `${name}` / `{{name}}` / `{name}`；
- 普通短信正文已由平台渲染 `{}` / `{{}}`，插件补处理 `@var(name)` 与 `${name}`，避免插件模板语法残留；
- 变量来自 `options.template_variables`；验证码场景自动带 `code` / `min` / `expire_minutes`；
- 已知变量替换为实际值，未知 `@var(...)` 按参考插件语义清空，避免占位语法原样发给用户。

| action | 实现 | 说明 |
| --- | --- | --- |
| `sms.templates.defaults` | 本地种子 | 20 条默认模板，`@var()` 在导入时翻译为 `${var}` |
| `sms.templates.push` | 本地登记 | 返回 `local-` 前缀的稳定模板号与 `approved`，不调用服务商 |
| `sms.templates.update` | 本地登记 | 保留传入模板号并标记 `approved` |
| `sms.templates.status` | 本地 | 恒为 `approved`，本地模板没有审核流转 |
| `sms.templates.pull` | 本地 | 空列表（文本通道没有运营商模板库） |
| `sms.templates.delete` | 本地 | 仅移除本地映射，不删运营商侧 |
| `sms.fetch_signs` | `GET /sms/signatures` | 查询账号签名及审核状态 |
| `sms.verify_code_template` | 本地内置 | 按场景下发验证码文案 |

管理端「消息配置 → 从插件拉取模板」仍可用：它读取 `sms.verify_code_template` 的内置文案，写回对应业务模板正文（`${code}` / `${min}` 转成系统 `{code}` / `{min}` 语法），实现短信模板内容替换，与运营商审核无关。集成插件页的「预置短信模板」为只读清单，不再提供提交审核入口。

## 能力边界

插件只负责第三方协议适配与协议级错误翻译；订单、账单、服务状态、审计日志、限流与幂等仍由平台服务层负责。
