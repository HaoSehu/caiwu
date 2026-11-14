<?php

declare(strict_types=1);

namespace App\Http\Requests\Open\V1;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Models\SmsMessage;
use App\Services\Sms\SmsSendService;

/**
 * 开放 API 发送短信。
 *
 * 单次最多 1000 个号码（对齐参考文档）。上限在 FormRequest 与服务层各拦一次：
 * FormRequest 只保护 HTTP 入口，服务层保护所有调用方。
 *
 * 刻意不支持 `content` 之外的富字段（如 `template_id` 直传上游）：
 * stay33 是正文直发、没有运营商模板库，透传会让客户以为改模板编号就能换文案。
 *
 * 例外是 `template_id`：它指向**本平台**的模板实体（租户模板 / 平台免审核模板），
 * 正文由平台从模板渲染，不会透传成上游模板编号。
 */
class SendSmsRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'phones' => ['required'],
            'content' => ['nullable', 'string', 'max:2000'],
            'template_id' => ['nullable', 'integer', 'min:1'],
            'template_code' => ['nullable', 'string', 'max:32'],
            'variables' => ['nullable', 'array'],
            'signature_id' => ['nullable', 'integer', 'min:1'],
            'signature_name' => ['nullable', 'string', 'max:64'],
            'channel_id' => ['nullable', 'integer', 'min:1'],
            'request_key' => ['required', 'string', 'min:8', 'max:128'],
            'page_size' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    public function withValidator($validator): void
    {
        $validator->after(function ($validator): void {
            $phones = $this->input('phones');

            if (is_array($phones) && count($phones) > SmsSendService::OPEN_API_MAX_PHONES) {
                $validator->errors()->add('phones', '单次最多 '.SmsSendService::OPEN_API_MAX_PHONES.' 个号码');

                return;
            }

            if (is_string($phones) && $phones !== '') {
                $separated = preg_split('/[\s,，;；]+/u', trim($phones)) ?: [];
                if (count($separated) > SmsSendService::OPEN_API_MAX_PHONES) {
                    $validator->errors()->add('phones', '单次最多 '.SmsSendService::OPEN_API_MAX_PHONES.' 个号码');
                }
            }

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
    public function payload(int $apiKeyId): array
    {
        $validated = $this->validated();

        return [
            'phones' => $validated['phones'],
            'content' => (string) ($validated['content'] ?? ''),
            'template_id' => isset($validated['template_id']) ? (int) $validated['template_id'] : null,
            'template_code' => (string) ($validated['template_code'] ?? ''),
            'variables' => (array) ($validated['variables'] ?? []),
            'signature_id' => isset($validated['signature_id']) ? (int) $validated['signature_id'] : null,
            'signature_name' => isset($validated['signature_name']) ? (string) $validated['signature_name'] : null,
            'channel_id' => isset($validated['channel_id']) ? (int) $validated['channel_id'] : null,
            // 幂等键沿用开放 API 的 request_key 命名，与其它开放接口一致
            'idempotency_key' => (string) $validated['request_key'],
            'source' => SmsMessage::SOURCE_OPEN_API,
            'api_key_id' => $apiKeyId,
            'ip_address' => (string) $this->ip(),
        ];
    }
}
