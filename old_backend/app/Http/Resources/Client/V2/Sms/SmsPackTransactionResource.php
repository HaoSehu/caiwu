<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsPackTransaction;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 资源包流水项（只增流水，按时间倒序）。
 *
 * @property SmsPackTransaction $resource
 */
class SmsPackTransactionResource extends JsonResource
{
    public static function typeLabel(string $type): string
    {
        return [
            SmsPackTransaction::TYPE_GRANT => '发放',
            SmsPackTransaction::TYPE_CONSUME => '消耗',
            SmsPackTransaction::TYPE_RESTORE => '恢复',
            SmsPackTransaction::TYPE_EXPIRE => '过期失效',
            SmsPackTransaction::TYPE_REVOKE => '收回',
            SmsPackTransaction::TYPE_ADJUST => '调整',
        ][$type] ?? $type;
    }

    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $tx = $this->resource;

        return [
            'id' => (int) $tx->id,
            'type' => (string) $tx->type,
            'type_label' => self::typeLabel((string) $tx->type),
            'delta_count' => (int) $tx->delta_count,
            'count_after' => (int) $tx->count_after,
            'message_id' => $tx->message_id !== null ? (int) $tx->message_id : null,
            'remark' => (string) $tx->remark,
            'created_at' => $tx->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
