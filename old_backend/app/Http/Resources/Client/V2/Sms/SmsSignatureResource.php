<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsSignature;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 签名列表/详情项。
 *
 * provider_sign_id 含上游标识，但对租户是有意义的（排查「为什么发不出去」时
 * 客服会问它有没有配），所以返回。不含审核管理员 id：那是平台内部信息。
 *
 * @property SmsSignature $resource
 */
class SmsSignatureResource extends JsonResource
{
    public static function statusLabel(string $status): string
    {
        return [
            SmsSignature::STATUS_DRAFT => '草稿',
            SmsSignature::STATUS_PENDING => '审核中',
            SmsSignature::STATUS_APPROVED => '已通过',
            SmsSignature::STATUS_REJECTED => '已驳回',
            SmsSignature::STATUS_OFFLINE => '已下线',
        ][$status] ?? $status;
    }

    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $signature = $this->resource;

        return [
            'id' => (int) $signature->id,
            'name' => (string) $signature->name,
            'normalized_name' => (string) $signature->normalized_name,
            'status' => (string) $signature->status,
            'status_label' => self::statusLabel((string) $signature->status),
            'channel_type' => (string) $signature->channel_type,
            'channel_type_label' => SmsSignature::channelTypeLabel((string) $signature->channel_type),
            'sign_type' => (string) $signature->sign_type,
            'sign_type_label' => SmsSignature::signTypeLabel((string) $signature->sign_type),
            'is_default' => (bool) $signature->is_default,
            'reject_reason' => (string) $signature->reject_reason,
            'remark' => (string) $signature->remark,
            'usage_count' => (int) $signature->usage_count,
            // 「能不能发」是组合判定（approved + 有上游 ID），前端直接用它
            'sendable' => $signature->isSendable(),
            // 运营商/上游是否已回填报备信息：有签名 ID 或签名文案即为已报备。
            // MC 云这类只有签名文案没有 ID 的上游，回填 provider_sign_name 也算已报备。
            'provider_synced' => trim((string) $signature->provider_sign_id) !== ''
                || trim((string) $signature->provider_sign_name) !== '',
            // 上游（MC 云）审核状态：租户看得到「上游审核中 / 上游驳回：原因」，
            // 不用再发工单问客服。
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
            'submitted_at' => $signature->submitted_at?->format('Y-m-d H:i:s'),
            'reviewed_at' => $signature->reviewed_at?->format('Y-m-d H:i:s'),
            'created_at' => $signature->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
