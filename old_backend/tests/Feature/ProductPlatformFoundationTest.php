<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Exceptions\BusinessException;
use App\Models\CatalogAttributeSchema;
use App\Models\CustomerMenuProfile;
use App\Models\Product;
use App\Models\ProductRelease;
use App\Models\ProductTypeRecord;
use App\Models\ReleaseRollout;
use App\Models\ThirdProductGroup;
use App\Models\User;
use App\Services\ClientServiceConsole\ConsoleActionPolicy;
use App\Services\ProductCatalog\AttributeSchemaValidator;
use App\Services\ProductCatalog\ProductCategoryService;
use App\Services\ProductCatalog\ProductReleaseService;
use App\Services\ProductCatalog\ProductTypeResolver;
use App\Services\ProductCatalog\ReleaseResolver;
use App\Services\ProductCatalog\TemplateRegistry;
use App\Services\Provisioning\ProvisionPlanBuilder;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 多品类平台地基的行为契约（2026-11-14）。
 *
 * 覆盖：类型解析以列值为权威、模板注册表 fail-closed、发布包不可变与回滚、
 * 灰度稳定分桶、审批内容指纹与自审限制、属性 Schema 声明式校验、履约计划冻结。
 */
class ProductPlatformFoundationTest extends TestCase
{
    use DatabaseTransactions;

    private function productWithType(string $type, string $consoleTemplate = 'compute'): Product
    {
        // 测试库由 migrate:fresh 重建，不保证有种子分组；自建三级链路，避免依赖环境数据。
        $group = ThirdProductGroup::query()->first();

        if (! $group instanceof ThirdProductGroup) {
            $service = app(ProductCategoryService::class);
            $first = $service->createCategory(['level' => 1, 'name' => '测试一级-'.uniqid(), 'code' => 'test_first_'.uniqid()]);
            $second = $service->createCategory([
                'level' => 2,
                'name' => '测试二级',
                'first_product_group_id' => (int) $first['id'],
            ]);
            $third = $service->createCategory([
                'level' => 3,
                'name' => '测试三级',
                'second_product_group_id' => (int) $second['id'],
            ]);

            $group = ThirdProductGroup::query()->findOrFail((int) $third['id']);
        }

        return Product::query()->create([
            'product_group_id' => (int) $group->id,
            'product_type' => $type,
            'service_type_code' => $type,
            'console_template' => $consoleTemplate,
            'name' => '测试商品-'.uniqid(),
            'pricing' => ['monthly' => '10.00'],
            'config_options' => [],
            'status' => 1,
        ]);
    }

    public function test_stored_product_type_wins_over_first_group(): void
    {
        // 破坏性重构的核心：列值是权威。一级分组如果写了别的类型，也不能覆盖列值。
        $product = $this->productWithType('cloud_server');

        $firstGroup = $product->productGroup?->secondProductGroup?->firstProductGroup;
        if ($firstGroup !== null) {
            $firstGroup->forceFill(['product_type' => 'cdn'])->save();
            $product->unsetRelation('productGroup');
        }

        $resolver = app(ProductTypeResolver::class);

        $this->assertSame('cloud_server', $resolver->resolveForProduct($product->fresh()));

        if ($firstGroup !== null) {
            $firstGroup->forceFill(['product_type' => 'cloud_server'])->save();
        }
    }

    public function test_unregistered_console_template_is_fail_closed(): void
    {
        $product = $this->productWithType('cloud_server', 'unregistered_xyz');
        $user = User::factory()->create();
        $service = $product->services()->create([
            'user_id' => (int) $user->id,
            'name' => 'svc',
            'domain' => 'x.test',
            'billing_cycle' => 'monthly',
            'amount' => 10,
            'status' => 1,
        ]);

        $policy = app(ConsoleActionPolicy::class)->resolve($service, 'active', 'on', true, true, true);

        $this->assertFalse($policy['console_available']);
        $this->assertSame('console_template_unregistered', $policy['reason']);
        $this->assertSame([], $policy['action_keys']);
        $this->assertSame([], $policy['visible_screens']);
    }

    public function test_console_policy_uses_registered_template_screens(): void
    {
        $product = $this->productWithType('cloud_server', 'port_mapping');
        $user = User::factory()->create();
        $service = $product->services()->create([
            'user_id' => (int) $user->id,
            'name' => 'svc',
            'domain' => 'x.test',
            'billing_cycle' => 'monthly',
            'amount' => 10,
            'status' => 1,
        ]);

        $policy = app(ConsoleActionPolicy::class)->resolve($service, 'active', 'on', true, true, true);

        $this->assertTrue($policy['console_available']);
        $this->assertContains('nat', $policy['visible_screens']);
        $this->assertTrue($policy['allowed_actions']['power']);
    }

    public function test_disabled_template_key_is_rejected_by_registry(): void
    {
        $registry = app(TemplateRegistry::class);

        $this->expectException(BusinessException::class);
        $registry->assertConsoleKey('not_registered_at_all');
    }

    public function test_release_snapshot_is_immutable_and_rollback_restores_pointer(): void
    {
        $product = $this->productWithType('cloud_server');
        $service = app(ProductReleaseService::class);

        $first = $service->snapshotFromProduct($product, 1, 'tester', 'v1');
        $product->refresh();

        $this->assertSame((int) $first->id, (int) $product->active_release_id);

        // 改价后再发布，产生新版本，旧版本变为 SUPERSEDED
        $product->forceFill(['pricing' => ['monthly' => '20.00']])->save();
        $second = $service->snapshotFromProduct($product->fresh(), 1, 'tester', 'v2');
        $product->refresh();

        $this->assertSame((int) $second->id, (int) $product->active_release_id);
        $this->assertSame(ProductRelease::STATUS_SUPERSEDED, $first->fresh()->status);
        // 旧版本内容没被改写
        $this->assertSame('10.00', (string) ($first->fresh()->manifest_json['pricing']['monthly'] ?? ''));

        // 回滚切回旧版本
        $service->rollback($product->fresh(), (int) $first->id, 1, 'tester', 'rollback');
        $product->refresh();

        $this->assertSame((int) $first->id, (int) $product->active_release_id);
        $this->assertSame(ProductRelease::STATUS_PUBLISHED, $first->fresh()->status);
    }

    public function test_rollout_percent_is_stable_for_same_user(): void
    {
        $product = $this->productWithType('cloud_server');
        $release = app(ProductReleaseService::class)->snapshotFromProduct($product, 1, 'tester');

        $rollout = new ReleaseRollout([
            'release_id' => (int) $release->id,
            'scope_type' => ReleaseRollout::SCOPE_PERCENT,
            'percentage' => 50,
            'is_enabled' => true,
        ]);

        $first = $rollout->matches(12345, 'personal', '');
        $second = $rollout->matches(12345, 'personal', '');

        $this->assertSame($first, $second, '同一用户同一发布包的分桶必须稳定');
    }

    public function test_rollout_whitelist_only_matches_listed_users(): void
    {
        $product = $this->productWithType('cloud_server');
        $release = app(ProductReleaseService::class)->snapshotFromProduct($product, 1, 'tester');

        $rollout = new ReleaseRollout([
            'release_id' => (int) $release->id,
            'scope_type' => ReleaseRollout::SCOPE_USER,
            'scope_value' => [7, 9],
            'percentage' => 100,
            'is_enabled' => true,
        ]);

        $this->assertTrue($rollout->matches(7, 'personal', ''));
        $this->assertFalse($rollout->matches(8, 'personal', ''));
    }

    public function test_release_resolver_returns_null_without_active_release(): void
    {
        $product = $this->productWithType('cloud_server');
        $product->forceFill(['active_release_id' => null])->save();

        $resolved = app(ReleaseResolver::class)->resolve($product->fresh());

        $this->assertNull($resolved['release']);
        $this->assertNull($resolved['release_id']);
        $this->assertSame('no_active_release', $resolved['hit_reason']);
    }

    public function test_approval_payload_hash_mismatch_blocks_approve(): void
    {
        $product = $this->productWithType('cloud_server');
        $service = app(ProductReleaseService::class);

        $published = $service->snapshotFromProduct($product, 1, 'tester');
        // 造一个草稿版本用于审批
        $draft = ProductRelease::query()->create([
            'product_id' => (int) $product->id,
            'version' => ((int) ProductRelease::query()->where('product_id', $product->id)->max('version')) + 1,
            'manifest_json' => (array) $published->manifest_json,
            'checksum' => (string) $published->checksum,
            'status' => ProductRelease::STATUS_DRAFT,
        ]);

        $approval = $service->submitForReview($draft, 2, 'submitter', 'submit');

        // 提交后篡改内容，审批必须失败
        $draft->forceFill(['checksum' => hash('sha256', 'tampered')])->save();

        $this->expectException(BusinessException::class);
        $service->approve($approval->fresh(), 3, 'approver', 'ok');
    }

    public function test_high_risk_release_cannot_be_self_approved(): void
    {
        $product = $this->productWithType('cloud_server');
        $service = app(ProductReleaseService::class);

        $service->snapshotFromProduct($product, 1, 'tester');

        $draft = ProductRelease::query()->create([
            'product_id' => (int) $product->id,
            'version' => ((int) ProductRelease::query()->where('product_id', $product->id)->max('version')) + 1,
            'manifest_json' => array_merge(
                (array) $product->fresh()->pricing,
                ['pricing' => ['monthly' => '99.00']]
            ),
            'checksum' => hash('sha256', 'high-risk'),
            'status' => ProductRelease::STATUS_DRAFT,
        ]);

        $approval = $service->submitForReview($draft, 2, 'submitter');

        $this->assertSame('high', $approval->risk_level);

        $this->expectException(BusinessException::class);
        $service->approve($approval->fresh(), 2, 'submitter', 'self approve');
    }

    /**
     * 中风险同样禁止自审。原实现只对 high 抛错，medium 走进同一个 if 却什么都不做，
     * 等于把「模板/配置类改动」的自审悄悄放行。
     */
    public function test_medium_risk_release_cannot_be_self_approved(): void
    {
        $product = $this->productWithType('cloud_server');
        $service = app(ProductReleaseService::class);

        $service->snapshotFromProduct($product, 1, 'tester');
        $previous = ProductRelease::query()
            ->where('product_id', (int) $product->id)
            ->orderByDesc('version')
            ->firstOrFail();

        // 只改 mediumRiskKeys 里的键，价格等高风险字段保持与上一版一致
        $manifest = (array) $previous->manifest_json;
        $manifest['console_template_key'] = (string) ($manifest['console_template_key'] ?? 'compute').'_alt';

        $draft = ProductRelease::query()->create([
            'product_id' => (int) $product->id,
            'version' => ((int) $previous->version) + 1,
            'manifest_json' => $manifest,
            'checksum' => hash('sha256', 'medium-risk'),
            'status' => ProductRelease::STATUS_DRAFT,
        ]);

        $approval = $service->submitForReview($draft, 2, 'submitter');
        $this->assertSame('medium', $approval->risk_level);

        $this->expectException(BusinessException::class);
        $service->approve($approval->fresh(), 2, 'submitter', 'self approve');
    }

    public function test_attribute_schema_enforces_required_and_range(): void
    {
        $type = ProductTypeRecord::query()->where('code', 'cloud_server')->first();
        $this->assertNotNull($type);

        CatalogAttributeSchema::query()
            ->where('product_type_code', 'cloud_server')
            ->update(['is_active' => false]);

        $schema = CatalogAttributeSchema::query()->create([
            'product_type_code' => 'cloud_server',
            'version' => 9999,
            'schema_json' => [
                ['code' => 'cpu', 'label' => 'CPU', 'data_type' => 'integer', 'required' => true, 'min' => 1, 'max' => 8],
            ],
            'is_active' => true,
        ]);

        $validator = app(AttributeSchemaValidator::class);

        try {
            $this->expectException(BusinessException::class);
            $validator->validate('cloud_server', []);
        } finally {
            $schema->forceFill(['is_active' => false])->save();
            CatalogAttributeSchema::query()
                ->where('product_type_code', 'cloud_server')
                ->where('version', '<>', 9999)
                ->update(['is_active' => false]);
        }
    }

    public function test_attribute_schema_rejects_out_of_range_value(): void
    {
        CatalogAttributeSchema::query()
            ->where('product_type_code', 'cloud_server')
            ->update(['is_active' => false]);

        $schema = CatalogAttributeSchema::query()->create([
            'product_type_code' => 'cloud_server',
            'version' => 9998,
            'schema_json' => [
                ['code' => 'cpu', 'label' => 'CPU', 'data_type' => 'integer', 'required' => true, 'min' => 1, 'max' => 8],
            ],
            'is_active' => true,
        ]);

        $validator = app(AttributeSchemaValidator::class);

        try {
            $this->expectException(BusinessException::class);
            $validator->validate('cloud_server', ['cpu' => 99]);
        } finally {
            $schema->forceFill(['is_active' => false])->save();
        }
    }

    public function test_attribute_schema_allows_when_no_active_schema(): void
    {
        CatalogAttributeSchema::query()
            ->where('product_type_code', 'cloud_server')
            ->update(['is_active' => false]);

        // 无 Schema 时必须放行：存量商品尚未建 Schema，不能因此拒绝下单
        app(AttributeSchemaValidator::class)->validate('cloud_server', []);

        $this->assertTrue(true);
    }

    public function test_provision_plan_freezes_option_map(): void
    {
        $product = $this->productWithType('cloud_server');
        $product->forceFill([
            'config_options' => [
                ['id' => 11, 'field' => 'cpu', 'option_type' => 4],
            ],
        ])->save();

        $builder = app(ProvisionPlanBuilder::class);

        $plan = $builder->build(
            $product->fresh(),
            ['cpu' => 4, 'hostname' => 'web01'],
            'web01',
            99,
            'cloud_server',
            static fn (array $item): int => (int) ($item['id'] ?? 0),
            static fn (array $item, mixed $selected): ?int => null,
            static fn (array $item): string => (string) ($item['field'] ?? ''),
            [4],
        );

        $this->assertSame(ProvisionPlanBuilder::SCHEMA_VERSION, $plan['schema_version']);
        $this->assertSame(['11' => 4], $plan['option_map']);
        $this->assertSame('web01', $plan['hostname']);
        $this->assertSame(99, $plan['release_id']);
    }

    public function test_provision_plan_rejects_wrong_schema_version(): void
    {
        $product = $this->productWithType('cloud_server');
        $user = User::factory()->create();
        $order = $product->orders()->create([
            'order_no' => 'T'.uniqid(),
            'user_id' => (int) $user->id,
            'product_id' => (int) $product->id,
            'type' => 'new',
            'amount' => 10,
            'status' => 0,
            'provision_plan_json' => ['schema_version' => 999, 'option_map' => []],
        ]);

        $this->assertNull(app(ProvisionPlanBuilder::class)->fromOrder($order));
    }

    /**
     * 菜单键契约：控制台 permission.ts 会把路由名映射成业务键再按 menu_keys 裁剪。
     * 默认键清单漏项 = 该菜单对全部客户静默消失（帮助中心就曾因缺 'help' 整项不见）。
     */
    public function test_default_menu_keys_cover_console_sidebar_entries(): void
    {
        $keys = CustomerMenuProfile::defaultMenuKeys();

        // 与 frontend-user-v4-console/src/store/modules/permission.ts 的 MENU_KEY_BY_ROUTE_NAME 对齐
        foreach ([
            'dashboard', 'services', 'sms', 'orders', 'invoices', 'recharges', 'payments',
            'coupons', 'referral', 'tickets', 'notices', 'help', 'profile', 'api-keys', 'api-docs',
        ] as $key) {
            $this->assertContains($key, $keys, "默认菜单键缺少 {$key}，对应侧栏入口会对全部客户消失");
        }
    }
}
