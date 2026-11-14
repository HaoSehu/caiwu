<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\HasMany;

/**
 * 短信资源包货架项。
 *
 * 短信是独立售卖域：价格（price_cents）、条数、有效期全部自持，
 * 与商品体系无任何关联——货架项不是商品，也不产生商品行。
 *
 * 早期实现曾把货架绑到 product_type=sms 的商品上借价格，但 8 个业务类型里没有 sms，
 * 且会让商品目录混进非资源品；已解耦并删除 product_id 列（000007→000009）。
 *
 * @property int $price_cents 售价（分）
 */
class SmsPackageSku extends Model
{
    /** 单价上限（分）：与发票金额字段的量级一致，防止误填天文数字 */
    public const MAX_PRICE_CENTS = 99999999;

    protected $fillable = [
        'code',
        'name',
        'count',
        'valid_days',
        'price_cents',
        'status',
        'sort_order',
        'description',
    ];

    protected function casts(): array
    {
        return [
            'count' => 'integer',
            'valid_days' => 'integer',
            'price_cents' => 'integer',
            'status' => 'boolean',
            'sort_order' => 'integer',
        ];
    }

    public function packs(): HasMany
    {
        return $this->hasMany(SmsResourcePack::class, 'sku_id');
    }

    /** 售价（元）：对外展示与账单金额都用它。 */
    public function priceYuan(): float
    {
        return round(((int) $this->price_cents) / 100, 2);
    }

    /** 已配置有效售价才可售卖。 */
    public function isPurchasable(): bool
    {
        return (bool) $this->status && (int) $this->price_cents > 0;
    }
}
