<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 防刷命中记录（拦截型规则的证据）。
 *
 * 一个号码命中「间隔/小时/天」或账号命中「每日上限」时写一行，
 * 用于用户端解释「为什么这条被拦」，也是智能检查 quota_blocked 规则的输入。
 *
 * @property int $id
 * @property int $user_id
 * @property int|null $batch_id
 * @property string $scope
 * @property string $rule_code
 * @property string $recipient_hash
 * @property string $recipient_masked
 * @property int $limit_value
 * @property int $current_value
 * @property Carbon $hit_at
 */
class SmsGuardEvent extends Model
{
    public const RULE_INTERVAL = 'abuse_interval';

    public const RULE_PHONE_HOUR = 'abuse_phone_hour';

    public const RULE_PHONE_DAY = 'abuse_phone_day';

    public const RULE_ACCOUNT_DAY = 'abuse_account_day';

    public const SCOPE_PHONE = 'phone';

    public const SCOPE_ACCOUNT = 'account';

    public $timestamps = false;

    protected $fillable = [
        'user_id',
        'batch_id',
        'scope',
        'rule_code',
        'recipient_hash',
        'recipient_masked',
        'limit_value',
        'current_value',
        'hit_at',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'batch_id' => 'integer',
            'limit_value' => 'integer',
            'current_value' => 'integer',
            'hit_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    public function batch(): BelongsTo
    {
        return $this->belongsTo(SmsMessage::class, 'batch_id');
    }
}
