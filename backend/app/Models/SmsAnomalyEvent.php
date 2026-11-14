<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 智能检查触发记录（告警型规则的证据）。
 *
 * 与 sms_guard_events 的区别不能混：防刷事件是「已拦截」，本表是「事后发现的异常，
 * 只发邮件、不改变任何发送结果」。观察期内写 suppressed，无邮箱写 no_channel。
 *
 * @property int $id
 * @property int $user_id
 * @property string $rule_code
 * @property Carbon $window_start
 * @property Carbon $window_end
 * @property int $metric_value
 * @property int $threshold
 * @property int $baseline_value
 * @property string $status
 * @property Carbon|null $email_sent_at
 * @property array<string, mixed>|null $detail_json
 * @property Carbon|null $created_at
 */
class SmsAnomalyEvent extends Model
{
    public const RULE_HOURLY_SURGE = 'hourly_surge';

    public const RULE_RECIPIENT_SURGE = 'recipient_surge';

    public const RULE_PHONE_FREQUENCY = 'phone_frequency';

    public const RULE_QUOTA_BLOCKED = 'quota_blocked';

    public const STATUS_TRIGGERED = 'triggered';

    public const STATUS_SUPPRESSED = 'suppressed';

    public const STATUS_ALERTED = 'alerted';

    public const STATUS_NO_CHANNEL = 'no_channel';

    public $timestamps = false;

    protected $fillable = [
        'user_id',
        'rule_code',
        'window_start',
        'window_end',
        'metric_value',
        'threshold',
        'baseline_value',
        'status',
        'email_sent_at',
        'detail_json',
        'created_at',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'window_start' => 'datetime',
            'window_end' => 'datetime',
            'metric_value' => 'integer',
            'threshold' => 'integer',
            'baseline_value' => 'integer',
            'email_sent_at' => 'datetime',
            'detail_json' => 'array',
            'created_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    /**
     * 规则中文名（用户端与管理端共用同一份文案，避免两处漂移）。
     */
    public static function ruleLabels(): array
    {
        return [
            self::RULE_HOURLY_SURGE => '本小时条数突增',
            self::RULE_RECIPIENT_SURGE => '接收号码数暴增',
            self::RULE_PHONE_FREQUENCY => '同一号码高频发送',
            self::RULE_QUOTA_BLOCKED => '发送被额度拦截',
        ];
    }

    public static function ruleLabel(string $ruleCode): string
    {
        return self::ruleLabels()[$ruleCode] ?? $ruleCode;
    }
}
