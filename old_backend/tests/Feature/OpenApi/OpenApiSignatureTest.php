<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use App\Models\ApiCallLog;
use Illuminate\Foundation\Testing\DatabaseTransactions;

/**
 * 开放 API 签名与重放防护回归。
 *
 * 锁定三件事：
 * 1. 规范串与文档一致（改一个字节即失败）；
 * 2. 时间戳窗口 300 秒、nonce 一次性；
 * 3. 所有验签类失败对外只回「签名验证失败」，不泄漏密钥状态。
 */
class OpenApiSignatureTest extends OpenApiTestCase
{
    use DatabaseTransactions;

    public function test_valid_signature_is_accepted(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $response = $this->signedGet($apiKey, $secret, '/api/open/v1/services', ['page' => 1, 'page_size' => 5]);

        $response->assertOk()->assertJsonPath('code', 0);

        // 验签成功会落调用记录并回写最近调用时间
        $this->assertDatabaseHas('api_call_logs', [
            'api_key_id' => (int) $apiKey->id,
            'method' => 'GET',
            'path' => '/api/open/v1/services',
            'status' => 200,
            'business_code' => 0,
        ]);
        $this->assertNotNull($apiKey->fresh()?->last_used_at);
    }

    public function test_tampered_body_fails_signature(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        // 用 A body 签名，实际发送 B body
        $header = $this->signatureHeader($apiKey, $secret, 'POST', '/api/open/v1/services/1/power-actions', [], '{"action":"on"}');

        $this->call('POST', '/api/open/v1/services/1/power-actions', [], [], [], [
            'HTTP_AUTHORIZATION' => $header,
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], '{"action":"off"}')
            ->assertStatus(401)
            ->assertJsonPath('code', 40100)
            ->assertJsonPath('message', '签名验证失败');
    }

    public function test_expired_timestamp_is_rejected_with_dedicated_message(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $stale = time() - 301;

        $this->call('GET', '/api/open/v1/services', [], [], [], [
            'HTTP_AUTHORIZATION' => $this->signatureHeader($apiKey, $secret, 'GET', '/api/open/v1/services', [], '{}', $stale),
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], '{}')
            ->assertStatus(401)
            ->assertJsonPath('code', 40100)
            ->assertJsonPath('message', '请求时间戳已过期，请校准服务器时间');
    }

    public function test_replayed_nonce_is_rejected(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $nonce = 'fixed-nonce-'.uniqid();
        $path = '/api/open/v1/services';
        $body = '{}';
        $header = $this->signatureHeader($apiKey, $secret, 'GET', $path, [], $body, null, $nonce);

        $send = fn () => $this->call('GET', $path, [], [], [], [
            'HTTP_AUTHORIZATION' => $header,
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], $body);

        $send()->assertOk();

        $send()
            ->assertStatus(409)
            ->assertJsonPath('code', 40100)
            ->assertJsonPath('message', '重复的请求，请勿重放');
    }

    public function test_rejected_signature_does_not_consume_nonce(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $nonce = 'reuse-nonce-'.uniqid();
        $timestamp = time();
        $path = '/api/open/v1/services';

        $body = '{}';

        // 先用错误 secret 抢发同一 nonce（模拟窃听者抢先占用）
        $attackerHeader = sprintf(
            'CAIWU-HMAC-SHA256 api_id=%s, timestamp=%d, nonce=%s, signature=%s',
            $apiKey->api_id,
            $timestamp,
            $nonce,
            str_repeat('a', 64),
        );
        $this->call('GET', $path, [], [], [], [
            'HTTP_AUTHORIZATION' => $attackerHeader,
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], $body)->assertStatus(401);

        // 合法请求使用同一 nonce 仍然成功：nonce 只在验签通过后才被消费
        $this->call('GET', $path, [], [], [], [
            'HTTP_AUTHORIZATION' => $this->signatureHeader($apiKey, $secret, 'GET', $path, [], $body, $timestamp, $nonce),
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], $body)->assertOk();
    }

    public function test_missing_authorization_header_is_rejected(): void
    {
        $this->getJson('/api/open/v1/services')
            ->assertStatus(401)
            ->assertJsonPath('code', 40100)
            ->assertJsonPath('message', '请求缺少开放 API 鉴权信息');
    }

    public function test_unknown_api_id_and_bad_signature_are_indistinguishable(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $unknown = sprintf(
            'CAIWU-HMAC-SHA256 api_id=%s, timestamp=%d, nonce=%s, signature=%s',
            'AKIDdoesnotexist0000',
            time(),
            bin2hex(random_bytes(8)),
            str_repeat('b', 64),
        );
        $unknownResponse = $this->call('GET', '/api/open/v1/services', [], [], [], [
            'HTTP_AUTHORIZATION' => $unknown,
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], '{}');

        $badSignature = sprintf(
            'CAIWU-HMAC-SHA256 api_id=%s, timestamp=%d, nonce=%s, signature=%s',
            $apiKey->api_id,
            time(),
            bin2hex(random_bytes(8)),
            str_repeat('c', 64),
        );
        $badResponse = $this->call('GET', '/api/open/v1/services', [], [], [], [
            'HTTP_AUTHORIZATION' => $badSignature,
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], '{}');

        $unknownResponse->assertStatus(401);
        $badResponse->assertStatus(401);

        // 响应体除 request_id/timestamp 外必须逐字段相同
        $this->assertSame(40100, $unknownResponse->json('code'));
        $this->assertSame(40100, $badResponse->json('code'));
        $this->assertSame($unknownResponse->json('message'), $badResponse->json('message'));
        $this->assertSame($unknownResponse->json('data'), $badResponse->json('data'));
    }

    public function test_query_parameter_order_does_not_affect_signature(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        // 签名时传入顺序与发送时的 URL 顺序不同，服务端应重新排序后再计算
        $this->signedGet($apiKey, $secret, '/api/open/v1/services', ['page_size' => 5, 'page' => 1])
            ->assertOk()
            ->assertJsonPath('code', 0);

        $this->assertSame(1, ApiCallLog::query()->where('api_key_id', $apiKey->id)->count());
    }
}
