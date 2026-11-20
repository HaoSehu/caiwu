<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Models\AdminUser;
use App\Models\Role;
use App\Models\Setting;
use App\Models\SmsAccount;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Services\Sms\SmsTemplateService;
use App\Support\AdminPermissions;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Laravel\Sanctum\Sanctum;
use Tests\TestCase;

/**
 * 模板管理接口契约（用户端 + 管理端）。
 *
 * 只验证「路由/权限/序列化后的形状」与提交开关：状态机与运营商回写已在
 * SmsTemplateUpstreamReviewTest 覆盖，这里不重复。
 */
class SmsTemplateApiTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'tpl-api-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'tpl-api-'.$suffix,
        ])->refresh();
    }

    private function activate(User $user): SmsAccount
    {
        return SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
        ]);
    }

    private function makeAdmin(): AdminUser
    {
        $suffix = bin2hex(random_bytes(4));

        $role = Role::query()->create([
            'name' => 'tpl-role-'.$suffix,
            'label' => 'tpl-role-'.$suffix,
            'permissions' => AdminPermissions::adminDefaultPermissions(),
        ]);

        return AdminUser::query()->create([
            'username' => 'tpl-admin-'.$suffix,
            'password' => 'Temp@123456',
            'name' => 'tpl-admin-'.$suffix,
            'status' => 1,
            'role_id' => (int) $role->id,
        ])->refresh();
    }

    public function test_client_template_list_reports_submit_switch(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        // 默认关闭：没配置过 settings 时不允许租户自助提交
        $this->getJson('/api/v2/client/sms/templates')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonPath('data.submit_enabled', false);

        Setting::setValues(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => '1',
        ]);

        $this->getJson('/api/v2/client/sms/templates')
            ->assertOk()
            ->assertJsonPath('data.submit_enabled', true);
    }

    public function test_client_cannot_create_template_when_switch_is_off(): void
    {
        // 显式写 0：settings 走进程内缓存，前面用例写过的 1 会残留
        Setting::setValues(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => '0',
        ]);

        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $this->postJson('/api/v2/client/sms/templates', [
            'name' => '登录验证码',
            'scene' => 'verify',
            'content' => '您的验证码是 ${code}',
        ])->assertStatus(403)->assertJsonPath('code', 40300);
    }

    public function test_client_creates_and_submits_template(): void
    {
        Setting::setValues(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => '1',
        ]);

        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $created = $this->postJson('/api/v2/client/sms/templates', [
            'name' => '登录验证码',
            'scene' => 'verify',
            'content' => '您的验证码是 ${code}',
            'submit_now' => true,
        ])->assertOk()->assertJsonPath('code', 0);

        $this->assertSame('pending', $created->json('data.status'));
        $this->assertSame(['code'], $created->json('data.variables'));

        $id = (int) $created->json('data.id');

        $this->getJson('/api/v2/client/sms/templates/'.$id)
            ->assertOk()
            ->assertJsonPath('data.id', $id);

        $this->getJson('/api/v2/client/sms/templates')
            ->assertOk()
            ->assertJsonPath('data.list.0.id', $id);
    }

    public function test_client_sees_platform_templates(): void
    {
        $platform = app(SmsTemplateService::class)->createPlatform([
            'name' => '付款成功通知',
            'scene' => 'notify',
            'content' => '您的订单 ${no} 已付款成功。',
        ], null);

        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        // 库里已有内置平台模板：只断言我们新建的这条出现在列表里，不依赖位置
        $list = $this->getJson('/api/v2/client/sms/templates/platform')
            ->assertOk()
            ->json('data.list');

        $ids = array_map(static fn (array $row): int => (int) $row['id'], $list);
        $this->assertContains((int) $platform->id, $ids);
        $this->assertTrue((bool) $list[0]['is_platform']);
    }

    public function test_admin_reviews_tenant_template(): void
    {
        Setting::setValues(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => '1',
        ]);

        $tenant = $this->makeUser();
        $this->activate($tenant);
        $template = app(SmsTemplateService::class)->createForUser($tenant, [
            'name' => '登录验证码',
            'scene' => 'verify',
            'content' => '您的验证码是 ${code}',
        ]);
        app(SmsTemplateService::class)->submit($tenant, (int) $template->id);

        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $this->getJson('/api/v2/admin/sms/templates?scope=tenant')
            ->assertOk()
            ->assertJsonPath('data.list.0.id', (int) $template->id);

        // MC 云（售卖）无需运营商审核：上游 pending 不阻塞平台审核
        $this->postJson('/api/v2/admin/sms/templates/'.$template->id.'/approvals')
            ->assertOk()
            ->assertJsonPath('data.status', 'approved')
            ->assertJsonPath('data.sendable', true);
    }

    public function test_admin_manages_platform_templates(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $created = $this->postJson('/api/v2/admin/sms/templates/platform', [
            'name' => '付款成功通知',
            'scene' => 'notify',
            'content' => '您的订单 ${no} 已付款成功。',
        ])->assertOk()->assertJsonPath('code', 0);

        $id = (int) $created->json('data.id');
        $this->assertSame('approved', $created->json('data.status'));
        $this->assertSame(true, $created->json('data.sendable'));

        $this->getJson('/api/v2/admin/sms/templates?scope=platform')
            ->assertOk()
            ->assertJsonPath('data.list.0.id', $id);

        $this->putJson('/api/v2/admin/sms/templates/platform/'.$id, [
            'content' => '您的订单 ${no} 已完成付款。',
        ])->assertOk()->assertJsonPath('data.content', '您的订单 ${no} 已完成付款。');

        $this->deleteJson('/api/v2/admin/sms/templates/platform/'.$id)->assertOk();

        // 内置平台模板还在，只验证删除的这条没了
        $this->assertSame(0, SmsTemplate::query()->whereKey($id)->count());
    }

    public function test_template_submit_setting_round_trip(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $this->putJson('/api/v2/admin/sms/settings/template-submit', ['enabled' => true])
            ->assertOk()
            ->assertJsonPath('data.enabled', true);

        $this->getJson('/api/v2/admin/sms/settings/template-submit')
            ->assertOk()
            ->assertJsonPath('data.enabled', true);
    }
}
