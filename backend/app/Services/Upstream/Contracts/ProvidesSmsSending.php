<?php

declare(strict_types=1);

namespace App\Services\Upstream\Contracts;

use App\Services\Integrations\Plugins\Adapters\PluginUpstreamSmsDriver;
use App\Services\Sms\SmsUpstreamResolver;

/**
 * 短信售卖上游能力（marker interface）。
 *
 * 与 `ProvidesProvisioning` 同一范式：契约只声明「这个上游能承接售卖短信的发送」，
 * 具体调用由平台侧适配器完成——上游插件的方法需要凭据，而凭据由平台按插件配置解析，
 * 不能要求插件自己持有。因此真正的发送入口是
 * {@see PluginUpstreamSmsDriver}。
 *
 * 语义边界（重要）：
 * - 本能力只服务**对外售卖的短信**（`SmsSendService` 的发送链路，按通道 provider_key 解析）；
 * - 平台自身通知短信（验证码、工单提醒）只走 `sms` 域的 `SmsDriver`（`SmsDriverManager`）。
 *   两套上游互不代替：售卖上游不会劫持平台通知，平台通知也不会被当成售卖货源。
 *
 * 实现方必须在清单 `info.capabilities` 里声明本接口，才会被
 * {@see SmsUpstreamResolver} 识别为可用的售卖上游。
 *
 * @method array sendMessage(array $payload) 发送单条短信（payload: phone/content/options）
 */
interface ProvidesSmsSending {}
