<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Models\AdminUser;
use App\Models\Role;
use App\Models\SmsAccount;
use App\Models\SmsMessage;
use App\Models\SmsPricingRule;
use App\Models\SmsResourcePack;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Sms\SmsPackageGrantService;
use App\Services\Sms\SmsUpstreamResolver;
use App\Support\AdminPermissions;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Laravel\Sanctum\Sanctum;
use Tests\Fixtures\Sms\FakeSmsUpstreamSender;
use Tests\TestCase;

/**
 * 管理端短信接口：权限门、审核流、发放审计、监控口径。
 *
 * 重点验证「越权与提权」这条线：
 * - 没有 sms_package.adjust 的普通管理员不能发资源包（资金/资产写入）；
 * - 访客能看监控但不能审签名；
 * - 审核动作幂等（重复通过 → 409）。
 */
class AdminSmsApiTest extends TestCase
{
    use DatabaseTransactions;

    private function makeAdmin(string $roleName = 'admin'): AdminUser
    {
        $suffix = bin2hex(random_bytes(4));

        $role = Role::query()->create([
            'name' => 'role-'.$suffix,
            'label' => 'role-'.$suffix,
            'permissions' => AdminPermissions::adminDefaultPermissions(),
        ]);

        $admin = AdminUser::query()->create([
            'username' => 'admin-'.$suffix,
            'password' => 'Temp@123456',
            'name' => 'admin-'.$suffix,
            'status' => 1,
            'role_id' => (int) $role->id,
        ]);

        return $admin->refresh();
    }

    private function makeVisitor(): AdminUser
    {
        $suffix = bin2hex(random_bytes(4));

        $role = Role::query()->create([
            'name' => 'visitor-'.$suffix,
            'label' => 'visitor-'.$suffix,
            'permissions' => AdminPermissions::visitorPermissions(),
        ]);

        return AdminUser::query()->create([
            'username' => 'visitor-'.$suffix,
            'password' => 'Temp@123456',
            'name' => 'visitor-'.$suffix,
            'status' => 1,
            'role_id' => (int) $role->id,
        ])->refresh();
    }

    private function makeTenant(): User
    {
        $suffix = bin2hex(random_bytes(4));

        $user = User::query()->create([
            'email' => 'admin-sms-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'admin-sms-'.$suffix,
        ])->refresh();

        SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
        ]);

        return $user;
    }

    public function test_account_list_works_for_admin(): void
    {
        $admin = $this->makeAdmin();
        $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $this->getJson('/api/v2/admin/sms/accounts')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonStructure(['data' => ['list', 'total', 'page', 'page_size']]);
    }

    public function test_visitor_cannot_manage_accounts(): void
    {
        $visitor = $this->makeVisitor();
        Sanctum::actingAs($visitor, ['admin']);

        $this->patchJson('/api/v2/admin/sms/accounts/1', ['payg_enabled' => true])
            ->assertStatus(403)
            ->assertJsonPath('code', 40300);
    }

    public function test_package_grant_requires_dedicated_permission(): void
    {
        $admin = $this->makeAdmin(); // adminDefaultPermissions 不含 sms_package.adjust
        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $this->postJson('/api/v2/admin/sms/accounts/'.$tenant->id.'/package-grants', [
            'count' => 100,
            'valid_days' => 30,
            'remark' => '测试补偿',
        ])->assertStatus(403)->assertJsonPath('code', 40300);
    }

    public function test_package_grant_works_with_permission_and_writes_pack(): void
    {
        $suffix = bin2hex(random_bytes(4));
        $role = Role::query()->create([
            'name' => 'ops-'.$suffix,
            'label' => 'ops-'.$suffix,
            'permissions' => array_merge(AdminPermissions::adminDefaultPermissions(), [
                AdminPermissions::SMS_PACKAGE_ADJUST,
            ]),
        ]);
        $admin = AdminUser::query()->create([
            'username' => 'ops-'.$suffix,
            'password' => 'Temp@123456',
            'name' => 'ops-'.$suffix,
            'status' => 1,
            'role_id' => (int) $role->id,
        ])->refresh();

        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $this->postJson('/api/v2/admin/sms/accounts/'.$tenant->id.'/package-grants', [
            'count' => 500,
            'valid_days' => 90,
            'remark' => '客服补偿',
        ])->assertOk()->assertJsonPath('code', 0)->assertJsonPath('data.total_count', 500);

        $this->assertSame(1, SmsResourcePack::query()
            ->where('user_id', (int) $tenant->id)
            ->where('source', SmsResourcePack::SOURCE_ADMIN_GRANT)
            ->count());
    }

    public function test_signature_review_flow(): void
    {
        $admin = $this->makeAdmin();
        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $signature = SmsSignature::query()->create([
            'user_id' => (int) $tenant->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_PENDING,
            'submitted_at' => now(),
        ]);

        $this->getJson('/api/v2/admin/sms/signatures')
            ->assertOk()
            ->assertJsonPath('code', 0);

        $this->getJson('/api/v2/admin/sms/signatures/summary')
            ->assertOk()
            ->assertJsonPath('data.pending', 1);

        // 缺上游签名 ID 不允许通过：否则「已通过」的签名根本发不出去
        $this->postJson('/api/v2/admin/sms/signatures/'.$signature->id.'/approvals', [])
            ->assertStatus(422);

        $this->postJson('/api/v2/admin/sms/signatures/'.$signature->id.'/approvals', [
            'provider_sign_id' => 'SIGN-42',
            'provider_sign_name' => '创欧云',
        ])->assertOk()->assertJsonPath('data.status', 'approved')->assertJsonPath('data.sendable', true);

        // 重复通过：CAS 防并发，返回 409 而不是再写一次
        $this->postJson('/api/v2/admin/sms/signatures/'.$signature->id.'/approvals', [
            'provider_sign_id' => 'SIGN-43',
        ])->assertStatus(409)->assertJsonPath('code', 40900);
    }

    public function test_signature_reject_requires_reason(): void
    {
        $admin = $this->makeAdmin();
        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $signature = SmsSignature::query()->create([
            'user_id' => (int) $tenant->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_PENDING,
        ]);

        $this->postJson('/api/v2/admin/sms/signatures/'.$signature->id.'/rejections', [])
            ->assertStatus(422);

        $this->postJson('/api/v2/admin/sms/signatures/'.$signature->id.'/rejections', [
            'reason' => '签名与主体不一致',
        ])->assertOk()->assertJsonPath('data.status', 'rejected');
    }

    public function test_visitor_can_view_monitor_but_not_review_signatures(): void
    {
        $visitor = $this->makeVisitor();
        Sanctum::actingAs($visitor, ['admin']);

        $this->getJson('/api/v2/admin/sms/monitor/overview')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonStructure(['data' => ['totals', 'rates', 'active_tenants', 'anomaly_events']]);

        $this->getJson('/api/v2/admin/sms/signatures')
            ->assertStatus(403)
            ->assertJsonPath('code', 40300);
    }

    public function test_monitor_overview_rates_are_consistent(): void
    {
        $admin = $this->makeAdmin();
        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        SmsMessage::query()->create([
            'user_id' => (int) $tenant->id,
            'source' => SmsMessage::SOURCE_OPEN_API,
            'idempotency_key' => 'monitor-1',
            'content_rendered' => '正文',
            'total_count' => 10,
            'success_count' => 8,
            'failed_count' => 0,
            'blocked_count' => 2,
            'billable_count' => 8,
            'status' => SmsMessage::STATUS_PARTIAL,
            'created_at' => now(),
        ]);

        $response = $this->getJson('/api/v2/admin/sms/monitor/overview')->assertOk();

        // 成功率分母扣掉拦截数：8 / (10-2) = 1.0
        $this->assertSame(1.0, (float) $response->json('data.rates.success_rate'));
        $this->assertSame(0.2, (float) $response->json('data.rates.block_rate'));
        $this->assertSame(1, (int) $response->json('data.active_tenants'));
    }

    public function test_channel_requires_resolvable_sell_upstream(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        // 未注册任何售卖上游时，任何 provider_key 都不能建通道
        $this->postJson('/api/v2/admin/sms/channels', [
            'name' => '无上游通道',
            'provider_key' => 'definitely_not_a_provider',
            'provider_channel_id' => 1,
        ])->assertStatus(422)->assertJsonPath('code', 42200);

        // 注册一个售卖上游后，指向它的通道可以正常创建
        app(SmsUpstreamResolver::class)
            ->register(new FakeSmsUpstreamSender('mcloud'));

        $this->postJson('/api/v2/admin/sms/channels', [
            'name' => '正确通道',
            'provider_key' => 'mcloud',
            'provider_channel_id' => 2,
        ])->assertOk()->assertJsonPath('code', 0);
    }

    public function test_smart_check_global_settings_round_trip(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $this->getJson('/api/v2/admin/sms/settings/smart-check')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonStructure(['data' => ['observation_days', 'rules']]);

        $this->putJson('/api/v2/admin/sms/settings/smart-check', [
            'observation_days' => 14,
            'cooldown_hours' => 12,
            'rules' => [
                'hourly_surge' => ['threshold' => 200, 'multiplier' => 4],
            ],
        ])->assertOk()->assertJsonPath('data.observation_days', 14);
    }

    public function test_pricing_requires_zero_tier(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $this->putJson('/api/v2/admin/sms/pricing', [
            'default_unit_price_cents' => 7,
            'tiers' => [
                ['min_count' => 10000, 'unit_price_cents' => 4],
            ],
        ])->assertOk()->assertJsonPath('data.default_unit_price_cents', 7);

        // 0 档必须自动补上，否则小批量会命中「未定价」而无法按量发送
        $this->assertSame(2, SmsPricingRule::query()->where('scope', 'global')->count());
    }

    public function test_account_detail_includes_access_and_packages(): void
    {
        $admin = $this->makeAdmin();
        $tenant = $this->makeTenant();
        app(SmsPackageGrantService::class)->grantByAdmin($tenant, 300, 30, null, '测试');
        Sanctum::actingAs($admin, ['admin']);

        $this->getJson('/api/v2/admin/sms/accounts/'.$tenant->id)
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonStructure(['data' => ['account', 'packages', 'recent_charges', 'anti_abuse', 'smart_check', 'access']]);
    }

    public function test_account_detail_404_when_not_activated(): void
    {
        $admin = $this->makeAdmin();
        $suffix = bin2hex(random_bytes(4));
        $user = User::query()->create([
            'email' => 'no-sms-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'no-sms-'.$suffix,
        ]);
        Sanctum::actingAs($admin, ['admin']);

        $this->getJson('/api/v2/admin/sms/accounts/'.$user->id)
            ->assertStatus(404)
            ->assertJsonPath('code', 40400);
    }
}
