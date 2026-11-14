<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use App\Exceptions\BusinessException;
use App\Models\ApiKey;
use App\Services\Client\V2\ApiKeyService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Carbon;
use Illuminate\Support\Facades\DB;
use Laravel\Sanctum\Sanctum;

/**
 * 密钥生命周期与凭证输出面。
 *
 * 重点：禁用/过期/删除/用户被禁用对外一律「签名验证失败」，不泄漏真实原因；
 * 明文 secret 只在创建响应出现一次，列表与详情永不带密文或明文。
 */
class OpenApiCredentialLifecycleTest extends OpenApiTestCase
{
    use DatabaseTransactions;

    public function test_disabled_key_cannot_call(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['disabled_at' => Carbon::now()->toDateTimeString()]);

        $this->signedGet($apiKey, $secret, '/api/open/v1/services')
            ->assertStatus(401)
            ->assertJsonPath('code', 40100)
            ->assertJsonPath('message', '签名验证失败');
    }

    public function test_expired_key_cannot_call(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['expires_at' => Carbon::now()->subMinute()->toDateTimeString()]);

        $this->signedGet($apiKey, $secret, '/api/open/v1/services')
            ->assertStatus(401)
            ->assertJsonPath('message', '签名验证失败');
    }

    public function test_deleted_key_cannot_call(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);
        $apiId = (string) $apiKey->api_id;

        $apiKey->delete();

        // 用已删除的 api_id 重签：与签名错误不可区分
        $header = sprintf(
            'CAIWU-HMAC-SHA256 api_id=%s, timestamp=%d, nonce=%s, signature=%s',
            $apiId,
            time(),
            bin2hex(random_bytes(8)),
            hash_hmac('sha256', 'whatever', $secret),
        );

        $this->withHeaders(['Authorization' => $header, 'Accept' => 'application/json'])
            ->getJson('/api/open/v1/services')
            ->assertStatus(401)
            ->assertJsonPath('message', '签名验证失败');
    }

    public function test_disabled_user_cannot_call(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);

        $user->forceFill(['status' => 0])->save();

        $this->signedGet($apiKey, $secret, '/api/open/v1/services')
            ->assertStatus(401)
            ->assertJsonPath('message', '签名验证失败');
    }

    public function test_key_quota_is_enforced(): void
    {
        $user = $this->makeUser();
        $service = app(ApiKeyService::class);

        $service->createForUser($user, ['name' => 'k1', 'scopes' => ['service:read']]);
        $service->createForUser($user, ['name' => 'k2', 'scopes' => ['service:read']]);

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('最多只能创建 2 个 API 密钥');
        $service->createForUser($user, ['name' => 'k3', 'scopes' => ['service:read']]);
    }

    public function test_secret_is_returned_only_once_and_never_leaked_afterwards(): void
    {
        $user = $this->makeUser();
        $service = app(ApiKeyService::class);

        $created = $service->createForUser($user, ['name' => '对账脚本', 'scopes' => ['service:read']]);
        $plain = (string) $created['secret'];

        $this->assertStringStartsWith('sk_live_', $plain);
        $this->assertSame(substr($plain, -4), (string) $created['api_key']->secret_hint);

        // 持久化的是密文，且可解回同一明文
        $raw = (string) DB::table('api_keys')
            ->where('id', (int) $created['api_key']->id)
            ->value('secret_ciphertext');
        $this->assertNotSame($plain, $raw);

        $reloaded = ApiKey::query()->findOrFail((int) $created['api_key']->id);
        $this->assertSame($plain, (string) $reloaded->secret_ciphertext);

        // 模型的 JSON 序列化（Resource 兜底路径）不得带出密文
        $this->assertArrayNotHasKey('secret_ciphertext', $reloaded->toArray());
    }

    public function test_console_list_and_detail_never_expose_secret_or_ciphertext(): void
    {
        $user = $this->makeUser();
        [$apiKey] = $this->makeApiKey($user);
        Sanctum::actingAs($user);

        $response = $this->getJson('/api/v2/client/api-keys')->assertOk();
        $list = (array) $response->json('data.list');

        $this->assertNotEmpty($list);
        $row = (array) $list[0];
        $this->assertArrayNotHasKey('secret_ciphertext', $row);
        $this->assertArrayNotHasKey('secret', $row);
        $this->assertSame((string) $apiKey->secret_hint, (string) $row['secret_hint']);
        $this->assertStringNotContainsString('sk_live_', $response->getContent());
    }
}
