<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsGuardEvent;
use App\Services\Sms\SmsGuardService;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 防刷命中记录项。
 *
 * 只回掩码号码与命中值/上限：这是「解释为什么被拦」的凭据，
 * 不需要还原明文就能说清楚。
 *
 * @property SmsGuardEvent $resource
 */
class SmsGuardEventResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $event = $this->resource;
        $labels = SmsGuardService::ruleLabels();

        return [
            'id' => (int) $event->id,
            'scope' => (string) $event->scope,
            'rule_code' => (string) $event->rule_code,
            'rule_label' => $labels[(string) $event->rule_code] ?? (string) $event->rule_code,
            'recipient' => (string) $event->recipient_masked,
            'limit_value' => (int) $event->limit_value,
            'current_value' => (int) $event->current_value,
            'message_id' => $event->batch_id !== null ? (int) $event->batch_id : null,
            'hit_at' => $event->hit_at->format('Y-m-d H:i:s'),
        ];
    }
}
