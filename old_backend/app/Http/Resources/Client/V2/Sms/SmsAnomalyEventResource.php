<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsAnomalyEvent;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 智能检查触发记录项。
 *
 * 带 baseline / threshold 两个数：用户看到「500 条」不一定觉得异常，
 * 配上「基线 20、阈值 100」才知道为什么告警。
 *
 * @property SmsAnomalyEvent $resource
 */
class SmsAnomalyEventResource extends JsonResource
{
    public static function statusLabel(string $status): string
    {
        return [
            SmsAnomalyEvent::STATUS_TRIGGERED => '已触发',
            SmsAnomalyEvent::STATUS_SUPPRESSED => '观察期内（已记录未提醒）',
            SmsAnomalyEvent::STATUS_ALERTED => '已提醒',
            SmsAnomalyEvent::STATUS_NO_CHANNEL => '无可用通知渠道',
        ][$status] ?? $status;
    }

    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $event = $this->resource;

        return [
            'id' => (int) $event->id,
            'rule_code' => (string) $event->rule_code,
            'rule_label' => SmsAnomalyEvent::ruleLabel((string) $event->rule_code),
            'metric_value' => (int) $event->metric_value,
            'threshold' => (int) $event->threshold,
            'baseline_value' => (int) $event->baseline_value,
            'status' => (string) $event->status,
            'status_label' => self::statusLabel((string) $event->status),
            'window_start' => $event->window_start->format('Y-m-d H:i:s'),
            'window_end' => $event->window_end->format('Y-m-d H:i:s'),
            'email_sent_at' => $event->email_sent_at?->format('Y-m-d H:i:s'),
            'created_at' => $event->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
