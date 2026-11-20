<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsResourcePack;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 我的资源包项。
 *
 * usable 由 status + expires_at 共同决定（见 SmsResourcePack::isUsable）：
 * 过期任务与结算并发时 status 可能还是 active，只回 status 会让前端显示
 * 「可用」而实际扣不动。
 *
 * @property SmsResourcePack $resource
 */
class SmsResourcePackResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $pack = $this->resource;

        return [
            'id' => (int) $pack->id,
            'package_no' => (string) $pack->package_no,
            'name' => (string) $pack->name_snapshot,
            'source' => (string) $pack->source,
            'total_count' => (int) $pack->total_count,
            'used_count' => (int) $pack->used_count,
            'remaining_count' => (int) $pack->remaining_count,
            'status' => (string) $pack->status,
            'usable' => $pack->isUsable(),
            'effective_at' => $pack->effective_at?->format('Y-m-d H:i:s'),
            'expires_at' => $pack->expires_at?->format('Y-m-d H:i:s'),
            'remark' => (string) $pack->remark,
            'created_at' => $pack->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
