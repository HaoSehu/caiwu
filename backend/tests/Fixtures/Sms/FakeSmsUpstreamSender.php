<?php

declare(strict_types=1);

namespace Tests\Fixtures\Sms;

use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\Data\SmsSendResult;

/**
 * 共享「售卖上游」替身。
 *
 * 与 {@see FakeSmsDriver} 的区别：那是 sms 域通知驱动（有 sendVerifyCode），
 * 这是售卖链路的上游（只有 sendMessage）。术语上必须分开，否则又会把
 * 「平台通知短信」和「对外售卖短信」混成一套。
 */
final class FakeSmsUpstreamSender implements SmsUpstreamSender
{
    /** @var list<SmsMessageRequest> */
    public array $messages = [];

    public function __construct(
        private readonly string $key = 'mcloud',
        private readonly string $label = '测试售卖上游',
        public ?string $failWith = null,
    ) {}

    public function key(): string
    {
        return $this->key;
    }

    public function label(): string
    {
        return $this->label;
    }

    public function sendMessage(SmsMessageRequest $request): SmsSendResult
    {
        if ($this->failWith !== null) {
            throw new \RuntimeException($this->failWith);
        }

        $this->messages[] = $request;

        return new SmsSendResult(status: 'success', requestId: 'REQ-'.substr(md5($request->phone), 0, 8));
    }
}
