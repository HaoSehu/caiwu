<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 短信按量单价规则（全局阶梯 / 租户专属）。
 *
 * 结算时按「租户专属 > 全局阶梯（按 min_count 命中）> 系统默认」取值，
 * 并把命中的单价快照进 sms_messages.unit_price_cents——改价不影响历史。
 *
 * @property int $id
 * @property string $scope
 * @property int|null $user_id
 * @property int $min_count
 * @property int $unit_price_cents
 * @property string $currency
 * @property Carbon|null $effective_from
 * @property Carbon|null $effective_to
 * @property bool $status
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsPricingRule extends Model
{
    public const SCOPE_GLOBAL = 'global';

    public const SCOPE_TENANT = 'tenant';

    protected $fillable = [
        'scope',
        'user_id',
        'min_count',
        'unit_price_cents',
        'currency',
        'effective_from',
        'effective_to',
        'status',
    ];

    protected function casts(): array
    {
        return [
            'scope' => 'string',
            'user_id' => 'integer',
            'min_count' => 'integer',
            'unit_price_cents' => 'integer',
            'effective_from' => 'datetime',
            'effective_to' => 'datetime',
            'status' => 'boolean',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }
}
