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
            'is_default' => (bool) $signature->is_default,
            'reject_reason' => (string) $signature->reject_reason,
            'remark' => (string) $signature->remark,
            'usage_count' => (int) $signature->usage_count,
            // 「能不能发」是组合判定（approved + 有上游 ID），前端直接用它
            'sendable' => $signature->isSendable(),
            'submitted_at' => $signature->submitted_at?->format('Y-m-d H:i:s'),
            'reviewed_at' => $signature->reviewed_at?->format('Y-m-d H:i:s'),
            'created_at' => $signature->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
