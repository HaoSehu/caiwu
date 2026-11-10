<?php

declare(strict_types=1);

namespace App\Http\Resources\Site\V2;

use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

class SiteProductTypeResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $item = is_array($this->resource) ? $this->resource : [];

        return [
            'id' => (int) ($item['id'] ?? 0),
            'value' => (string) ($item['value'] ?? ''),
            'label' => (string) ($item['label'] ?? ''),
            // 业务英文代号（cloud_server / cloud_desktop …），官网商品 URL 的类型段使用；
            // 与 product_type 分组字段、purchase-context 的 types 保持一致。
            'product_type' => (string) ($item['product_type'] ?? ''),
            'first_product_group_id' => isset($item['first_product_group_id']) ? (int) $item['first_product_group_id'] : null,
            'first_product_group_code' => (string) ($item['first_product_group_code'] ?? ''),
            'first_product_group_name' => (string) ($item['first_product_group_name'] ?? ''),
            'icon' => (string) ($item['icon'] ?? ''),
            'group_count' => (int) ($item['group_count'] ?? 0),
            'product_count' => (int) ($item['product_count'] ?? 0),
        ];
    }
}
