<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use App\Models\ApiCallLog;
use Illuminate\Cache\RateLimiter;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Carbon;

/**
 * 开放 API 限流与调用记录。
 *
 * 限流口径：只有验签通过的请求计入密钥配额（验签失败不消耗配额），
 * 超限返回 42900 + Retry-After；验签前另有 IP 前置桶（在 AppServiceProvider 的 api 限流器里）。
 */
class OpenApiRateLimitTest extends OpenApiTestCase
{
    use DatabaseTransactions;

    private function clearBuckets(): void
    {
        // 限流键由 $request->ip() 生成；测试请求默认 127.0.0.1
        $limiter = app(RateLimiter::class);
        $limiter->clear('open-api-ip:127.0.0.1');
    }

    public function test_key_rate_limit_returns_429_with_retry_after(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['rate_limit_per_minute' => 2]);

        $limiter = app(RateLimiter::class);
        $limiter->clear('open-api:'.$apiKey->id);
        $this->clearBuckets();

        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();

        $response = $this->signedGet($apiKey, $secret, '/api/open/v1/services');
        $response->assertStatus(429)
            ->assertJsonPath('code', 42900)
            ->assertJsonPath('message', '请求过于频繁，请稍后再试');

        $this->assertNotNull($response->headers->get('Retry-After'));
    }

    public function test_failed_signatures_do_not_consume_quota(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['rate_limit_per_minute' => 1]);

        app(RateLimiter::class)->clear('open-api:'.$apiKey->id);
        $this->clearBuckets();

        // 10 次错误签名：都应是 401，且不消耗配额
        for ($i = 0; $i < 10; $i++) {
            $header = sprintf(
                'CAIWU-HMAC-SHA256 api_id=%s, timestamp=%d, nonce=%s, signature=%s',
                $apiKey->api_id,
                time(),
                bin2hex(random_bytes(8)),
                str_repeat('d', 64),
            );
            $this->withHeaders(['Authorization' => $header, 'Accept' => 'application/json'])
                ->getJson('/api/open/v1/services')
                ->assertStatus(401);
        }

        // 配额仍可用：一次合法请求成功，第二次才 429
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertStatus(429);
    }

    public function test_successful_call_is_logged(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $this->signedGet($apiKey, $secret, '/api/open/v1/services', ['page' => 1])->assertOk();

        $log = ApiCallLog::query()->where('api_key_id', $apiKey->id)->latest('id')->first();
        $this->assertNotNull($log);
        $this->assertSame('GET', $log->method);
        $this->assertSame('/api/open/v1/services', $log->path);
        $this->assertSame(200, $log->status);
        $this->assertSame(0, $log->business_code);
        $this->assertSame((int) $user->id, $log->user_id);
        $this->assertNotEmpty($log->request_id);
    }

    public function test_failed_business_response_is_also_logged_with_business_code(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $this->signedGet($apiKey, $secret, '/api/open/v1/invoices/999999')->assertNotFound();

        $log = ApiCallLog::query()->where('api_key_id', $apiKey->id)->latest('id')->first();
        $this->assertNotNull($log);
        $this->assertSame(404, $log->status);
        $this->assertSame(40400, $log->business_code);
    }

    public function test_prune_command_is_dry_run_by_default_and_deletes_with_execute(): void
    {
        $user = $this->makeUser();
        [$apiKey] = $this->makeApiKey($user);

        $old = ApiCallLog::query()->create([
            'api_key_id' => (int) $apiKey->id,
            'user_id' => (int) $user->id,
            'method' => 'GET',
            'path' => '/api/open/v1/services',
            'status' => 200,
            'business_code' => 0,
            'ip_address' => '127.0.0.1',
            'duration_ms' => 12,
            'request_id' => 'old-log',
            'created_at' => Carbon::now()->subDays(120),
        ]);
        $recent = ApiCallLog::query()->create([
            'api_key_id' => (int) $apiKey->id,
            'user_id' => (int) $user->id,
            'method' => 'GET',
            'path' => '/api/open/v1/services',
            'status' => 200,
            'business_code' => 0,
            'ip_address' => '127.0.0.1',
            'duration_ms' => 12,
            'request_id' => 'recent-log',
            'created_at' => Carbon::now(),
        ]);

        $this->artisan('open-api:prune-call-logs')->assertSuccessful();
        $this->assertDatabaseHas('api_call_logs', ['id' => (int) $old->id]);

        $this->artisan('open-api:prune-call-logs', ['--execute' => true])->assertSuccessful();
        $this->assertDatabaseMissing('api_call_logs', ['id' => (int) $old->id]);
        $this->assertDatabaseHas('api_call_logs', ['id' => (int) $recent->id]);
    }
}
