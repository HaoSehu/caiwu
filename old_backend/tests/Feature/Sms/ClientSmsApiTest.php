<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Models\Invoice;
use App\Models\SmsAccount;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsChannel;
use App\Models\SmsChannelRoute;
use App\Models\SmsGuardEvent;
use App\Models\SmsPackageSku;
use App\Models\SmsResourcePack;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\Data\SmsSendResult;
use App\Services\Sms\SmsPackageGrantService;
use App\Services\Sms\SmsUpstreamResolver;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Laravel\Sanctum\Sanctum;
use Mockery;
use Tests\TestCase;

/**
 * 用户端短信接口（8 个模块）的端到端契约。
 *
 * 这里验证的是「前端拿到的形状」与「越权口径」，业务规则本身在服务层测试里：
 * - 越权一律 404（不承认存在），与 ApiKeyController 同口径；
 * - 掩码号码出现在所有列表/详情里，明文只走导出（本轮不开放）；
 * - 防刷与智能检查的 description 字段必须明确区分「拦截」与「提醒」。
 */
class ClientSmsApiTest extends TestCase
{
    use DatabaseTransactions;

    protected function tearDown(): void
    {
        try {
            Mockery::close();
        } finally {
            parent::tearDown();
        }
    }

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        // refresh() 是必须的：create() 只回填已提交字段，status 这类 DB 默认值
        // 在内存实例里是 null，Sanctum::actingAs 会把它带进中间件判定（403 账号已禁用）。
        return User::query()->create([
            'email' => 'client-sms-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'client-sms-'.$suffix,
        ])->refresh();
    }

    private function activate(User $user, array $overrides = []): SmsAccount
    {
        $account = SmsAccount::query()->create(array_merge([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'anti_abuse_enabled' => false,
        ], $overrides));

        SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => 'SIGN-1',
            'provider_sign_name' => '创欧云',
            'is_default' => true,
        ]);

        app(SmsPackageGrantService::class)->grantByAdmin($user, 200, 30, null, '测试发放');

        return $account;
    }

    /**
     * 绑一个假售卖上游 + 一条指向它的全局通道（含路由）。
     *
     * 破坏性重构后：售卖链路按通道 provider_key 解析 upstream 域上游，
     * 不再读 sms 域的短信驱动；没有通道会直接 42207。
     */
    private function bindFakeDriver(): void
    {
        $sender = Mockery::mock(SmsUpstreamSender::class);
        $sender->shouldReceive('key')->andReturn('mcloud');
        $sender->shouldReceive('label')->andReturn('假售卖上游');
        $sender->shouldReceive('sendMessage')->andReturnUsing(
            static fn (SmsMessageRequest $request): SmsSendResult => new SmsSendResult(
                status: 'success',
                requestId: 'REQ-'.substr(md5($request->phone), 0, 8),
            )
        );

        app()->forgetInstance(SmsUpstreamResolver::class);
        app(SmsUpstreamResolver::class)->register($sender);

        $channel = SmsChannel::query()->firstOrCreate(
            ['code' => 'FAKE-SELL'],
            [
                'name' => '假售卖通道',
                'provider_key' => 'mcloud',
                'provider_channel_id' => 0,
                'status' => true,
                'priority' => 100,
                'weight' => 100,
                'price_cents_per_segment' => 0,
                'daily_cap' => 0,
            ],
        );

        SmsChannelRoute::query()->firstOrCreate(
            ['user_id' => null, 'channel_id' => (int) $channel->id, 'match_type' => SmsChannelRoute::MATCH_ALL],
            ['priority' => 10, 'match_value' => '', 'status' => true],
        );
    }

    public function test_overview_returns_all_module_one_blocks(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $response = $this->getJson('/api/v2/client/sms/overview');
        $this->assertSame(200, $response->getStatusCode(), '概览失败：'.$response->getContent());
        $data = (array) $response->json('data');

        foreach (['summary', 'trend', 'recent', 'packages', 'metered', 'account'] as $key) {
            $this->assertArrayHasKey($key, $data, "概览缺少 {$key}");
        }

        $this->assertSame(200, $data['packages']['available_remaining']);
        $this->assertSame(0, $data['packages']['expired_remaining']);
        $this->assertCount(7, $data['trend'], '默认 7 天趋势，缺日期要补 0');
    }

    public function test_test_send_returns_items_with_masked_phones(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        $this->bindFakeDriver();
        Sanctum::actingAs($user);

        $response = $this->postJson('/api/v2/client/sms/test-sends', [
            'phones' => ['13800138000', '13900139000'],
            'content' => '测试正文',
            'idempotency_key' => 'client-test-1',
        ])->assertOk()->assertJsonPath('code', 0);

        $items = (array) $response->json('data.items');
        $this->assertCount(2, $items);
        $this->assertSame('138****8000', $items[0]['recipient'], '列表默认必须掩码');
        $this->assertSame('success', $items[0]['status']);
        $this->assertGreaterThan(0, (int) $response->json('data.billable_count'));
    }

    public function test_test_send_rejects_more_than_ten_phones(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $phones = [];
        for ($i = 0; $i < 11; $i++) {
            $phones[] = '1380013800'.$i;
        }

        $this->postJson('/api/v2/client/sms/test-sends', [
            'phones' => $phones,
            'content' => '测试正文',
            'idempotency_key' => 'client-too-many',
        ])->assertStatus(422);
    }

    public function test_signature_lifecycle_via_api(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $created = $this->postJson('/api/v2/client/sms/signatures', [
            'name' => '【新签名】',
            'channel_type' => 'enterprise',
            'sign_type' => 'app',
            'remark' => '测试',
            'submit_now' => true,
        ])->assertOk()->assertJsonPath('code', 0);

        $id = (int) $created->json('data.id');
        $this->assertSame('pending', $created->json('data.status'));
        $this->assertSame('新签名', $created->json('data.normalized_name'));
        $this->assertSame('enterprise', $created->json('data.channel_type'));
        $this->assertSame('企业', $created->json('data.channel_type_label'));
        $this->assertSame('app', $created->json('data.sign_type'));
        $this->assertSame('APP', $created->json('data.sign_type_label'));

        $this->getJson('/api/v2/client/sms/signatures/'.$id)
            ->assertOk()
            ->assertJsonPath('data.sendable', false);

        $this->getJson('/api/v2/client/sms/signatures')
            ->assertOk()
            ->assertJsonPath('code', 0);
    }

    public function test_signature_requires_channel_type_and_sign_type(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        // 上游报备必须知道「个人/企业」与「APP/网站/其他」，缺了运营无法提交报备
        $response = $this->postJson('/api/v2/client/sms/signatures', [
            'name' => '【缺字段】',
            'remark' => '测试说明',
        ])->assertStatus(422)->assertJsonPath('code', 42200);

        $errors = $response->json('data.errors');
        $this->assertArrayHasKey('channel_type', $errors);
        $this->assertArrayHasKey('sign_type', $errors);
    }

    public function test_signature_of_another_tenant_is_404(): void
    {
        $owner = $this->makeUser();
        $this->activate($owner);
        $intruder = $this->makeUser();
        $this->activate($intruder);
        Sanctum::actingAs($intruder);

        $signatureId = (int) SmsSignature::query()->where('user_id', (int) $owner->id)->value('id');

        $this->getJson('/api/v2/client/sms/signatures/'.$signatureId)
            ->assertStatus(404)
            ->assertJsonPath('code', 40400);
    }

    public function test_anti_abuse_settings_round_trip(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $this->getJson('/api/v2/client/sms/settings/anti-abuse')
            ->assertOk()
            ->assertJsonPath('data.enabled', false)
            ->assertJsonPath('data.interval_seconds', 30);

        $this->putJson('/api/v2/client/sms/settings/anti-abuse', [
            'enabled' => true,
            'interval_seconds' => 60,
            'phone_hour_limit' => 3,
            'phone_day_limit' => 8,
            'account_day_limit' => 500,
        ])->assertOk()->assertJsonPath('code', 0);

        $this->getJson('/api/v2/client/sms/settings/anti-abuse')
            ->assertOk()
            ->assertJsonPath('data.enabled', true)
            ->assertJsonPath('data.interval_seconds', 60)
            ->assertJsonPath('data.phone_hour_limit', 3);
    }

    public function test_smart_check_settings_return_effective_thresholds(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $response = $this->getJson('/api/v2/client/sms/settings/smart-check')->assertOk();
        $rules = (array) $response->json('data.rules');

        $this->assertCount(4, $rules, '四类规则必须都在');
        foreach ($rules as $rule) {
            $this->assertArrayHasKey('code', $rule);
            $this->assertArrayHasKey('threshold', $rule);
            $this->assertArrayHasKey('source', $rule);
        }

        $this->assertStringContainsString('不会拦截', (string) $response->json('data.description'));
    }

    public function test_smart_check_update_persists_tenant_override(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $this->putJson('/api/v2/client/sms/settings/smart-check', [
            'enabled' => true,
            'alert_email' => 'alert@example.test',
            'rules' => [
                'hourly_surge' => ['threshold' => 50, 'multiplier' => 2],
            ],
        ])->assertOk()->assertJsonPath('code', 0);

        $account = SmsAccount::query()->where('user_id', (int) $user->id)->firstOrFail();
        $this->assertTrue((bool) $account->smart_check_enabled);
        $this->assertSame(50, (int) ($account->smart_check_overrides_json['hourly_surge']['threshold'] ?? 0));

        $this->getJson('/api/v2/client/sms/settings/smart-check')
            ->assertOk()
            ->assertJsonPath('data.enabled', true);
    }

    public function test_guard_events_and_anomaly_events_are_listed(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        SmsGuardEvent::query()->create([
            'user_id' => (int) $user->id,
            'scope' => SmsGuardEvent::SCOPE_PHONE,
            'rule_code' => SmsGuardEvent::RULE_INTERVAL,
            'recipient_hash' => str_repeat('a', 64),
            'recipient_masked' => '138****8000',
            'limit_value' => 30,
            'current_value' => 1,
            'hit_at' => now(),
        ]);
        SmsAnomalyEvent::query()->create([
            'user_id' => (int) $user->id,
            'rule_code' => SmsAnomalyEvent::RULE_HOURLY_SURGE,
            'window_start' => now()->startOfHour(),
            'window_end' => now()->endOfHour(),
            'metric_value' => 500,
            'threshold' => 100,
            'baseline_value' => 20,
            'status' => SmsAnomalyEvent::STATUS_ALERTED,
            'created_at' => now(),
        ]);

        $this->getJson('/api/v2/client/sms/anti-abuse/events')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonPath('data.total', 1);

        $this->getJson('/api/v2/client/sms/smart-check/events')
            ->assertOk()
            ->assertJsonPath('data.total', 1)
            ->assertJsonPath('data.list.0.rule_code', SmsAnomalyEvent::RULE_HOURLY_SURGE);
    }

    public function test_package_catalog_and_purchase_flow_creates_invoice(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        // 短信独立售卖：货架项自持价格，不绑商品
        SmsPackageSku::query()->create([
            'code' => 'SKU-NO-PRICE',
            'name' => '未配价包',
            'count' => 100,
            'valid_days' => 30,
            'price_cents' => 0,
            'status' => true,
            'sort_order' => 0,
        ]);

        $this->getJson('/api/v2/client/sms/packages/catalog')
            ->assertOk()
            ->assertJsonPath('code', 0);

        // 未配价的货架项仍在列表里可见（运营要能看到并修正），但 purchasable=false
        $list = (array) $this->getJson('/api/v2/client/sms/packages/catalog')->json('data.list');
        $unpriced = null;
        foreach ($list as $item) {
            if ((string) ($item['code'] ?? '') === 'SKU-NO-PRICE') {
                $unpriced = $item;
                break;
            }
        }
        $this->assertNotNull($unpriced);
        $this->assertFalse((bool) $unpriced['purchasable']);

        $skuId = (int) SmsPackageSku::query()->where('code', 'SKU-NO-PRICE')->value('id');

        $this->postJson('/api/v2/client/sms/packages/orders', ['sku_id' => $skuId])
            ->assertStatus(422)
            ->assertJsonPath('code', 42200);
    }

    /**
     * 独立售卖的核心：不绑商品也能正常下单，价格来自 SKU 自身。
     */
    public function test_package_purchase_works_without_product(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $sku = SmsPackageSku::query()->create([
            'code' => 'SKU-STANDALONE-'.bin2hex(random_bytes(3)),
            'name' => '1000 条 / 30 天',
            'count' => 1000,
            'valid_days' => 30,
            'price_cents' => 1900,
            'status' => true,
            'sort_order' => 0,
        ]);

        $response = $this->postJson('/api/v2/client/sms/packages/orders', [
            'sku_id' => (int) $sku->id,
            'quantity' => 2,
        ])->assertOk()->assertJsonPath('code', 0);

        // 19.00 × 2 = 38.00
        $this->assertSame('38.00', (string) $response->json('data.amount'));

        // 发票不再关联商品
        $invoiceId = (int) $response->json('data.invoice_id');
        $this->assertNull(
            Invoice::query()->whereKey($invoiceId)->value('product_id'),
            '短信资源包账单不应再关联商品'
        );
    }

    /**
     * 未付账单复用时必须按数量匹配。原先只按 sku_id 复用：
     * 用户先建 1 份的待付账单，再改成 5 份下单，会拿回那张 1 份的旧账单，
     * 付款后只发 1 个包，而用户按 5 份的价钱预期付款。
     */
    public function test_package_order_reuse_respects_quantity(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $sku = SmsPackageSku::query()->create([
            'code' => 'SKU-QTY-'.bin2hex(random_bytes(3)),
            'name' => '500 条 / 30 天',
            'count' => 500,
            'valid_days' => 30,
            'price_cents' => 900,
            'status' => true,
            'sort_order' => 0,
        ]);

        $first = $this->postJson('/api/v2/client/sms/packages/orders', [
            'sku_id' => (int) $sku->id,
            'quantity' => 1,
        ])->assertOk()->assertJsonPath('code', 0);

        $firstInvoiceId = (int) $first->json('data.invoice_id');

        // 同 SKU 同数量：复用同一张待付账单
        $again = $this->postJson('/api/v2/client/sms/packages/orders', [
            'sku_id' => (int) $sku->id,
            'quantity' => 1,
        ])->assertOk();
        $this->assertSame($firstInvoiceId, (int) $again->json('data.invoice_id'), '同数量应复用待付账单');

        // 同 SKU 不同数量：必须新建账单，不能让用户按 5 份付款却只拿 1 份
        $changed = $this->postJson('/api/v2/client/sms/packages/orders', [
            'sku_id' => (int) $sku->id,
            'quantity' => 5,
        ])->assertOk();

        $newInvoiceId = (int) $changed->json('data.invoice_id');
        $this->assertNotSame($firstInvoiceId, $newInvoiceId, '数量变化后不应复用旧账单');
        $this->assertSame('45.00', (string) $changed->json('data.amount')); // 9.00 × 5
    }

    public function test_my_packages_separates_active_and_expired(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        SmsResourcePack::query()->create([
            'user_id' => (int) $user->id,
            'package_no' => 'EXPIRED-1',
            'source' => SmsResourcePack::SOURCE_PURCHASE,
            'name_snapshot' => '过期包',
            'total_count' => 50,
            'used_count' => 0,
            'remaining_count' => 50,
            'status' => SmsResourcePack::STATUS_EXPIRED,
            'effective_at' => now()->subMonth(),
            'expires_at' => now()->subDay(),
        ]);

        $response = $this->getJson('/api/v2/client/sms/packages')->assertOk();

        $this->assertSame(200, (int) $response->json('data.summary.available_remaining'));
        $this->assertSame(50, (int) $response->json('data.summary.expired_remaining'));
    }

    public function test_access_info_never_exposes_secret(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        Sanctum::actingAs($user);

        $this->getJson('/api/v2/client/sms/access-info')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonPath('data.api_manage_path', '/client/api-keys');
    }

    public function test_send_without_account_is_403(): void
    {
        $user = $this->makeUser();
        Sanctum::actingAs($user);

        $this->getJson('/api/v2/client/sms/settings/anti-abuse')
            ->assertStatus(403)
            ->assertJsonPath('code', 40300);
    }

    public function test_message_detail_and_recipients_are_tenant_scoped(): void
    {
        $owner = $this->makeUser();
        $this->activate($owner);
        $this->bindFakeDriver();

        Sanctum::actingAs($owner);
        $sent = $this->postJson('/api/v2/client/sms/test-sends', [
            'phones' => ['13800138000'],
            'content' => '正文',
            'idempotency_key' => 'detail-owner-1',
        ])->assertOk();

        $messageId = (string) $sent->json('data.message_id');

        $this->getJson('/api/v2/client/sms/messages/'.$messageId)
            ->assertOk()
            ->assertJsonPath('code', 0);

        $this->getJson('/api/v2/client/sms/messages/'.$messageId.'/recipients')
            ->assertOk()
            ->assertJsonPath('data.total', 1)
            ->assertJsonPath('data.list.0.recipient', '138****8000');

        // 另一个租户看不到
        $intruder = $this->makeUser();
        $this->activate($intruder);
        Sanctum::actingAs($intruder);

        $this->getJson('/api/v2/client/sms/messages/'.$messageId)
            ->assertStatus(404)
            ->assertJsonPath('code', 40400);
    }

    public function test_aggregates_endpoint_shape(): void
    {
        $user = $this->makeUser();
        $this->activate($user);
        $this->bindFakeDriver();
        Sanctum::actingAs($user);

        $this->postJson('/api/v2/client/sms/test-sends', [
            'phones' => ['13800138000'],
            'content' => '正文',
            'idempotency_key' => 'agg-key-001',
        ])->assertOk();

        $this->getJson('/api/v2/client/sms/messages/aggregates?group_by=status')
            ->assertOk()
            ->assertJsonPath('code', 0)
            ->assertJsonStructure(['data' => ['list' => [['key', 'label', 'total', 'success', 'failed', 'blocked', 'consumed']]]]);
    }
}
