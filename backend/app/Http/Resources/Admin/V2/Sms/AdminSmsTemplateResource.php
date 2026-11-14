<?php

declare(strict_types=1);

namespace App\Http\Resources\Admin\V2\Sms;

use App\Models\SmsTemplate;
use App\Models\User;
use App\Support\AdminPrivacy;
use App\Support\SmsProviderReview;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 管理端模板审核项（跨租户，含平台免审核模板）。
 *
 * 与客户端资源的差别：带租户信息、上游模板 ID 与上游插件 key，供运营核对与排查。
 *
 * @property SmsTemplate $resource
 */
class AdminSmsTemplateResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        /** @var SmsTemplate $template */
        $template = $this->resource;
        $privacy = AdminPrivacy::fromRequest($request);
        $user = $template->user;
        $providerKey = (string) $template->provider_key;

        return [
            'id' => (int) $template->id,
            'user_id' => (int) $template->user_id,
            'user' => $user instanceof User ? [
                'id' => (int) $user->id,
                'nickname' => (string) ($user->nickname ?? ''),
                'email' => $privacy->email($user->email),
            ] : null,
            'is_platform' => (bool) $template->is_platform,
            'name' => (string) $template->name,
            'scene' => (string) $template->scene,
            'scene_label' => SmsTemplate::sceneLabel((string) $template->scene),
            'status' => (string) $template->status,
            'status_label' => SmsTemplate::statusLabel((string) $template->status),
            'content' => (string) $template->content,
            'variables' => is_array($template->variables_json) ? array_values($template->variables_json) : [],
            'remark' => (string) $template->remark,
            'reject_reason' => (string) $template->reject_reason,
            'provider_key' => $providerKey,
            'provider_template_id' => (string) $template->provider_template_id,
            'provider_status' => (string) $template->provider_status,
            'provider_status_label' => SmsProviderReview::statusLabel((string) $template->provider_status),
            'provider_review_required' => SmsProviderReview::needsCarrierReview($providerKey),
            'provider_review_label' => SmsProviderReview::reviewLabel($providerKey, (string) $template->provider_status),
            'provider_status_text' => (string) $template->provider_status_text,
            'provider_reason' => (string) $template->provider_reason,
            'provider_synced_at' => $template->provider_synced_at?->format('Y-m-d H:i:s'),
            'usage_count' => (int) $template->usage_count,
            'sendable' => $template->isSendable(),
            'submitted_at' => $template->submitted_at?->format('Y-m-d H:i:s'),
            'reviewed_at' => $template->reviewed_at?->format('Y-m-d H:i:s'),
            'created_at' => $template->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
