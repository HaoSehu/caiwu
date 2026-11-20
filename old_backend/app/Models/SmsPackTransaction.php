<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 资源包只增流水：type + delta_count + count_after。
 *
 * 只增不改：任意时刻都可以用「Σ delta_count」重算出 remaining_count，
 * 与包头的 remaining_count 做对账。删除/修改行会造成对账失真，故模型层拦截。
 *
 * @property int $id
 * @property int $pack_id
 * @property int $user_id
 * @property string $type
 * @property int $delta_count
 * @property int $count_after
 * @property int|null $message_id
 * @property string $operator_type
 * @property int|null $operator_id
 * @property string $remark
 * @property Carbon|null $created_at
 */
class SmsPackTransaction extends Model
{
    public const TYPE_GRANT = 'grant';

    public const TYPE_CONSUME = 'consume';

    public const TYPE_RESTORE = 'restore';

    public const TYPE_EXPIRE = 'expire';

    public const TYPE_REVOKE = 'revoke';

    public const TYPE_ADJUST = 'adjust';

    public $timestamps = false;

    protected $fillable = [
        'pack_id',
        'user_id',
        'type',
        'delta_count',
        'count_after',
        'message_id',
        'operator_type',
        'operator_id',
        'remark',
        'created_at',
    ];

    protected function casts(): array
    {
        return [
            'pack_id' => 'integer',
            'user_id' => 'integer',
            'delta_count' => 'integer',
            'count_after' => 'integer',
            'message_id' => 'integer',
            'operator_id' => 'integer',
            'created_at' => 'datetime',
        ];
    }

    protected static function booted(): void
    {
        // 流水不可变：金额类对账依赖「只增」，任何更新都视为缺陷
        static::updating(function (): void {
            throw new \RuntimeException('资源包流水不可修改');
        });
    }

    public function pack(): BelongsTo
    {
        return $this->belongsTo(SmsResourcePack::class, 'pack_id');
    }
}
