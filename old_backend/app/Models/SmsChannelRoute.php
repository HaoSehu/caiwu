<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;

/**
 * 通道路由规则。
 *
 * 解析顺序（SmsChannelService）：租户显式选择 → 租户路由 → 全局路由 → 驱动默认。
 * user_id 为空表示全局规则；match_type=all 表示该优先级下无条件命中。
 */
class SmsChannelRoute extends Model
{
    public const MATCH_ALL = 'all';

    public const MATCH_PHONE_PREFIX = 'phone_prefix';

    public const MATCH_SIGNATURE = 'signature';

    protected $fillable = [
        'user_id',
        'channel_id',
        'priority',
        'match_type',
        'match_value',
        'status',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'channel_id' => 'integer',
            'priority' => 'integer',
            'status' => 'boolean',
        ];
    }

    public function channel(): BelongsTo
    {
        return $this->belongsTo(SmsChannel::class, 'channel_id');
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }
}
