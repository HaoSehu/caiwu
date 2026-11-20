<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2;

use App\Models\ApiCallLog;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 开放 API 调用记录。
 *
 * 只暴露元信息（方法、路径、状态码、业务码、耗时、请求标识），
 * 不记也不回请求体/query：开放 API 的 body 可能含实例密码。
 *
 * @property ApiCallLog $resource
 */
class ApiCallLogResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $log = $this->resource;

        return [
            'id' => (int) $log->id,
            'method' => (string) $log->method,
            'path' => (string) $log->path,
            'status' => (int) $log->status,
            'business_code' => (int) $log->business_code,
            'ip_address' => (string) ($log->ip_address ?? ''),
            'duration_ms' => (int) $log->duration_ms,
            'request_id' => (string) ($log->request_id ?? ''),
            'created_at' => $log->created_at->toDateTimeString(),
        ];
    }
}
