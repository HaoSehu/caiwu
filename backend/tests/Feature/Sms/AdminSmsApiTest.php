<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Models\AdminUser;
use App\Models\Role;
use App\Models\SmsAccount;
use App\Models\SmsChannel;
use App\Models\SmsMessage;
use App\Models\SmsPackageSku;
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

    public function test_signature_carrier_review_label_follows_provider(): void
    {
        // 「运营商审核」口径：MC 云（售卖）代报备，不涉及运营商审核；
        // 其它上游（直连运营商/自建通道）才走完整状态机。
        $this->assertFalse(SmsSignature::providerNeedsCarrierReview('mcloud'));
        $this->assertSame('无需运营商审核', SmsSignature::providerReviewLabel('mcloud', 'pending'));
        $this->assertSame('无需运营商审核', SmsSignature::providerReviewLabel('mcloud', 'approved'));

        $this->assertTrue(SmsSignature::providerNeedsCarrierReview('stay33'));
        $this->assertSame('运营商审核中', SmsSignature::providerReviewLabel('stay33', 'pending'));
        $this->assertSame('运营商审核通过', SmsSignature::providerReviewLabel('stay33', 'approved'));
        $this->assertSame('运营商驳回', SmsSignature::providerReviewLabel('stay33', 'rejected'));
        $this->assertSame('运营商已删除', SmsSignature::providerStatusLabel('deleted'));
        $this->assertSame('提交运营商失败', SmsSignature::providerStatusLabel('failed'));
        $this->assertSame('未提交运营商', SmsSignature::providerStatusLabel(''));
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

    /**
     * 通道测试发送必须显式带签名。
     *
     * 插件侧已不再保存「默认短信签名」，而上游每条短信都要求签名；
     * 缺签名时提前 42200 拒绝，而不是发一条注定被上游驳回的请求。
     */
    public function test_channel_test_send_requires_signature_and_passes_it_upstream(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $upstream = new FakeSmsUpstreamSender('mcloud');
        app(SmsUpstreamResolver::class)->register($upstream);

        $channel = SmsChannel::query()->create([
            'code' => 'CH-TEST-'.bin2hex(random_bytes(3)),
            'name' => '测试通道',
            'provider_key' => 'mcloud',
            'provider_channel_id' => 2,
            'status' => true,
            'priority' => 10,
            'weight' => 100,
            'price_cents_per_segment' => 0,
            'daily_cap' => 0,
        ]);

        $this->postJson("/api/v2/admin/sms/channels/{$channel->id}/test-sends", [
            'phone' => '13800138000',
        ])->assertStatus(422)->assertJsonPath('code', 42200);

        $this->assertCount(0, $upstream->messages, '缺签名时不得调用上游');

        $this->postJson("/api/v2/admin/sms/channels/{$channel->id}/test-sends", [
            'phone' => '13800138000',
            'signature' => '创欧云',
        ])->assertOk()->assertJsonPath('code', 0);

        $this->assertCount(1, $upstream->messages);
        $this->assertSame('创欧云', $upstream->messages[0]->option('sign_name'));
        $this->assertSame('2', $upstream->messages[0]->option('channel'));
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

    /**
     * 货架项必须自带售价。
     *
     * 短信是独立售卖域，价格收回在 SMS 自己的 price_cents 上，不再绑定商品。
     * 缺价会让货架显示 ¥0.00、用户点到下单才失败，必须在创建时就拦住。
     */
    public function test_package_sku_requires_price(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $this->postJson('/api/v2/admin/sms/package-skus', [
            'code' => 'SKU-NO-PRICE-'.bin2hex(random_bytes(3)),
            'name' => '未配价包',
            'count' => 1000,
            'valid_days' => 30,
        ])->assertStatus(422);
    }

    public function test_package_sku_rejects_zero_price(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $this->postJson('/api/v2/admin/sms/package-skus', [
            'code' => 'SKU-ZERO-'.bin2hex(random_bytes(3)),
            'name' => '零元包',
            'count' => 1000,
            'valid_days' => 30,
            'price_cents' => 0,
        ])->assertStatus(422);
    }

    public function test_package_sku_creates_without_product(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $code = 'SKU-OK-'.bin2hex(random_bytes(3));

        $this->postJson('/api/v2/admin/sms/package-skus', [
            'code' => $code,
            'name' => '1000 条 / 30 天',
            'count' => 1000,
            'valid_days' => 30,
            'price_cents' => 2900,
        ])->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonPath('data.price', '29.00')
            ->assertJsonPath('data.purchasable', true);

        // 独立售卖：货架项自带售价，且不产生任何商品行
        $this->assertDatabaseHas('sms_package_skus', [
            'code' => $code,
            'price_cents' => 2900,
        ]);
        $this->assertDatabaseMissing('products', [
            'name' => '1000 条 / 30 天',
        ]);
    }

    /**
     * 同一编码不能重复；不同货架项可以各自独立存在（不再受商品唯一性约束）。
     */
    public function test_package_sku_rejects_duplicate_code_but_allows_multiple_skus(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $code = 'SKU-DUP-'.bin2hex(random_bytes(3));
        $payload = [
            'code' => $code,
            'name' => '重复包',
            'count' => 1000,
            'valid_days' => 30,
            'price_cents' => 2900,
        ];

        $this->postJson('/api/v2/admin/sms/package-skus', $payload)->assertOk();

        $this->postJson('/api/v2/admin/sms/package-skus', $payload)
            ->assertStatus(422)
            ->assertJsonPath('code', 42200);

        // 换个编码即可并存，说明已无「一商品一包」限制。
        // 注意用 array_merge 而不是 `+`：后者保留左侧同名键，code 根本不会变。
        $this->postJson('/api/v2/admin/sms/package-skus', array_merge($payload, [
            'code' => 'SKU-DUP2-'.bin2hex(random_bytes(3)),
        ]))->assertOk();
    }

    private function makeSku(string $code, int $count, int $priceCents): SmsPackageSku
    {
        return SmsPackageSku::query()->create([
            'code' => $code,
            'name' => '1000 条 / 30 天',
            'count' => $count,
            'valid_days' => 30,
            'price_cents' => $priceCents,
            'status' => true,
            'sort_order' => 0,
            'description' => '测试货架项',
        ]);
    }

    private function makePackForSku(User $user, SmsPackageSku $sku): SmsResourcePack
    {
        return SmsResourcePack::query()->create([
            'user_id' => (int) $user->id,
            'package_no' => 'PKG'.strtoupper(bin2hex(random_bytes(4))),
            'sku_id' => (int) $sku->id,
            'source' => SmsResourcePack::SOURCE_PURCHASE,
            'name_snapshot' => (string) $sku->name,
            'total_count' => (int) $sku->count,
            'used_count' => 0,
            'remaining_count' => (int) $sku->count,
            'unit_price_cents' => (int) $sku->price_cents,
            'status' => SmsResourcePack::STATUS_ACTIVE,
            'effective_at' => now(),
            'expires_at' => now()->addDays((int) $sku->valid_days),
            'remark' => '',
        ]);
    }

    /**
     * 编辑货架项：改名/改量/改价生效，编码保持不可变（官网 /products/sms/{code} 靠它定位），
     * 已发放的资源包用的是发放时快照，不会因改价改量而回溯。
     */
    public function test_package_sku_update_keeps_code_and_leaves_existing_packs_untouched(): void
    {
        $admin = $this->makeAdmin();
        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $sku = $this->makeSku('SKU-EDIT-'.bin2hex(random_bytes(3)), 1000, 2900);
        $originalName = (string) $sku->name;
        $pack = $this->makePackForSku($tenant, $sku);

        $this->putJson('/api/v2/admin/sms/package-skus/'.$sku->id, [
            // code 传了也不应生效：改码会让已发出去的链接全部失效
            'code' => 'SKU-HACKED',
            'name' => '2000 条 / 60 天',
            'count' => 2000,
            'valid_days' => 60,
            'price_cents' => 3900,
        ])->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonPath('data.code', (string) $sku->code)
            ->assertJsonPath('data.price', '39.00');

        $fresh = $sku->fresh();
        $this->assertSame(2000, (int) $fresh->count);
        $this->assertSame(60, (int) $fresh->valid_days);
        $this->assertSame(3900, (int) $fresh->price_cents);
        $this->assertSame((string) $sku->code, (string) $fresh->code);

        $pack->refresh();
        $this->assertSame(1000, (int) $pack->total_count);
        $this->assertSame(2900, (int) $pack->unit_price_cents);
        $this->assertSame($originalName, (string) $pack->name_snapshot);
    }

    /**
     * 没卖过的货架项：删除是真删，不留下废行。
     */
    public function test_package_sku_delete_removes_row_when_never_purchased(): void
    {
        $admin = $this->makeAdmin();
        Sanctum::actingAs($admin, ['admin']);

        $sku = $this->makeSku('SKU-DEL-'.bin2hex(random_bytes(3)), 1000, 2900);

        $this->deleteJson('/api/v2/admin/sms/package-skus/'.$sku->id)
            ->assertOk()
            ->assertJsonPath('data.mode', 'deleted');

        $this->assertDatabaseMissing('sms_package_skus', ['id' => $sku->id]);
    }

    /**
     * 已有售出资源包：删除降级为下架，
     * 既让货架不再展示，又保住 sku_id 关系（客服按包号溯源、运营统计销量都靠它）。
     */
    public function test_package_sku_delete_downgrades_to_offline_when_packs_exist(): void
    {
        $admin = $this->makeAdmin();
        $tenant = $this->makeTenant();
        Sanctum::actingAs($admin, ['admin']);

        $sku = $this->makeSku('SKU-OFF-'.bin2hex(random_bytes(3)), 500, 1900);
        $pack = $this->makePackForSku($tenant, $sku);

        $this->deleteJson('/api/v2/admin/sms/package-skus/'.$sku->id)
            ->assertOk()
            ->assertJsonPath('data.mode', 'offline');

        $fresh = $sku->fresh();
        $this->assertNotNull($fresh);
        $this->assertFalse((bool) $fresh->status);

        // 存量包与快照完整保留
        $this->assertDatabaseHas('sms_resource_packs', ['id' => $pack->id, 'sku_id' => $sku->id]);
        $remaining = (int) $pack->fresh()->remaining_count;
        $this->assertSame(500, $remaining);
    }
}
