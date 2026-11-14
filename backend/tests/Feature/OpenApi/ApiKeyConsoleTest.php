<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use App\Models\AdminUser;
use App\Models\Role;
use App\Models\User;
use App\Support\AdminPermissions;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Laravel\Sanctum\Sanctum;

/**
 * 控制台密钥管理接口（/api/v2/client/api-keys）与审计。
 *
 * 覆盖：未登录 401、越权 404、校验失败 42200、成功 code=0、字段白名单、
 * 创建后明文只出现一次、禁用/启用/删除的审计落库。
 */
class ApiKeyConsoleTest extends OpenApiTestCase
{
    use DatabaseTransactions;

    public function test_requires_authentication(): void
    {
        $this->getJson('/api/v2/client/api-keys')->assertStatus(401)->assertJsonPath('code', 40100);
    }

    public function test_create_returns_one_time_secret_and_audits(): void
    {
        $user = $this->makeUser();
        Sanctum::actingAs($user);

        $response = $this->postJson('/api/v2/client/api-keys', [
            'name' => '对账脚本',
            'mode' => 'read',
            'rate_limit_per_minute' => 60,
        ])->assertOk()->assertJsonPath('code', 0);

        $data = (array) $response->json('data');
        $this->assertStringStartsWith('AKID', (string) $data['api_id']);
        $this->assertStringStartsWith('sk_live_', (string) $data['secret']);
        $this->assertTrue((bool) $data['secret_once']);
        $this->assertSame(substr((string) $data['secret'], -4), (string) $data['secret_hint']);
        // 只读模板不包含写权限
        $this->assertNotContains('service:operate', (array) $data['scopes']);

        $this->assertDatabaseHas('activity_logs', [
            'actor_type' => 'client',
            'actor_id' => (int) $user->id,
            'module' => 'api_key',
            'action' => 'api_key.create',
        ]);
    }

    public function test_validation_failure_returns_42200(): void
    {
        $user = $this->makeUser();
        Sanctum::actingAs($user);

        $this->postJson('/api/v2/client/api-keys', ['name' => '', 'mode' => 'read'])
            ->assertStatus(422)
            ->assertJsonPath('code', 42200)
            ->assertJsonStructure(['data' => ['errors' => ['name']]]);

        $this->postJson('/api/v2/client/api-keys', ['name' => 'x', 'mode' => 'root'])
            ->assertStatus(422)
            ->assertJsonPath('code', 42200);
    }

    public function test_quota_exceeded_returns_42200(): void
    {
        $user = $this->makeUser();
        Sanctum::actingAs($user);

        $this->postJson('/api/v2/client/api-keys', ['name' => 'k1', 'mode' => 'read'])->assertOk();
        $this->postJson('/api/v2/client/api-keys', ['name' => 'k2', 'mode' => 'read'])->assertOk();

        $this->postJson('/api/v2/client/api-keys', ['name' => 'k3', 'mode' => 'read'])
            ->assertStatus(422)
            ->assertJsonPath('code', 42200)
            ->assertJsonPath('message', '最多只能创建 2 个 API 密钥');
    }

    public function test_cannot_touch_another_users_key(): void
    {
        $owner = $this->makeUser('owner');
        $intruder = $this->makeUser('intruder');
        [$apiKey] = $this->makeApiKey($owner);
        Sanctum::actingAs($intruder);

        $this->patchJson('/api/v2/client/api-keys/'.$apiKey->id, ['name' => 'x'])
            ->assertNotFound()->assertJsonPath('code', 40400);
        $this->postJson('/api/v2/client/api-keys/'.$apiKey->id.'/disablings')
            ->assertNotFound()->assertJsonPath('code', 40400);
        $this->postJson('/api/v2/client/api-keys/'.$apiKey->id.'/enablings')
            ->assertNotFound()->assertJsonPath('code', 40400);
        $this->deleteJson('/api/v2/client/api-keys/'.$apiKey->id)
            ->assertNotFound()->assertJsonPath('code', 40400);
        $this->getJson('/api/v2/client/api-keys/'.$apiKey->id.'/call-logs')
            ->assertNotFound()->assertJsonPath('code', 40400);
    }

    public function test_disable_enable_delete_and_audit(): void
    {
        $user = $this->makeUser();
        [$apiKey] = $this->makeApiKey($user);
        Sanctum::actingAs($user);

        $this->postJson('/api/v2/client/api-keys/'.$apiKey->id.'/disablings')
            ->assertOk()->assertJsonPath('code', 0);
        $this->assertNotNull($apiKey->fresh()->disabled_at);

        $this->postJson('/api/v2/client/api-keys/'.$apiKey->id.'/enablings')
            ->assertOk()->assertJsonPath('code', 0);
        $this->assertNull($apiKey->fresh()->disabled_at);

        $this->deleteJson('/api/v2/client/api-keys/'.$apiKey->id)
            ->assertOk()->assertJsonPath('code', 0);
        $this->assertDatabaseMissing('api_keys', ['id' => (int) $apiKey->id]);

        foreach (['api_key.disable', 'api_key.enable', 'api_key.delete'] as $action) {
            $this->assertDatabaseHas('activity_logs', [
                'actor_type' => 'client',
                'actor_id' => (int) $user->id,
                'module' => 'api_key',
                'action' => $action,
            ]);
        }
    }

    public function test_call_logs_are_paginated_and_scoped_to_the_key(): void
    {
        $user = $this->makeUser();
        [$apiKey, $secret] = $this->makeApiKey($user);
        Sanctum::actingAs($user);

        // 先通过开放 API 产生一条真实调用记录
        $this->signedGet($apiKey, $secret, '/api/open/v1/services')->assertOk();

        $response = $this->getJson('/api/v2/client/api-keys/'.$apiKey->id.'/call-logs')
            ->assertOk()
            ->assertJsonPath('code', 0);

        $this->assertSame(1, (int) $response->json('data.total'));
        $row = (array) $response->json('data.list')[0];
        $this->assertSame('GET', $row['method']);
        $this->assertSame('/api/open/v1/services', $row['path']);
        $this->assertArrayNotHasKey('request_body', $row);
    }

    public function test_admin_can_list_disable_enable_and_delete_user_keys(): void
    {
        $user = $this->makeUser();
        [$apiKey] = $this->makeApiKey($user);

        $admin = $this->makeAdmin([AdminPermissions::USER_DETAIL]);
        Sanctum::actingAs($admin);

        $this->getJson('/api/v2/admin/users/'.$user->id.'/api-keys')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonPath('data.total', 1);

        // 只有 user.detail：写操作应被权限中间件拒绝
        $this->postJson('/api/v2/admin/users/'.$user->id.'/api-keys/'.$apiKey->id.'/disablings')
            ->assertStatus(403)
            ->assertJsonPath('code', 40300);

        $admin->forceFill(['role_id' => $this->makeRole([AdminPermissions::USER_MANAGE])->id])->save();
        Sanctum::actingAs($admin->refresh());

        $this->postJson('/api/v2/admin/users/'.$user->id.'/api-keys/'.$apiKey->id.'/disablings')
            ->assertOk()->assertJsonPath('code', 0);
        $this->assertNotNull($apiKey->fresh()->disabled_at);

        $this->deleteJson('/api/v2/admin/users/'.$user->id.'/api-keys/'.$apiKey->id)
            ->assertOk()->assertJsonPath('code', 0);
        $this->assertDatabaseMissing('api_keys', ['id' => (int) $apiKey->id]);

        $this->assertDatabaseHas('activity_logs', [
            'actor_type' => 'admin',
            'module' => 'api_key',
            'action' => 'api_key.delete',
        ]);
    }

    public function test_admin_cannot_touch_key_of_another_user(): void
    {
        $owner = $this->makeUser('owner');
        $other = $this->makeUser('other');
        [$apiKey] = $this->makeApiKey($owner);

        Sanctum::actingAs($this->makeAdmin([AdminPermissions::USER_MANAGE]));

        $this->postJson('/api/v2/admin/users/'.$other->id.'/api-keys/'.$apiKey->id.'/disablings')
            ->assertNotFound()->assertJsonPath('code', 40400);
    }

    /**
     * @param  list<string>  $permissions
     */
    private function makeAdmin(array $permissions): AdminUser
    {
        return AdminUser::query()->create([
            'username' => 'admin_'.uniqid(),
            'password' => 'secret123',
            'nickname' => '测试管理员',
            'status' => 1,
            'role_id' => (int) $this->makeRole($permissions)->id,
        ]);
    }

    /**
     * @param  list<string>  $permissions
     */
    private function makeRole(array $permissions): Role
    {
        return Role::query()->create([
            'name' => 'role_'.uniqid(),
            'label' => '开放 API 测试角色',
            'permissions' => $permissions,
        ]);
    }
}
