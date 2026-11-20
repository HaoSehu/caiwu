<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 写入智能检查配置（**告警型**）。
 *
 * 关闭 enabled 只是不再发提醒，发送本身仍受防刷设置约束——
 * 两个开关语义完全不同，文档与前端文案都必须写清楚。
 */
class UpdateSmsSmartCheckRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'enabled' => ['required', 'boolean'],
            'alert_email' => ['sometimes', 'nullable', 'email', 'max:191'],
            'rules' => ['sometimes', 'array'],
            'rules.*.threshold' => ['sometimes', 'integer', 'min:1', 'max:1000000'],
            'rules.*.multiplier' => ['sometimes', 'integer', 'min:0', 'max:100'],
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();

        return [
            'enabled' => (bool) $validated['enabled'],
            'alert_email' => isset($validated['alert_email']) ? (string) $validated['alert_email'] : null,
            'rules' => (array) ($validated['rules'] ?? []),
        ];
    }
}
