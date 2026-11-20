<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use Illuminate\Foundation\Testing\DatabaseTransactions;

/**
 * IP 白名单与 scope 授权。
 *
 * 白名单语义：空 = 不限制；支持逗号/换行混排与 CIDR；不匹配时对外同样是「签名验证失败」。
 */
class OpenApiIpWhitelistTest extends OpenApiTestCase
{
    use DatabaseTransactions;

    public function test_allowed_ip_passes_and_other_ip_is_rejected(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['allowed_ips' => '203.0.113.10, 10.0.0.0/8']);

        $this->withServerVariables(['REMOTE_ADDR' => '203.0.113.10']);
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();

        $this->withServerVariables(['REMOTE_ADDR' => '198.51.100.7']);
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')
            ->assertStatus(401)
            ->assertJsonPath('message', '签名验证失败');
    }

    public function test_cidr_and_ipv6_entries_are_supported(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['allowed_ips' => "192.168.1.0/24\n2001:db8::/32"]);

        $this->withServerVariables(['REMOTE_ADDR' => '192.168.1.200']);
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();

        $this->withServerVariables(['REMOTE_ADDR' => '2001:db8:1::9']);
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();

        $this->withServerVariables(['REMOTE_ADDR' => '192.168.2.1']);
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertStatus(401);
    }

    public function test_empty_whitelist_allows_every_ip(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['allowed_ips' => null]);

        $this->withServerVariables(['REMOTE_ADDR' => '198.51.100.99']);
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();
    }

    public function test_missing_scope_returns_40300(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user, ['scopes' => ['service:read']]);

        // 只读密钥调用写接口
        $this->signedPost($apiKey, $secret, '/api/open/v1/services/1/power-actions', ['action' => 'reboot'])
            ->assertStatus(403)
            ->assertJsonPath('code', 40300)
            ->assertJsonPath('message', '该 API 密钥无权访问此接口');
    }

    public function test_read_scope_does_not_grant_write_and_vice_versa(): void
    {
        $user = $this->makeUser();
        [$readKey, $readSecret] = $this->makeApiKey($user, ['scopes' => ['service:read']]);
        [$networkKey, $networkSecret] = $this->makeApiKey($user, ['scopes' => ['network:write']]);

        // 只读：可读实例，不可写网络
        $this->signedGet($readKey, $readSecret, '/api/open/v1/services')->assertOk();
        // network:write 密钥通过 scope 检查后才走到归属校验：实例不存在应是 404 而不是 403
        $writeResponse = $this->signedPost($networkKey, $networkSecret, '/api/open/v1/services/1/security-groups', ['name' => 'x']);
        $this->assertNotSame(40300, $writeResponse->json('code'), 'network:write 密钥不应被 scope 拦截');

        // 网络写密钥没有 service:read：读实例列表被拒
        $this->signedGet($networkKey, $networkSecret, '/api/open/v1/services')
            ->assertStatus(403)
            ->assertJsonPath('code', 40300);
    }
}
