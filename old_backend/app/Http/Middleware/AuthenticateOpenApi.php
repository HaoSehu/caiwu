<?php

declare(strict_types=1);

namespace App\Http\Middleware;

use App\Models\ApiKey;
use App\Models\User;
use App\Support\ApiResponseBuilder;
use App\Support\SchemaMetadataCache;
use Closure;
use Illuminate\Cache\RateLimiter;
use Illuminate\Contracts\Encryption\DecryptException;
use Illuminate\Http\Request;
use Illuminate\Support\Facades\Auth;
use Illuminate\Support\Facades\Cache;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Log;
use Symfony\Component\HttpFoundation\Response;

/**
 * 开放 API 的 HMAC-SHA256 签名鉴权。
 *
 * 请求头格式：
 *   Authorization: CAIWU-HMAC-SHA256 api_id=..., timestamp=..., nonce=..., signature=...
 *
 * 规范串（\n 连接）：
 *   METHOD
 *   /path（不含 query 与域名）
 *   规范化 query（按 key 字典序，k=v 以 & 连接，RFC3986 编码；无 query 时保留空行）
 *   HOST（小写，不含端口）
 *   timestamp
 *   nonce
 *   sha256_hex(raw body)
 *
 * 判定顺序固定为「存在 → 用户可用 → 禁用/过期 → IP → 时间戳 → 签名 → nonce → 限流 → scope」。
 * 签名必须先于 nonce 消费：反过来的话，攻击者可用错签名抢先占用 nonce，把用户的真实请求判成重放。
 * 前五类失败对外一律返回 40100「签名验证失败」，只有真实原因写进日志：攻击者无法凭响应
 * 差异枚举有效 api_id（代价是配置错误也只能看控制台密钥状态与 api_call_logs 排查）。
 */
class AuthenticateOpenApi
{
    private const SCHEME = 'CAIWU-HMAC-SHA256';

    public function handle(Request $request, Closure $next, string ...$scopes): Response
    {
        if (! SchemaMetadataCache::hasTable('api_keys')) {
            $this->logFailure('api_keys_table_missing', $request);

            return $this->signatureFailure();
        }

        $credentials = $this->parseAuthorization($request);
        if ($credentials === null) {
            return ApiResponseBuilder::error(40100, '请求缺少开放 API 鉴权信息', null, 401);
        }

        [$apiId, $timestamp, $nonce, $signature] = $credentials;

        $apiKey = $this->findByApiId($apiId);
        if (! $apiKey instanceof ApiKey) {
            $this->logFailure('api_id_not_found', $request, $apiId);

            return $this->signatureFailure();
        }

        $user = $apiKey->user;
        if (! $user instanceof User || (int) $user->status !== 1 || $user->trashed()) {
            $this->logFailure('user_unavailable', $request, $apiId);

            return $this->signatureFailure();
        }

        if ($apiKey->disabled_at !== null) {
            $this->logFailure('key_disabled', $request, $apiId);

            return $this->signatureFailure();
        }

        if ($apiKey->isExpired()) {
            $this->logFailure('key_expired', $request, $apiId);

            return $this->signatureFailure();
        }

        if (! $apiKey->allowsIp((string) $request->ip())) {
            $this->logFailure('ip_not_allowed', $request, $apiId);

            return $this->signatureFailure();
        }

        // 时间戳单独文案：用户侧时钟漂移是最常见的接入问题，必须能一眼看出来。
        $skew = max(0, (int) config('open_api.timestamp_skew', 300));
        if (abs(now()->getTimestamp() - $timestamp) > $skew) {
            $this->logFailure('timestamp_expired', $request, $apiId);

            return ApiResponseBuilder::error(40100, '请求时间戳已过期，请校准服务器时间', null, 401);
        }

        // 先验签再消费 nonce：nonce 在验签前落缓存的话，攻击者只要窃听（或猜中）
        // 一个合法请求的 nonce 并抢先发出同 nonce、错签名的请求，就能把用户的真实请求
        // 判成重放——这是一条零成本的拒绝服务路径。验签通过后再占用 nonce 才安全。
        //
        // 密钥读取走 EncryptedApiSecret（fail-closed）：APP_KEY 错配时解密抛
        // DecryptException，这里按验签失败处理并记录真实原因，绝不拿密文当密钥比对。
        try {
            $signatureValid = $this->verifySignature($apiKey, $request, $timestamp, $nonce, $signature);
        } catch (DecryptException) {
            $this->logFailure('secret_decrypt_failed', $request, $apiId);

            return $this->signatureFailure();
        }

        if (! $signatureValid) {
            $this->logFailure('signature_mismatch', $request, $apiId);

            return $this->signatureFailure();
        }

        if (! $this->claimNonce($apiKey, $nonce)) {
            $this->logFailure('nonce_replayed', $request, $apiId);

            return ApiResponseBuilder::error(40100, '重复的请求，请勿重放', null, 409);
        }

        $limited = $this->enforceRateLimit($apiKey);
        if ($limited instanceof Response) {
            return $limited;
        }

        if (! $this->hasRequiredScopes($apiKey, $scopes)) {
            $this->logFailure('scope_denied', $request, $apiId);

            return ApiResponseBuilder::error(40300, '该 API 密钥无权访问此接口', null, 403);
        }

        $this->attachIdentity($request, $apiKey, $user);

        return $next($request);
    }

    /**
     * 解析 Authorization 头。任何格式偏差都返回 null，由调用方统一回「缺少鉴权信息」。
     *
     * @return array{0: string, 1: int, 2: string, 3: string}|null
     */
    private function parseAuthorization(Request $request): ?array
    {
        $header = trim((string) $request->headers->get('Authorization', ''));
        if ($header === '') {
            return null;
        }

        if (! str_starts_with($header, self::SCHEME.' ')) {
            return null;
        }

        $payload = trim(substr($header, strlen(self::SCHEME) + 1));
        if ($payload === '') {
            return null;
        }

        $parts = [];
        foreach (explode(',', $payload) as $segment) {
            $pair = explode('=', trim($segment), 2);
            if (count($pair) !== 2) {
                return null;
            }

            $parts[strtolower(trim($pair[0]))] = trim($pair[1]);
        }

        $apiId = trim((string) ($parts['api_id'] ?? ''));
        $timestampRaw = trim((string) ($parts['timestamp'] ?? ''));
        $nonce = trim((string) ($parts['nonce'] ?? ''));
        $signature = strtolower(trim((string) ($parts['signature'] ?? '')));

        if ($apiId === '' || $timestampRaw === '' || $nonce === '' || $signature === '') {
            return null;
        }

        if (! ctype_digit($timestampRaw) || ! preg_match('/^[0-9a-f]{64}$/', $signature)) {
            return null;
        }

        return [$apiId, (int) $timestampRaw, $nonce, $signature];
    }

    private function findByApiId(string $apiId): ?ApiKey
    {
        /** @var ApiKey|null $apiKey */
        $apiKey = ApiKey::query()
            ->with('user')
            ->where('api_id', $apiId)
            ->first();

        return $apiKey;
    }

    /**
     * nonce 一次性消费：同一密钥下相同 nonce 只能成功一次。
     *
     * 键里带 api_key_id，避免不同密钥的 nonce 空间互相影响；值用 hash 收敛长度，
     * 不把客户端原始 nonce 直接写进缓存键。
     */
    private function claimNonce(ApiKey $apiKey, string $nonce): bool
    {
        $ttl = max(60, (int) config('open_api.nonce_ttl', 600));
        $cacheKey = 'openapi:nonce:'.$apiKey->id.':'.hash('sha256', $nonce);

        return Cache::add($cacheKey, true, $ttl);
    }

    /**
     * @throws DecryptException EncryptedApiSecret 在密文不可解时抛出（由调用方捕获）
     */
    private function verifySignature(
        ApiKey $apiKey,
        Request $request,
        int $timestamp,
        string $nonce,
        string $signature,
    ): bool {
        $secret = (string) $apiKey->secret_ciphertext;

        if ($secret === '') {
            return false;
        }

        // 路径统一用 "/{trim(path,'/')}" 规范化：getPathInfo() 在部分 SAPI 下不带前导斜杠，
        // 直接用会让客户端按文档拼出的规范串永远差一个字符，表现为「签名永远对不上」。
        $canonical = implode("\n", [
            $request->getMethod(),
            '/'.ltrim($request->path(), '/'),
            $this->canonicalQuery($request),
            strtolower($request->getHost()),
            (string) $timestamp,
            $nonce,
            hash('sha256', $request->getContent()),
        ]);

        $expected = hash_hmac('sha256', $canonical, $secret);

        return hash_equals($expected, $signature);
    }

    /**
     * 规范化 query：按 key 字典序、同 key 按值排序，RFC3986 编码后以 & 拼接。
     *
     * 必须从原始 QUERY_STRING 自行解析，不能用 $request->query->all()：PHP 的 parse_str
     * 会把键名里的点和空格改写成下划线（a.b → a_b），客户端按原样签名就永远验不过，
     * 而且这种偏差只对特定参数名出现，极难排查。
     *
     * 无 query 时返回空串，规范串里保留那一行空行（与文档示例一致）。
     */
    private function canonicalQuery(Request $request): string
    {
        $raw = trim((string) $request->server->get('QUERY_STRING', ''), '?');
        if ($raw === '') {
            return '';
        }

        $pairs = [];

        foreach (explode('&', $raw) as $segment) {
            if ($segment === '') {
                continue;
            }

            $parts = explode('=', $segment, 2);
            $key = rawurldecode($parts[0]);
            $value = isset($parts[1]) ? rawurldecode($parts[1]) : '';

            $pairs[] = [$key, $value];
        }

        if ($pairs === []) {
            return '';
        }

        usort($pairs, static function (array $left, array $right): int {
            return [$left[0], $left[1]] <=> [$right[0], $right[1]];
        });

        $normalized = array_map(
            static fn (array $pair): string => rawurlencode($pair[0]).'='.rawurlencode($pair[1]),
            $pairs,
        );

        return implode('&', $normalized);
    }

    /**
     * 验签通过后按密钥计数限流：验签失败不消耗配额，避免攻击者用错误签名耗尽他人额度。
     */
    private function enforceRateLimit(ApiKey $apiKey): ?Response
    {
        $max = max(1, (int) config('open_api.max_rate_limit', 600));
        $perMinute = max(1, min((int) $apiKey->rate_limit_per_minute, $max));
        $key = 'open-api:'.$apiKey->id;

        /** @var RateLimiter $limiter */
        $limiter = app(RateLimiter::class);

        if ($limiter->tooManyAttempts($key, $perMinute)) {
            return ApiResponseBuilder::error(42900, '请求过于频繁，请稍后再试', null, 429)
                ->header('Retry-After', (string) max(1, $limiter->availableIn($key)));
        }

        $limiter->hit($key, 60);

        return null;
    }

    /**
     * 路由中间件参数传入需要的 scope，支持 `open.api:service:read` 与
     * `open.api:service:read,network:read` 两种写法；多个 scope 全部满足才放行。
     *
     * @param  list<string>  $requiredScopes
     */
    private function hasRequiredScopes(ApiKey $apiKey, array $requiredScopes): bool
    {
        $wanted = [];

        foreach ($requiredScopes as $group) {
            foreach (explode(',', (string) $group) as $scope) {
                $value = trim($scope);
                if ($value !== '') {
                    $wanted[$value] = true;
                }
            }
        }

        if ($wanted === []) {
            return true;
        }

        foreach (array_keys($wanted) as $scope) {
            if (! $apiKey->hasScope($scope)) {
                return false;
            }
        }

        return true;
    }

    private function attachIdentity(Request $request, ApiKey $apiKey, User $user): void
    {
        $request->attributes->set('open_api_key', $apiKey);
        $request->attributes->set('open_api_key_id', (int) $apiKey->id);
        $request->attributes->set('open_api_scopes', array_map('strval', (array) $apiKey->scopes));

        // 下游 Service / LogOperation 仍走 $request->user() 与默认 guard，这里两处都对齐到密钥归属用户。
        $request->setUserResolver(static fn (): User => $user);
        Auth::guard('sanctum')->setUser($user);

        try {
            // 用 query builder 直更，绕过 Eloquent 的 updated_at 噪音：调用频率高，
            // updated_at 被调用刷屏会掩盖「真正改了配置」的时间点。
            DB::table('api_keys')
                ->where('id', (int) $apiKey->id)
                ->update([
                    'last_used_at' => now(),
                    'last_used_ip' => (string) $request->ip(),
                ]);
        } catch (\Throwable $exception) {
            Log::warning('[开放API] 更新密钥最近调用时间失败', [
                'api_key_id' => (int) $apiKey->id,
                'error' => $exception->getMessage(),
            ]);
        }
    }

    private function signatureFailure(): Response
    {
        // 对外不区分「api_id 不存在 / 密钥禁用或过期 / IP 不在白名单 / 用户被禁用 / 签名错」。
        return ApiResponseBuilder::error(40100, '签名验证失败', null, 401);
    }

    /**
     * 真实失败原因只进服务端日志：响应体逐字节相同，排查靠 reason + api_id 哈希。
     */
    private function logFailure(string $reason, Request $request, ?string $apiId = null): void
    {
        $apiId = trim((string) ($apiId ?? ''));

        Log::warning('[开放API] 签名验证失败', [
            'reason' => $reason,
            'api_id_hash' => $apiId !== '' ? hash('sha256', $apiId) : '',
            'method' => $request->getMethod(),
            'path' => $request->getPathInfo(),
            'ip_address' => (string) $request->ip(),
        ]);
    }
}
