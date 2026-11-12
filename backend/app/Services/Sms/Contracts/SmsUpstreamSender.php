<?php

declare(strict_types=1);

namespace App\Services\Sms\Contracts;

use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\Data\SmsSendResult;

/**
 * 售卖链路的短信发送上游。
 *
 * 刻意比 {@see SmsDriver} 窄：只有 `sendMessage`。售卖批次不该拿到
 * 「发平台验证码」「查验证码文案」这类通知能力——那是 sms 域驱动的事，
 * 让售卖链路看得见它们，就等于允许售卖入口走平台通知通道（不计费）。
 *
 * 实现方按通道 `provider_key` 解析，一条通道对应一个上游。
 */
interface SmsUpstreamSender
{
    /**
     * 上游标识（= 通道 provider_key）。
     */
    public function key(): string;

    /**
     * 展示名称，用于错误提示与审计。
     */
    public function label(): string;

    public function sendMessage(SmsMessageRequest $request): SmsSendResult;
}
