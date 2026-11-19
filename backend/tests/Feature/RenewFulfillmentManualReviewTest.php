<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\InvoiceStatus;
use App\Constants\OrderStatus;
use App\Constants\ServiceStatus;
use App\Models\Invoice;
use App\Models\Order;
use App\Models\Service;
use App\Models\User;
use App\Services\Automation\BillingAutomationService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 续费履约补偿必须能"停下来"。
 *
 * 生产事故形态：上游提交结果未确认（renew_inflight.status=pending_submit）时，
 * ServiceRenewService 中止自动重试并抛"请人工核实"，但补偿任务每小时仍把同一张
 * 账单捞起来重跑一遍——6 张已终止服务的旧账单因此每天产生 114 条 ERROR，
 * 且每轮都可能再次提交上游、二次扣供应商余额。
 *
 * 修复后：
 *  - 结果未确认 → 写入 renew_fulfillment_status=manual_review，并清除履约标记，
 *    账单退出补偿扫描（不重试）；
 *  - 普通失败（可安全重试）→ 行为不变，仍保留 pending 等待下一轮。
 */
class RenewFulfillmentManualReviewTest extends TestCase
{
    use DatabaseTransactions;

    private function makeStuckRenewInvoice(string $renewError, int $serviceStatus = ServiceStatus::TERMINATED): array
    {
        $suffix = bin2hex(random_bytes(4));

        $user = User::query()->create([
            'email' => "manual-review-{$suffix}@example.test",
            'password' => 'Temp@123456',
            'nickname' => 'manual-review-'.$suffix,
        ]);

        $service = Service::query()->create([
            'user_id' => (int) $user->id,
            'name' => 'MR-'.$suffix,
            'domain' => 'mr-'.$suffix.'.example.test',
            'status' => $serviceStatus,
            'billing_cycle' => 'monthly',
            'expires_at' => now()->subMonths(3),
            'provision_data' => [
                'renew_fulfillment_status' => 'failed',
                'renew_invoice_id' => 0,
                'renew_error' => $renewError,
                'renew_inflight' => [
                    'status' => 'pending_submit',
                    'upstream_invoice_id' => 0,
                ],
            ],
        ]);

        $order = Order::query()->create([
            'order_no' => 'MRNO'.$suffix,
            'user_id' => (int) $user->id,
            'service_id' => (int) $service->id,
            'type' => 'renew',
            'status' => OrderStatus::PAID,
            'amount' => '9.90',
            'paid_amount' => '9.90',
            'paid_at' => now(),
        ]);

        $invoice = Invoice::query()->create([
            'invoice_no' => 'MRINV'.$suffix,
            'user_id' => (int) $user->id,
            'order_id' => (int) $order->id,
            'service_id' => (int) $service->id,
            'type' => 'renew',
            'billing_cycle' => 'monthly',
            'amount' => '9.90',
            'paid_amount' => '9.90',
            'status' => InvoiceStatus::PAID,
            'paid_at' => now(),
            'fulfillment_pending' => true,
            'fulfillment_pending_at' => now()->subHours(2),
            'config_snapshot' => [],
        ]);

        // 让 renew_invoice_id 指回本账单：模拟真实数据里"该账单曾是这次续费的履约对象"
        $service->forceFill([
            'provision_data' => array_merge($service->provision_data, [
                'renew_invoice_id' => (int) $invoice->id,
            ]),
        ])->save();

        return [$service->refresh(), $invoice];
    }

    private function runCompensation(): void
    {
        $service = app(BillingAutomationService::class);
        $method = new \ReflectionMethod(BillingAutomationService::class, 'recoverStuckFulfillments');
        $method->setAccessible(true);
        $method->invoke($service);
    }

    public function test_unconfirmed_renewal_leaves_retry_loop_and_is_marked_manual_review(): void
    {
        [$service, $invoice] = $this->makeStuckRenewInvoice(
            '上次续费可能已提交上游但结果未确认，已中止自动重试，请人工核实供应商账单'
        );

        $this->runCompensation();

        $freshInvoice = $invoice->fresh();
        $this->assertFalse((bool) $freshInvoice->fulfillment_pending, '未确认的续费必须退出补偿扫描，否则每小时重试');
        $this->assertNotNull($freshInvoice->fulfillment_cleared_at);

        $provisionData = $service->fresh()->provision_data;
        $this->assertSame(
            'manual_review',
            $provisionData['renew_fulfillment_status'] ?? null,
            '必须落显式终态，供人工核实清单筛选'
        );
    }

    public function test_ordinary_failure_keeps_pending_for_retry(): void
    {
        [$service, $invoice] = $this->makeStuckRenewInvoice('上游返回余额不足，可稍后重试');

        $this->runCompensation();

        // 普通失败不属"未确认"，仍应保留 pending 等待后续重试
        $this->assertTrue((bool) $invoice->fresh()->fulfillment_pending);
        $this->assertNotSame('manual_review', $service->fresh()->provision_data['renew_fulfillment_status'] ?? null);
    }
}
