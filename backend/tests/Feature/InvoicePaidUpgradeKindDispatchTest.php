<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\InvoiceStatus;
use App\Constants\OrderStatus;
use App\Constants\ServiceStatus;
use App\Exceptions\BusinessException;
use App\Models\Invoice;
use App\Models\Order;
use App\Models\Service;
use App\Models\User;
use App\Services\ClientServiceConsole\ServiceTrafficPackageService;
use App\Services\ClientServiceConsole\ServiceUpgradeService;
use App\Services\Finance\InvoicePaidOrchestrator;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Mockery;
use Tests\TestCase;

/**
 * upgrade 账单按 config_pricing_snapshot.meta.kind 分派履约。
 *
 * 背景：`provisionPaidInvoice` / `provisionPaidOrder` 原先对 upgrade 只做
 * 「host_upgrade 走升降级，其余一律走流量包」的二分支。新增任何 upgrade 类
 * 业务（如短信资源包）时，它的账单会被**静默**当成流量包履约——支付成功但
 * 业务对象永不发放。本测试把分派表钉成契约：
 *
 * - host_upgrade      → ServiceUpgradeService 的升降级履约；
 * - traffic_package   → ServiceTrafficPackageService 的流量包履约；
 * - 已注册的新 kind    → 对应 handler；
 * - 未注册的 kind     → 抛业务异常（不能静默落到流量包，否则又是同一个 bug）。
 *
 * 每个用例只断言「选中了哪个 handler」，不触发上游调用。
 */
class InvoicePaidUpgradeKindDispatchTest extends TestCase
{
    use DatabaseTransactions;

    protected function tearDown(): void
    {
        // Mockery::close() 在期望未满足时会抛异常；若它打断 tearDown，
        // DatabaseTransactions 的回滚不会执行，下一个用例会等锁到超时。
        try {
            Mockery::close();
        } finally {
            parent::tearDown();
        }
    }

    /**
     * @return array{0: Invoice, 1: Order, 2: User}
     */
    private function makeUpgradeInvoice(string $kind): array
    {
        $suffix = bin2hex(random_bytes(4));

        $user = User::query()->create([
            'email' => 'sms-kind-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'kind-'.$suffix,
        ]);

        $order = Order::query()->create([
            'order_no' => 'KIND'.$suffix,
            'user_id' => (int) $user->id,
            'type' => 'upgrade',
            'status' => OrderStatus::PAID,
            'amount' => '10.00',
            'paid_amount' => '10.00',
            'paid_at' => now(),
            'config_pricing_snapshot' => ['meta' => ['kind' => $kind]],
        ]);

        $invoice = Invoice::query()->create([
            'invoice_no' => 'KIND'.$suffix,
            'user_id' => (int) $user->id,
            'order_id' => (int) $order->id,
            'type' => 'upgrade',
            'amount' => '10.00',
            'paid_amount' => '10.00',
            'status' => InvoiceStatus::PAID,
            'paid_at' => now(),
            'config_pricing_snapshot' => ['meta' => ['kind' => $kind]],
        ]);

        return [$invoice, $order, $user];
    }

    /**
     * 一个未落库的 Service 实例：只用于满足「履约返回了服务」的判据，
     * 不参与任何写操作（Orchestrator 只读它的 status 字段）。
     */
    private function makeServicePlaceholder(): Service
    {
        return (new Service)->forceFill([
            'id' => 999001,
            'user_id' => 1,
            'product_id' => 1,
            'name' => 'placeholder',
            'status' => ServiceStatus::ACTIVE,
        ]);
    }

    public function test_host_upgrade_kind_is_routed_to_upgrade_service(): void
    {
        [, $order] = $this->makeUpgradeInvoice('host_upgrade');

        $calls = [];

        $upgrade = Mockery::mock(ServiceUpgradeService::class);
        $upgrade->shouldReceive('processPaidUpgradeOrder')
            ->once()
            ->andReturnUsing(function () use (&$calls): Service {
                $calls[] = 'host_upgrade';

                return $this->makeServicePlaceholder();
            });
        $upgrade->shouldReceive('isUpgradeOrderFulfilled')->once()->andReturn(true);
        app()->instance(ServiceUpgradeService::class, $upgrade);

        $traffic = Mockery::mock(ServiceTrafficPackageService::class);
        $traffic->shouldNotReceive('processPaidTrafficPackageOrder');
        app()->instance(ServiceTrafficPackageService::class, $traffic);

        app(InvoicePaidOrchestrator::class)->processPaidOrderFulfillmentById((int) $order->id);

        $this->assertSame(['host_upgrade'], $calls);
    }

    /**
     * sms_package 已注册：走 SmsPackageGrantService，不再抛「未注册」。
     *
     * 缺货架项时返回 false（未履约），由补偿扫描与人工处理——
     * 不能返回 true，否则账单被当成完成而资源包永远不到账。
     */
    public function test_sms_package_kind_is_routed_to_grant_service(): void
    {
        [$invoice, $order] = $this->makeUpgradeInvoice('sms_package');

        $upgrade = Mockery::mock(ServiceUpgradeService::class);
        $upgrade->shouldNotReceive('processPaidUpgradeOrder');
        app()->instance(ServiceUpgradeService::class, $upgrade);

        $traffic = Mockery::mock(ServiceTrafficPackageService::class);
        $traffic->shouldNotReceive('processPaidTrafficPackageOrder');
        app()->instance(ServiceTrafficPackageService::class, $traffic);

        // 没有货架项 → 未履约（抛「履约未完成」而不是「未注册类型」）
        try {
            app(InvoicePaidOrchestrator::class)->processPaidOrderFulfillmentById((int) $order->id);
            $this->fail('缺货架项时必须报告未履约');
        } catch (BusinessException $exception) {
            $this->assertStringContainsString('履约未完成', $exception->getMessage());
            $this->assertStringNotContainsString('未注册的升级履约类型', $exception->getMessage());
        }
    }

    public function test_traffic_package_kind_is_routed_to_traffic_service(): void
    {
        [, $order] = $this->makeUpgradeInvoice('traffic_package');

        $calls = [];

        $upgrade = Mockery::mock(ServiceUpgradeService::class);
        $upgrade->shouldNotReceive('processPaidUpgradeOrder');
        app()->instance(ServiceUpgradeService::class, $upgrade);

        $traffic = Mockery::mock(ServiceTrafficPackageService::class);
        $traffic->shouldReceive('processPaidTrafficPackageOrder')
            ->once()
            ->andReturnUsing(function () use (&$calls): null {
                $calls[] = 'traffic_package';

                return null;
            });
        app()->instance(ServiceTrafficPackageService::class, $traffic);

        app(InvoicePaidOrchestrator::class)->processPaidOrderFulfillmentById((int) $order->id);

        $this->assertSame(['traffic_package'], $calls);
    }

    /**
     * 未注册的 kind 必须抛异常并进入重试，而不是落到流量包分支。
     *
     * 这是本重构要修的缺陷本体：改造前「host_upgrade 之外一律当流量包」，
     * 新业务（当时是短信资源包）会被静默按流量包履约，账单停在「已付未发放」。
     */
    public function test_unknown_upgrade_kind_fails_loudly_instead_of_falling_back_to_traffic_package(): void
    {
        [$invoice, $order] = $this->makeUpgradeInvoice('some_unregistered_kind');

        $upgrade = Mockery::mock(ServiceUpgradeService::class);
        $upgrade->shouldNotReceive('processPaidUpgradeOrder');
        app()->instance(ServiceUpgradeService::class, $upgrade);

        $traffic = Mockery::mock(ServiceTrafficPackageService::class);
        $traffic->shouldNotReceive('processPaidTrafficPackageOrder');
        app()->instance(ServiceTrafficPackageService::class, $traffic);

        $this->expectExceptionMessage('未注册的升级履约类型');

        app(InvoicePaidOrchestrator::class)->processPaidOrderFulfillmentById((int) $order->id);
    }

    /**
     * Invoice-only 路径（无订单）同样要按 kind 分派。
     *
     * 该路径的外层 catch 会把异常转成 false（沿用既有「invoice-only 履约失败
     * 不向支付方抛错」的约定），因此这里断言的是「未被当作已履约、也没有
     * 误调流量包处理器」，而不是异常本身。
     */
    public function test_invoice_only_unknown_kind_returns_not_fulfilled_without_touching_traffic_package(): void
    {
        $suffix = bin2hex(random_bytes(4));
        $user = User::query()->create([
            'email' => 'sms-only-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'only-'.$suffix,
        ]);

        // 无订单的 upgrade 账单：正是短信资源包支付后的形态。
        $invoice = Invoice::query()->create([
            'invoice_no' => 'KINDI'.$suffix,
            'user_id' => (int) $user->id,
            'order_id' => null,
            'type' => 'upgrade',
            'amount' => '10.00',
            'paid_amount' => '10.00',
            'status' => InvoiceStatus::PAID,
            'paid_at' => now(),
            'config_pricing_snapshot' => ['meta' => ['kind' => 'some_unregistered_kind_invoice_only']],
        ]);

        $traffic = Mockery::mock(ServiceTrafficPackageService::class);
        $traffic->shouldNotReceive('processPaidTrafficPackageInvoice');
        app()->instance(ServiceTrafficPackageService::class, $traffic);

        $orchestrator = app(InvoicePaidOrchestrator::class);
        $method = new \ReflectionMethod($orchestrator, 'provisionPaidInvoice');
        $method->setAccessible(true);

        $fulfilled = $method->invoke($orchestrator, $invoice);

        $this->assertFalse($fulfilled, '未注册的 upgrade kind 不得被当作已履约');
        $this->assertSame(
            'some_unregistered_kind_invoice_only',
            (string) data_get($invoice->fresh()->config_pricing_snapshot ?? [], 'meta.kind', ''),
            '失败后账单快照不得被流量包 or 其它 handler 改写'
        );
    }
}
