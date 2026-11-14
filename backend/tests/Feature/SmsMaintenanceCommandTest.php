<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\InvoiceStatus;
use App\Models\Invoice;
use App\Models\SmsAccount;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsMessage;
use App\Models\SmsPackageSku;
use App\Models\SmsPackTransaction;
use App\Models\SmsResourcePack;
use App\Models\User;
use Illuminate\Console\Scheduling\Schedule;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * sms:maintain 三项维护动作的幂等与边界。
 *
 * 这三件事都被调度每 5 分钟跑一次，任何一件不做幂等都会在一天内
 * 产生 288 倍的重复数据或重复发放。
 */
class SmsMaintenanceCommandTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-maint-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'maint-'.$suffix,
        ]);
    }

    private function makeExpiredPack(User $user, int $remaining = 50): SmsResourcePack
    {
        return SmsResourcePack::query()->create([
            'user_id' => (int) $user->id,
            'package_no' => 'EXP'.strtoupper(bin2hex(random_bytes(4))),
            'source' => SmsResourcePack::SOURCE_PURCHASE,
            'name_snapshot' => '过期包',
            'total_count' => 100,
            'used_count' => 100 - $remaining,
            'remaining_count' => $remaining,
            'unit_price_cents' => 5,
            'status' => SmsResourcePack::STATUS_ACTIVE,
            'effective_at' => now()->subMonth(),
            'expires_at' => now()->subDay(),
            'remark' => '',
        ]);
    }

    public function test_expire_zeroes_remaining_and_writes_transaction(): void
    {
        $user = $this->makeUser();
        $pack = $this->makeExpiredPack($user, 50);

        $this->artisan('sms:maintain', ['--expire' => true])->assertExitCode(0);

        $fresh = $pack->fresh();
        $this->assertSame(SmsResourcePack::STATUS_EXPIRED, $fresh->status);
        $this->assertSame(0, (int) $fresh->remaining_count);

        $tx = SmsPackTransaction::query()->where('pack_id', (int) $pack->id)->latest('id')->first();
        $this->assertNotNull($tx);
        $this->assertSame(SmsPackTransaction::TYPE_EXPIRE, $tx->type);
        $this->assertSame(-50, (int) $tx->delta_count);
    }

    public function test_expire_is_idempotent(): void
    {
        $user = $this->makeUser();
        $pack = $this->makeExpiredPack($user, 30);

        $this->artisan('sms:maintain', ['--expire' => true])->assertExitCode(0);
        $this->artisan('sms:maintain', ['--expire' => true])->assertExitCode(0);
        $this->artisan('sms:maintain', ['--expire' => true])->assertExitCode(0);

        $this->assertSame(1, SmsPackTransaction::query()
            ->where('pack_id', (int) $pack->id)
            ->where('type', SmsPackTransaction::TYPE_EXPIRE)
            ->count(), '重复执行不得重复写过期流水');
    }

    public function test_expire_skips_packs_with_no_remaining(): void
    {
        $user = $this->makeUser();
        $pack = $this->makeExpiredPack($user, 0);

        $this->artisan('sms:maintain', ['--expire' => true])->assertExitCode(0);

        // 已耗尽的包不需要写 expire 流水
        $this->assertSame(0, SmsPackTransaction::query()
            ->where('pack_id', (int) $pack->id)
            ->where('type', SmsPackTransaction::TYPE_EXPIRE)
            ->count());
    }

    public function test_grant_fills_paid_invoice_without_pack(): void
    {
        $user = $this->makeUser();
        $sku = SmsPackageSku::query()->create([
            'product_id' => null,
            'code' => 'SKU'.strtoupper(bin2hex(random_bytes(3))),
            'name' => '1000 条',
            'count' => 1000,
            'valid_days' => 365,
            'status' => true,
            'sort_order' => 0,
            'description' => '',
        ]);
        $invoice = Invoice::query()->create([
            'invoice_no' => 'SMSM'.bin2hex(random_bytes(3)),
            'user_id' => (int) $user->id,
            'type' => 'upgrade',
            'status' => InvoiceStatus::PAID,
            'paid_at' => now(),
            'amount' => '50.00',
            'paid_amount' => '50.00',
            'billing_cycle' => 'one_time',
            'quantity' => 1,
            'config_pricing_snapshot' => ['meta' => ['kind' => 'sms_package', 'sku_id' => (int) $sku->id]],
        ]);

        $this->artisan('sms:maintain', ['--grant' => true])->assertExitCode(0);

        $this->assertSame(1, SmsResourcePack::query()->where('invoice_id', (int) $invoice->id)->count());
        $this->assertTrue(SmsAccount::query()->where('user_id', (int) $user->id)->exists(), '补发放必须同时开通短信账户');
    }

    public function test_grant_does_not_duplicate_on_rerun(): void
    {
        $user = $this->makeUser();
        $sku = SmsPackageSku::query()->create([
            'product_id' => null,
            'code' => 'SKU'.strtoupper(bin2hex(random_bytes(3))),
            'name' => '500 条',
            'count' => 500,
            'valid_days' => 90,
            'status' => true,
            'sort_order' => 0,
            'description' => '',
        ]);
        $invoice = Invoice::query()->create([
            'invoice_no' => 'SMSM2'.bin2hex(random_bytes(3)),
            'user_id' => (int) $user->id,
            'type' => 'upgrade',
            'status' => InvoiceStatus::PAID,
            'paid_at' => now(),
            'amount' => '20.00',
            'paid_amount' => '20.00',
            'billing_cycle' => 'one_time',
            'quantity' => 1,
            'config_pricing_snapshot' => ['meta' => ['kind' => 'sms_package', 'sku_id' => (int) $sku->id]],
        ]);

        $this->artisan('sms:maintain', ['--grant' => true])->assertExitCode(0);
        $this->artisan('sms:maintain', ['--grant' => true])->assertExitCode(0);

        $this->assertSame(1, SmsResourcePack::query()->where('invoice_id', (int) $invoice->id)->count());
    }

    public function test_anomaly_scan_is_idempotent_within_the_same_hour(): void
    {
        $user = $this->makeUser();
        SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'smart_check_enabled' => true,
            'observation_until' => now()->subDay(),
            'smart_check_overrides_json' => ['hourly_surge' => ['threshold' => 1, 'multiplier' => 1]],
        ]);

        SmsMessage::query()->create([
            'user_id' => (int) $user->id,
            'source' => SmsMessage::SOURCE_OPEN_API,
            'idempotency_key' => 'anom-maint',
            'content_rendered' => '正文',
            'total_count' => 50,
            'success_count' => 50,
            'billable_count' => 50,
            'status' => SmsMessage::STATUS_SUCCESS,
            'created_at' => now(),
        ]);

        $this->artisan('sms:maintain', ['--anomaly' => true])->assertExitCode(0);
        $this->artisan('sms:maintain', ['--anomaly' => true])->assertExitCode(0);

        $this->assertSame(1, SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_HOURLY_SURGE)
            ->count());
    }

    public function test_command_is_registered_in_scheduler(): void
    {
        $events = collect(app(Schedule::class)->events())
            ->map(static fn ($event): string => (string) ($event->command ?? ''));

        $this->assertTrue(
            $events->contains(static fn (string $command): bool => str_contains($command, 'sms:maintain')),
            'sms:maintain 必须注册进调度，否则智能检查与补偿永远不会自动执行'
        );
    }
}
