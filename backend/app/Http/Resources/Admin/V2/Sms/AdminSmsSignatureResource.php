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
            'channel_type' => (string) $signature->channel_type,
            'channel_type_label' => SmsSignature::channelTypeLabel((string) $signature->channel_type),
            'sign_type' => (string) $signature->sign_type,
            'sign_type_label' => SmsSignature::signTypeLabel((string) $signature->sign_type),
            'remark' => (string) $signature->remark,
            'reject_reason' => (string) $signature->reject_reason,
            'provider_sign_id' => (string) $signature->provider_sign_id,
            'provider_sign_name' => (string) $signature->provider_sign_name,
            'provider_key' => (string) $signature->provider_key,
            'provider_status' => (string) $signature->provider_status,
            'provider_status_label' => SmsSignature::providerStatusLabel((string) $signature->provider_status),
            // 运营商审核：MC 云（售卖）代报备，不需要运营商审核，一律展示「无需运营商审核」
            'provider_review_required' => SmsSignature::providerNeedsCarrierReview((string) $signature->provider_key),
            'provider_review_label' => SmsSignature::providerReviewLabel(
                (string) $signature->provider_key,
                (string) $signature->provider_status
            ),
            'provider_status_text' => (string) $signature->provider_status_text,
            'provider_reason' => (string) $signature->provider_reason,
            'provider_submitted_at' => $signature->provider_submitted_at?->format('Y-m-d H:i:s'),
            'provider_synced_at' => $signature->provider_synced_at?->format('Y-m-d H:i:s'),
            'is_default' => (bool) $signature->is_default,
            'sendable' => $signature->isSendable(),
            'submitted_at' => $signature->submitted_at?->format('Y-m-d H:i:s'),
            'reviewed_at' => $signature->reviewed_at?->format('Y-m-d H:i:s'),
            'created_at' => $signature->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
