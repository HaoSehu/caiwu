<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 全局单价（按量计费）。
 *
 * 单价 0 是合法值但语义特殊：它会让 precheckQuota 判为「未定价」并拒绝按量发送
 * （而不是免费发送）。运营应避免把全局价配 0，除非刻意关闭按量计费。
 */
class UpdateSmsPricingRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'default_unit_price_cents' => ['required', 'integer', 'min:0', 'max:100000'],
            'tiers' => ['sometimes', 'array'],
            'tiers.*.min_count' => ['required_with:tiers', 'integer', 'min:0'],
            'tiers.*.unit_price_cents' => ['required_with:tiers', 'integer', 'min:0', 'max:100000'],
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
            'default_unit_price_cents' => (int) $validated['default_unit_price_cents'],
            'tiers' => (array) ($validated['tiers'] ?? []),
        ];
    }
}
