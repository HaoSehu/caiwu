<?php

declare(strict_types=1);

namespace App\Http\Resources\Admin\V2\Sms;

use App\Models\SmsChannel;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 管理端通道列表项。
 *
 * 成本单价（price_cents_per_segment）只给运营看，用户端不可见——
 * 它是平台进货价，泄漏会直接影响议价空间。
 *
 * @property SmsChannel $resource
 */
class AdminSmsChannelResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        /** @var SmsChannel $channel */
        $channel = $this->resource;

        return [
            'id' => (int) $channel->id,
            'code' => (string) $channel->code,
            'name' => (string) $channel->name,
            'provider_key' => (string) $channel->provider_key,
            'provider_channel_id' => (int) $channel->provider_channel_id,
            'status' => (bool) $channel->status,
            'priority' => (int) $channel->priority,
            'weight' => (int) $channel->weight,
            'price_cents_per_segment' => (int) $channel->price_cents_per_segment,
            'daily_cap' => (int) $channel->daily_cap,
            'last_health_at' => $channel->last_health_at?->format('Y-m-d H:i:s'),
            'created_at' => $channel->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
