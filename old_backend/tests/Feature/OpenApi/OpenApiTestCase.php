<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use App\Models\ApiKey;
use App\Models\User;
use Illuminate\Support\Str;
use Illuminate\Testing\TestResponse;
use Tests\TestCase;

/**
 * 开放 API 测试基类：构造密钥 + 按生产算法签名发请求。
 *
 * 规范串必须与 App\Http\Middleware\AuthenticateOpenApi 完全一致：
 *   METHOD \n /path \n 规范化query \n host \n timestamp \n nonce \n sha256(rawBody)
 * 任何一侧改动都会让这里先红，而不是等线上第三方接入时才发现。
 */
abstract class OpenApiTestCase extends TestCase
{
    protected const SIGNATURE_SCHEME = 'CAIWU-HMAC-SHA256';

    /**
     * 创建一把密钥，返回 [ApiKey, 明文 secret]。
     *
     * @param  array<string, mixed>  $overrides
     * @return array{0: ApiKey, 1: string}
     */
    protected function makeApiKey(User $user, array $overrides = [], string $plainSecret = 'sk_live_'.'testSecret0123456789abcdefghij'): array
    {
        // disabled_at / expires_at 不在 $fillable（属状态字段，只允许服务层写），
        // 测试里用 forceFill 显式落库，避免被批量赋值静默丢弃。
        $fillable = [
            'user_id' => (int) $user->id,
            'name' => '测试密钥',
            'api_id' => 'AKID'.substr(str_replace('-', '', (string) Str::uuid()), 0, 16),
            'secret_ciphertext' => $plainSecret,
            'secret_hint' => substr($plainSecret, -4),
            'scopes' => ['service:read', 'service:operate', 'network:read', 'network:write', 'billing:read', 'key:read'],
            'allowed_ips' => null,
            'rate_limit_per_minute' => 60,
            'expires_at' => null,
        ];
        $apiKey = (new ApiKey)->forceFill(array_merge($fillable, $overrides));
        $apiKey->save();

        return [$apiKey->refresh(), $plainSecret];
    }

    /**
     * 按生产算法生成鉴权头。
     *
     * @param  array<string, mixed>  $query
     */
    protected function signatureHeader(
        ApiKey $apiKey,
        string $secret,
        string $method,
        string $path,
        array $query = [],
        string $body = '',
        ?int $timestamp = null,
        ?string $nonce = null,
        ?string $host = null,
    ): string {
        // 测试环境的 Host 由 APP_URL（phpunit.xml.dist 固定为 api.example.test）决定，
        // 硬编码 localhost 会让规范串与服务端差一行，表现为「签名永远对不上」。
        $host = strtolower($host ?? $this->requestHost());

        $timestamp ??= time();
        $nonce ??= bin2hex(random_bytes(8));

        $canonicalQuery = '';
        if ($query !== []) {
            ksort($query);
            $canonicalQuery = http_build_query($query, '', '&', PHP_QUERY_RFC3986);
        }

        $canonical = implode("\n", [
            strtoupper($method),
            '/'.ltrim($path, '/'),
            $canonicalQuery,
            strtolower($host),
            (string) $timestamp,
            $nonce,
            hash('sha256', $body),
        ]);

        return sprintf(
            '%s api_id=%s, timestamp=%d, nonce=%s, signature=%s',
            self::SIGNATURE_SCHEME,
            (string) $apiKey->api_id,
            $timestamp,
            $nonce,
            hash_hmac('sha256', $canonical, $secret),
        );
    }

    /**
     * 发一个已签名的 GET 请求。
     *
     * @param  array<string, mixed>  $query
     */
    protected function signedGet(ApiKey $apiKey, string $secret, string $path, array $query = []): TestResponse
    {
        $url = $path.($query !== [] ? '?'.http_build_query($query) : '');

        // 用 json() 而不是 getJson()：getJson 在未传 data 时会把请求体设成 "[]"，
        // 客户端按空串签名就会与服务端 sha256("[]") 差一行。显式发空对象并签同一段文本。
        $body = '{}';

        // call() 的第 6 个参数（$server）会整体替换 withHeaders 注入的默认头，
        // 因此鉴权头必须直接写进 $server，否则中间件收到的是「缺少鉴权信息」。
        return $this->call('GET', $url, [], [], [], [
            'HTTP_AUTHORIZATION' => $this->signatureHeader($apiKey, $secret, 'GET', $path, $query, $body),
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], $body);
    }

    /**
     * 发一个已签名的 JSON POST 请求。
     *
     * @param  array<string, mixed>  $payload
     */
    protected function signedPost(ApiKey $apiKey, string $secret, string $path, array $payload = []): TestResponse
    {
        $body = $payload === [] ? '' : json_encode($payload, JSON_UNESCAPED_UNICODE);
        $body = $body === false ? '' : $body;

        return $this->call('POST', $path, [], [], [], [
            'HTTP_AUTHORIZATION' => $this->signatureHeader($apiKey, $secret, 'POST', $path, [], $body),
            'HTTP_ACCEPT' => 'application/json',
            'CONTENT_TYPE' => 'application/json',
        ], $body);
    }

    /**
     * 与服务端 $request->getHost() 同源：优先取当前请求的 host，未绑定请求时回退 APP_URL。
     */
    protected function requestHost(): string
    {
        $host = trim((string) parse_url((string) config('app.url'), PHP_URL_HOST));

        return $host !== '' ? $host : 'localhost';
    }

    protected function makeUser(string $prefix = 'openapi'): User
    {
        /** @var User $user */
        $user = User::factory()->create([
            'email' => $prefix.'-'.uniqid().'@example.com',
            'status' => 1,
        ]);

        return $user;
    }
}
