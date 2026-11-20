<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 购买资源包：创建账单（不直接扣款，走既有账单支付链路）。
 *
 * quantity 限 1–10：短信包按份购买，放开任意数量会让「同一 SKU 一次买 999 份」
 * 这种手滑直接产生巨额待付账单。需要更大批量走管理端补录。
 */
class StoreSmsPackageOrderRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'sku_id' => ['required', 'integer', 'min:1'],
            'quantity' => ['sometimes', 'integer', 'min:1', 'max:10'],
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
            'sku_id' => (int) $validated['sku_id'],
            'quantity' => (int) ($validated['quantity'] ?? 1),
        ];
    }
}
