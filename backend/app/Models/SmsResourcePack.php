<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Database\Eloquent\Relations\HasMany;
use Illuminate\Support\Carbon;

/**
 * 租户资源包实例。
 *
 * 扣减顺序 FEFO（expires_at 最早优先，同日按 id）：让先到期的先被消耗，
 * 减少用户的过期损失。剩余条数 = total_count - used_count，过期后由
 * 定时任务把 remaining_count 归零并写 expire 流水（不退款）。
 *
 * @property int $id
 * @property int $user_id
 * @property string $package_no
 * @property int|null $sku_id
 * @property int|null $invoice_id
 * @property string $source
 * @property string $name_snapshot
 * @property int $total_count
 * @property int $used_count
 * @property int $remaining_count
 * @property int $unit_price_cents
 * @property string $status
 * @property Carbon|null $effective_at
 * @property Carbon|null $expires_at
 * @property string $remark
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsResourcePack extends Model
{
    public const STATUS_ACTIVE = 'active';

    public const STATUS_EXPIRED = 'expired';

    public const STATUS_DEPLETED = 'depleted';

    public const SOURCE_PURCHASE = 'purchase';

    public const SOURCE_ADMIN_GRANT = 'admin_grant';

    public const SOURCE_COMPENSATION = 'compensation';

    protected $fillable = [
        'user_id',
        'package_no',
        'sku_id',
        'invoice_id',
        'source',
        'name_snapshot',
        'total_count',
        'used_count',
        'remaining_count',
        'unit_price_cents',
        'status',
        'effective_at',
        'expires_at',
        'remark',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'sku_id' => 'integer',
            'invoice_id' => 'integer',
            'total_count' => 'integer',
            'used_count' => 'integer',
            'remaining_count' => 'integer',
            'unit_price_cents' => 'integer',
            'effective_at' => 'datetime',
            'expires_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    public function sku(): BelongsTo
    {
        return $this->belongsTo(SmsPackageSku::class, 'sku_id');
    }

    public function transactions(): HasMany
    {
        return $this->hasMany(SmsPackTransaction::class, 'pack_id');
    }

    /**
     * 是否可用于扣减：状态有效、已生效且未过期。
     *
     * 只判 status 不够：过期任务与结算并发时 status 可能还没被改成 expired，
     * 必须以 expires_at 为准。
     */
    public function isUsable(): bool
    {
        if ($this->status !== self::STATUS_ACTIVE) {
            return false;
        }

        if ((int) $this->remaining_count <= 0) {
            return false;
        }

        $now = now();

        return $this->effective_at === null || $this->effective_at->lessThanOrEqualTo($now)
            ? ($this->expires_at === null || $this->expires_at->greaterThan($now))
            : false;
    }
}
