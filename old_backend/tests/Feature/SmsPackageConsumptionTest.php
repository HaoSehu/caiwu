<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\FinanceLedgerEventType;
use App\Exceptions\BusinessException;
use App\Models\SmsPackTransaction;
use App\Models\SmsPricingRule;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Services\Sms\SmsPackageService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 资源包扣减：FEFO 顺序、跨包部分消耗、余额缺口、过期与可退款判定。
 *
 * 这些口径直接决定用户被扣多少条、哪一包先被扣、以及客服能不能解释
 * 「为什么我这包还剩却显示已过期」。规则全部在服务层实现，本测试把它们钉住。
 */
class SmsPackageConsumptionTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-pack-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'sms-pack-'.$suffix,
        ]);
    }

    private function makePack(User $user, int $total, string $expiresIn, int $remaining = -1): SmsResourcePack
    {
        return SmsResourcePack::query()->create([
            'user_id' => (int) $user->id,
            'package_no' => 'PKG'.strtoupper(bin2hex(random_bytes(4))),
            'source' => SmsResourcePack::SOURCE_ADMIN_GRANT,
            'name_snapshot' => '测试包',
            'total_count' => $total,
            'used_count' => $remaining >= 0 ? $total - $remaining : 0,
            'remaining_count' => $remaining >= 0 ? $remaining : $total,
            'unit_price_cents' => 5,
            'status' => SmsResourcePack::STATUS_ACTIVE,
            'effective_at' => now()->subDay(),
            'expires_at' => now()->add($expiresIn),
            'remark' => '',
        ]);
    }

    public function test_deducts_earliest_expiring_pack_first(): void
    {
        $user = $this->makeUser();
        $later = $this->makePack($user, 100, '30 days');
        $sooner = $this->makePack($user, 50, '2 days');

        $result = app(SmsPackageService::class)->deduct($user, 30);

        $this->assertSame(30, $result['consumed']);
        $this->assertSame(0, $result['shortfall']);
        // 先到期的先扣
        $this->assertSame(20, (int) $sooner->fresh()->remaining_count);
        $this->assertSame(100, (int) $later->fresh()->remaining_count);
        $this->assertSame(30, (int) $sooner->fresh()->used_count);
    }

    public function test_spans_multiple_packs_when_single_pack_is_insufficient(): void
    {
        $user = $this->makeUser();
        $this->makePack($user, 10, '1 day');
        $second = $this->makePack($user, 100, '5 days');

        $result = app(SmsPackageService::class)->deduct($user, 30);

        $this->assertSame(30, $result['consumed']);
        $this->assertSame(0, $result['shortfall']);
        $this->assertSame(80, (int) $second->fresh()->remaining_count);
    }

    public function test_reports_shortfall_when_packs_and_quantity_mismatch(): void
    {
        $user = $this->makeUser();
        $this->makePack($user, 10, '1 day');

        $result = app(SmsPackageService::class)->deduct($user, 25);

        $this->assertSame(10, $result['consumed']);
        $this->assertSame(15, $result['shortfall'], '缺口要回给调用方，由它决定按量扣款还是拒绝');
    }

    public function test_expired_pack_is_never_deducted_even_if_status_is_still_active(): void
    {
        $user = $this->makeUser();
        $stale = $this->makePack($user, 100, '1 day');
        // 模拟过期任务尚未跑到的窗口：status 仍是 active，但 expires_at 已过
        $stale->forceFill(['expires_at' => now()->subHour()])->save();

        $result = app(SmsPackageService::class)->deduct($user, 10);

        $this->assertSame(0, $result['consumed']);
        $this->assertSame(10, $result['shortfall']);
        $this->assertSame(100, (int) $stale->fresh()->remaining_count);
    }

    public function test_marks_pack_depleted_and_writes_immutable_transaction(): void
    {
        $user = $this->makeUser();
        $pack = $this->makePack($user, 10, '3 days');

        app(SmsPackageService::class)->deduct($user, 10);

        $fresh = $pack->fresh();
        $this->assertSame(SmsResourcePack::STATUS_DEPLETED, $fresh->status);
        $this->assertSame(0, (int) $fresh->remaining_count);

        $tx = SmsPackTransaction::query()->where('pack_id', (int) $pack->id)->latest('id')->first();
        $this->assertNotNull($tx);
        $this->assertSame(SmsPackTransaction::TYPE_CONSUME, $tx->type);
        $this->assertSame(-10, (int) $tx->delta_count);
        $this->assertSame(0, (int) $tx->count_after);
    }

    public function test_transaction_rows_are_immutable(): void
    {
        $user = $this->makeUser();
        $this->makePack($user, 10, '3 days');
        app(SmsPackageService::class)->deduct($user, 5);

        $tx = SmsPackTransaction::query()->latest('id')->firstOrFail();

        $this->expectException(\RuntimeException::class);
        $this->expectExceptionMessage('资源包流水不可修改');
        $tx->update(['delta_count' => -99]);
    }

    public function test_refund_allowed_only_when_pack_is_untouched(): void
    {
        $user = $this->makeUser();
        $untouched = $this->makePack($user, 100, '30 days');
        $used = $this->makePack($user, 100, '30 days', 60);
        $service = app(SmsPackageService::class);

        $this->assertTrue($service->isRefundable($untouched));
        $this->assertFalse($service->isRefundable($used));
    }

    public function test_available_remaining_separates_active_and_expired(): void
    {
        $user = $this->makeUser();
        $this->makePack($user, 100, '30 days');
        $this->makePack($user, 50, '10 days');
        $expired = $this->makePack($user, 40, '10 days');
        $expired->forceFill([
            'expires_at' => now()->subDay(),
            'status' => SmsResourcePack::STATUS_EXPIRED,
        ])->save();

        $summary = app(SmsPackageService::class)->summaryForUser((int) $user->id);

        $this->assertSame(150, $summary['available_remaining']);
        $this->assertSame(40, $summary['expired_remaining'], '过期包剩余必须单列展示，不能算进可用');
    }

    public function test_resolves_tenant_price_before_global_tier(): void
    {
        $user = $this->makeUser();

        SmsPricingRule::query()->create([
            'scope' => SmsPricingRule::SCOPE_GLOBAL,
            'user_id' => null,
            'min_count' => 0,
            'unit_price_cents' => 5,
            'status' => true,
        ]);
        SmsPricingRule::query()->create([
            'scope' => SmsPricingRule::SCOPE_TENANT,
            'user_id' => (int) $user->id,
            'min_count' => 0,
            'unit_price_cents' => 3,
            'status' => true,
        ]);

        $price = app(SmsPackageService::class)->resolveUnitPriceCents((int) $user->id, 100);

        $this->assertSame(3, $price, '租户专属单价优先于全局');
    }

    public function test_falls_back_to_global_tier_by_min_count(): void
    {
        $user = $this->makeUser();

        SmsPricingRule::query()->create([
            'scope' => SmsPricingRule::SCOPE_GLOBAL,
            'min_count' => 0,
            'unit_price_cents' => 6,
            'status' => true,
        ]);
        SmsPricingRule::query()->create([
            'scope' => SmsPricingRule::SCOPE_GLOBAL,
            'min_count' => 10000,
            'unit_price_cents' => 4,
            'status' => true,
        ]);

        $service = app(SmsPackageService::class);

        $this->assertSame(6, $service->resolveUnitPriceCents((int) $user->id, 500));
        $this->assertSame(4, $service->resolveUnitPriceCents((int) $user->id, 20000));
    }

    public function test_ledger_event_type_constant_matches_service_usage(): void
    {
        // 防回归：结算写台账时必须用 sms_fee，不能被 normalize 成 system_adjustment
        $this->assertSame('sms_fee', FinanceLedgerEventType::SMS_FEE);
        $this->assertSame('sms_fee', FinanceLedgerEventType::normalize('sms_fee'));
        $this->assertNotSame(FinanceLedgerEventType::SYSTEM_ADJUSTMENT, FinanceLedgerEventType::normalize('sms_fee'));
    }

    public function test_deduct_rejects_non_positive_quantity(): void
    {
        $user = $this->makeUser();
        $this->makePack($user, 10, '3 days');

        $this->expectException(BusinessException::class);
        app(SmsPackageService::class)->deduct($user, 0);
    }
}
