<?php

declare(strict_types=1);

namespace App\Http\Resources\Admin\V2\Sms;

use App\Models\SmsAccount;
use App\Models\User;
use App\Support\AdminPrivacy;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 管理端租户短信账户列表项。
 *
 * 邮箱/昵称走 AdminPrivacy：访客角色只能看到脱敏值，
 * 与用户列表、账单列表的隐私口径保持一致（不能因为换了个页面就不脱敏）。
 */
class AdminSmsAccountResource extends JsonResource
{
    /**
     * @param  array{available_remaining?: int, expired_remaining?: int, active_pack_count?: int, month_count?: int, month_amount_cents?: int, blocked_24h?: int, last_sent_at?: ?string}  $metrics
     */
    public function __construct(
        SmsAccount $resource,
        private readonly array $metrics = [],
    ) {
        parent::__construct($resource);
    }

    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        /** @var SmsAccount $account */
        $account = $this->resource;
        $privacy = AdminPrivacy::fromRequest($request);
        $user = $account->user;

        return [
            'user_id' => (int) $account->user_id,
            'nickname' => $user instanceof User ? (string) ($user->nickname ?? '') : '',
            'email' => $user instanceof User ? $privacy->email($user->email) : '',
            'status' => (string) $account->status,
            'payg_enabled' => (bool) $account->payg_enabled,
            'billing_status' => (string) $account->billing_status,
            'available_remaining' => (int) ($this->metrics['available_remaining'] ?? 0),
            'expired_remaining' => (int) ($this->metrics['expired_remaining'] ?? 0),
            'active_pack_count' => (int) ($this->metrics['active_pack_count'] ?? 0),
            'month_count' => (int) ($this->metrics['month_count'] ?? 0),
            'month_amount_cents' => (int) ($this->metrics['month_amount_cents'] ?? 0),
            'blocked_24h' => (int) ($this->metrics['blocked_24h'] ?? 0),
            'smart_check_enabled' => (bool) $account->smart_check_enabled,
            'anti_abuse_enabled' => (bool) $account->anti_abuse_enabled,
            // null = 跟随平台「允许租户提交模板」开关
            'allow_template_submit' => $account->allow_template_submit === null
                ? null
                : (bool) $account->allow_template_submit,
            'last_sent_at' => $this->metrics['last_sent_at'] ?? null,
            'created_at' => $account->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
