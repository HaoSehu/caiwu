<?php

declare(strict_types=1);

namespace App\Http\Resources\Admin\V2\Sms;

use App\Models\SmsSignature;
use App\Models\User;
use App\Support\AdminPrivacy;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 管理端签名审核列表项（跨租户）。
 *
 * 附带「该签名所属租户还有几个可用签名」：审核员在通过前能判断
 * 通过后会不会让这个租户瞬间有多个默认签名可用。
 *
 * @property SmsSignature $resource
 */
class AdminSmsSignatureResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        /** @var SmsSignature $signature */
        $signature = $this->resource;
        $privacy = AdminPrivacy::fromRequest($request);
        $user = $signature->user;

        return [
            'id' => (int) $signature->id,
            'user_id' => (int) $signature->user_id,
            'user' => $user instanceof User ? [
                'id' => (int) $user->id,
                'nickname' => (string) ($user->nickname ?? ''),
                'email' => $privacy->email($user->email),
            ] : null,
            'name' => (string) $signature->name,
            'normalized_name' => (string) $signature->normalized_name,
            'status' => (string) $signature->status,
            'remark' => (string) $signature->remark,
            'reject_reason' => (string) $signature->reject_reason,
            'provider_sign_id' => (string) $signature->provider_sign_id,
            'provider_sign_name' => (string) $signature->provider_sign_name,
            'is_default' => (bool) $signature->is_default,
            'sendable' => $signature->isSendable(),
            'submitted_at' => $signature->submitted_at?->format('Y-m-d H:i:s'),
            'reviewed_at' => $signature->reviewed_at?->format('Y-m-d H:i:s'),
            'created_at' => $signature->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
