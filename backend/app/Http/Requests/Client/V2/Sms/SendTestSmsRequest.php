<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use App\Models\SmsMessage;
use App\Services\Sms\SmsSendService;

/**
 * 在线发送测试。
 *
 * 号码上限在这里先拦一次（10 个），服务层还会再断言一次：
 * FormRequest 只保护「从 HTTP 进来的路径」，服务层保护所有调用方
 * （定时任务、补偿脚本、未来的内部调用）。两层都要有。
 */
class SendTestSmsRequest extends ClientFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'phones' => ['required', 'array', 'min:1', 'max:'.SmsSendService::CONSOLE_TEST_MAX_PHONES],
            'phones.*' => ['required', 'string', 'max:32'],
            'content' => ['nullable', 'string', 'max:2000'],
            'template_id' => ['nullable', 'integer', 'min:1'],
            'template_code' => ['nullable', 'string', 'max:32'],
            'variables' => ['nullable', 'array'],
            'signature_id' => ['nullable', 'integer', 'min:1'],
            'signature_name' => ['nullable', 'string', 'max:64'],
            'channel_id' => ['nullable', 'integer', 'min:1'],
            'idempotency_key' => ['required', 'string', 'min:8', 'max:128'],
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    public function withValidator($validator): void
    {
        $validator->after(function ($validator): void {
            $content = trim((string) $this->input('content', ''));
            $templateCode = trim((string) $this->input('template_code', ''));
            $templateId = (int) $this->input('template_id', 0);

            if ($content === '' && $templateCode === '' && $templateId <= 0) {
                $validator->errors()->add('content', '请填写短信正文或选择模板');
            }
        });
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();

        return [
            'phones' => (array) $validated['phones'],
            'content' => (string) ($validated['content'] ?? ''),
            'template_id' => isset($validated['template_id']) ? (int) $validated['template_id'] : null,
            'template_code' => (string) ($validated['template_code'] ?? ''),
            'variables' => (array) ($validated['variables'] ?? []),
            'signature_id' => isset($validated['signature_id']) ? (int) $validated['signature_id'] : null,
            'signature_name' => isset($validated['signature_name']) ? (string) $validated['signature_name'] : null,
            'channel_id' => isset($validated['channel_id']) ? (int) $validated['channel_id'] : null,
            'idempotency_key' => (string) $validated['idempotency_key'],
            // 来源由服务端决定：客户端不能自称 open_api 来绕过 10 个号码的限制
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
            'ip_address' => (string) $this->ip(),
        ];
    }
}
