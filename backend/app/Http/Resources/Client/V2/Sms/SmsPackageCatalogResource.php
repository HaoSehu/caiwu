<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsPackageSku;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 可购买货架项（用户端 / 官网 / 管理端共用）。
 *
 * 价格取自 SKU 自身的 price_cents：短信是独立售卖域，不借商品 pricing。
 * 未配置有效售价的货架项仍会返回（管理端要能看到并修正），
 * 但 purchasable=false，客户端据此禁用下单入口。
 *
 * @property SmsPackageSku $resource
 */
class SmsPackageCatalogResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $sku = $this->resource;
        $priceCents = (int) $sku->price_cents;

        return [
            'id' => (int) $sku->id,
            'code' => (string) $sku->code,
            'name' => (string) $sku->name,
            'count' => (int) $sku->count,
            'valid_days' => (int) $sku->valid_days,
            'price' => number_format($priceCents / 100, 2, '.', ''),
            'price_cents' => $priceCents,
            'description' => (string) $sku->description,
            // 管理端编辑表单需要回填排序；对外展示也能据此复现货架顺序
            'sort_order' => (int) $sku->sort_order,
            'status' => (bool) $sku->status,
            // 上架且有正价才可购买；缺价时前端禁用按钮而不是让用户点到下单才失败
            'purchasable' => $sku->isPurchasable(),
            // 单条成本（分），供运营比价；除不尽时向下取整
            'unit_price_cents' => (int) $sku->count > 0 ? (int) floor($priceCents / (int) $sku->count) : 0,
        ];
    }
}
