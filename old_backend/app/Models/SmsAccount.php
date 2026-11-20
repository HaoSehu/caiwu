<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 租户短信账户（与 users 1:1）。
 *
 * 承载三件与「租户级」有关的状态，避免每条发送都去读全局设置：
 * 1. 计费开关（payg_enabled / billing_status / 单价规则绑定）；
 * 2. 防刷配置（四个上限 + 总开关，0 表示不限）；
 * 3. 智能检查（开关、观察期截止、租户阈值覆盖）与告警邮箱。
 *
 * 观察期在首次开通时按当时全局值固化成 observation_until，之后管理端调整
 * 全局观察天数不追溯——否则已开通租户会突然开始或突然不再告警。
 *
 * @property int $id
 * @property int $user_id
 * @property string $status
 * @property bool $payg_enabled
 * @property string $billing_status
 * @property int|null $pricing_rule_id
 * @property bool $allow_channel_choice
 * @property bool|null $allow_template_submit
 * @property Carbon|null $observation_until
 * @property string $notify_email
 * @property int $anti_abuse_interval_seconds
 * @property int $anti_abuse_phone_hour_limit
 * @property int $anti_abuse_phone_day_limit
 * @property int $anti_abuse_account_day_limit
 * @property bool $anti_abuse_enabled
 * @property bool $smart_check_enabled
 * @property array<string, mixed>|null $smart_check_overrides_json
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsAccount extends Model
{
    public const STATUS_ACTIVE = 'active';

    public const STATUS_SUSPENDED = 'suspended';

    public const BILLING_OK = 'ok';

    public const BILLING_INSUFFICIENT = 'insufficient';

    protected $fillable = [
        'user_id',
        'status',
        'payg_enabled',
        'billing_status',
        'pricing_rule_id',
        'allow_channel_choice',
        'allow_template_submit',
        'observation_until',
        'notify_email',
        'anti_abuse_interval_seconds',
        'anti_abuse_phone_hour_limit',
        'anti_abuse_phone_day_limit',
        'anti_abuse_account_day_limit',
        'anti_abuse_enabled',
        'smart_check_enabled',
        'smart_check_overrides_json',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'payg_enabled' => 'boolean',
            'pricing_rule_id' => 'integer',
            'allow_channel_choice' => 'boolean',
            'allow_template_submit' => 'boolean',
            'observation_until' => 'datetime',
            'anti_abuse_interval_seconds' => 'integer',
            'anti_abuse_phone_hour_limit' => 'integer',
            'anti_abuse_phone_day_limit' => 'integer',
            'anti_abuse_account_day_limit' => 'integer',
            'anti_abuse_enabled' => 'boolean',
            'smart_check_enabled' => 'boolean',
            'smart_check_overrides_json' => 'array',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    public function pricingRule(): BelongsTo
    {
        return $this->belongsTo(SmsPricingRule::class, 'pricing_rule_id');
    }

    /**
     * 是否仍在观察期（观察期内智能检查只记录不告警）。
     */
    public function inObservationWindow(): bool
    {
        $until = $this->observation_until;

        return $until !== null && $until->isFuture();
    }

    /**
     * 有效告警邮箱：租户自定义优先，空则由调用方回落到账号邮箱。
     */
    public function alertEmail(): string
    {
        return trim((string) ($this->notify_email ?? ''));
    }
}
