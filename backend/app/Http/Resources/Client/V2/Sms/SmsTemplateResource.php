<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsTemplate;
use App\Support\SmsProviderReview;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 租户模板列表/详情项。
 *
 * 正文与变量都要返回：租户提交后在列表里能直接看到「模板长什么样」，
 * 不用再点进详情；变量单独给一份，发送表单做变量填写时无需前端再解析正文。
 *
 * @property SmsTemplate $resource
 */
class SmsTemplateResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $template = $this->resource;
        $providerKey = (string) $template->provider_key;

        return [
            'id' => (int) $template->id,
            'name' => (string) $template->name,
            'scene' => (string) $template->scene,
            'scene_label' => SmsTemplate::sceneLabel((string) $template->scene),
            'status' => (string) $template->status,
            'status_label' => SmsTemplate::statusLabel((string) $template->status),
            'content' => (string) $template->content,
            'variables' => is_array($template->variables_json) ? array_values($template->variables_json) : [],
            'remark' => (string) $template->remark,
            'reject_reason' => (string) $template->reject_reason,
            'is_platform' => (bool) $template->is_platform,
            'provider_status' => (string) $template->provider_status,
            'provider_status_label' => SmsProviderReview::statusLabel((string) $template->provider_status),
            // 运营商审核：MC 云（售卖）代报备，一律展示「无需运营商审核」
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
