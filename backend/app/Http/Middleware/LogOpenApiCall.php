<?php

declare(strict_types=1);

namespace App\Http\Middleware;

use App\Models\ApiCallLog;
use App\Models\ApiKey;
use App\Support\SchemaMetadataCache;
use Closure;
use Illuminate\Http\Request;
use Illuminate\Support\Facades\Log;
use Symfony\Component\HttpFoundation\Response;

/**
 * 把开放 API 的一次调用写入 api_call_logs。
 *
 * 放在链尾、异常全部吞掉：调用记录是观测能力，写不进去绝不能把一次已经成功的业务
 * 变成 500（与 LogOperation 的「日志失败不阻断业务」同口径）。
 * 不记 body 与 query：请求体可能含实例密码，query 也可能带敏感过滤条件。
 */
class LogOpenApiCall
{
    public function handle(Request $request, Closure $next): Response
    {
        $startedAt = microtime(true);

        $response = $next($request);

        $this->write($request, $response, $startedAt);

        return $response;
    }

    private function write(Request $request, Response $response, float $startedAt): void
    {
        try {
            $apiKey = $request->attributes->get('open_api_key');

            if (! $apiKey instanceof ApiKey) {
                // 未通过验签的请求没有归属密钥，不落调用记录（否则会变成任意人可写的表）。
                return;
            }

            if (! SchemaMetadataCache::hasTable('api_call_logs')) {
                return;
            }

            $payload = json_decode((string) $response->getContent(), true);
            $businessCode = is_array($payload) ? (int) ($payload['code'] ?? 0) : 0;
            $requestId = is_array($payload) ? trim((string) ($payload['request_id'] ?? '')) : '';

            if ($requestId === '') {
                // 信封里的 request_id 与响应头同源；信封缺失（非业务响应）时退回请求头。
                $requestId = trim((string) $request->headers->get('X-Request-Id', ''));
            }

            ApiCallLog::query()->create([
                'api_key_id' => (int) $apiKey->id,
                'user_id' => (int) $apiKey->user_id,
                'method' => strtoupper(substr((string) $request->getMethod(), 0, 8)),
                'path' => substr((string) $request->getPathInfo(), 0, 120),
                'status' => (int) $response->getStatusCode(),
                'business_code' => $businessCode,
                'ip_address' => substr((string) $request->ip(), 0, 45),
                'duration_ms' => max(0, (int) round((microtime(true) - $startedAt) * 1000)),
                'request_id' => substr($requestId, 0, 64),
                'created_at' => now(),
            ]);
        } catch (\Throwable $exception) {
            Log::warning('[开放API] 调用记录写入失败', [
                'path' => $request->getPathInfo(),
                'error' => $exception->getMessage(),
            ]);
        }
    }
}
