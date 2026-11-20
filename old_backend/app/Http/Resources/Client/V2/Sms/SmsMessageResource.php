<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsMessage;
use App\Services\Sms\SmsQueryService;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 发送记录列表项（用户端）。
 *
 * 不含号码明文、不含请求快照：列表只承担「哪一批、成没成、花了多少」，
 * 要看明细走详情与号码明细接口（那两处才做掩码/明文的分级）。
 *
 * @property SmsMessage $resource
 */
class SmsMessageResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $batch = $this->resource;

        return [
            'message_id' => (string) $batch->message_id,
            'status' => (string) $batch->status,
            'status_label' => SmsQueryService::statusLabel((string) $batch->status),
            'source' => (string) $batch->source,
            'signature_id' => $batch->signature_id !== null ? (int) $batch->signature_id : null,
            'signature_name' => (string) $batch->signature_name_snapshot,
            'template_code' => (string) $batch->template_code,
            'total' => (int) $batch->total_count,
            'success' => (int) $batch->success_count,
            'failed' => (int) $batch->failed_count,
            'blocked' => (int) $batch->blocked_count,
            'consumed' => (int) $batch->consumed_count,
            'billable_count' => (int) $batch->billable_count,
            'package_consumed' => (int) $batch->package_consumed,
            'unit_price_cents' => (int) $batch->unit_price_cents,
            'balance_cost_cents' => (int) $batch->balance_cost_cents,
            'balance_cost' => number_format(((int) $batch->balance_cost_cents) / 100, 2, '.', ''),
            'created_at' => $batch->created_at?->format('Y-m-d H:i:s'),
            'finished_at' => $batch->finished_at?->format('Y-m-d H:i:s'),
        ];
    }
}
