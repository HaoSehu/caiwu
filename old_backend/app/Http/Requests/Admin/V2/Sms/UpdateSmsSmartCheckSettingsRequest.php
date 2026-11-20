<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 智能检查全局配置（平台默认阈值 + 观察期 + 告警冷却）。
 *
 * 观察期只能 0–90 天：0 表示不设观察期（新账号首次发送就可能告警），
 * 90 天以上等于长期不告警，失去意义。
 */
class UpdateSmsSmartCheckSettingsRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'observation_days' => ['required', 'integer', 'min:0', 'max:90'],
            'cooldown_hours' => ['sometimes', 'integer', 'min:1', 'max:168'],
            'rules' => ['sometimes', 'array'],
            'rules.*.threshold' => ['sometimes', 'integer', 'min:1', 'max:1000000'],
            'rules.*.multiplier' => ['sometimes', 'integer', 'min:0', 'max:100'],
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();

        return [
            'observation_days' => (int) $validated['observation_days'],
            'cooldown_hours' => (int) ($validated['cooldown_hours'] ?? 24),
            'rules' => (array) ($validated['rules'] ?? []),
        ];
    }
}
