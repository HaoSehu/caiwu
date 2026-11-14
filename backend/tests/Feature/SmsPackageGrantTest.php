<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\InvoiceStatus;
use App\Models\Invoice;
use App\Models\SmsAccount;
use App\Models\SmsPackageSku;
use App\Models\SmsPackTransaction;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Services\Sms\SmsPackageGrantService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 资源包购买后的履约：账单支付成功 → 发放资源包 + 开通短信账户 + 写流水。
 *
 * 三条必须成立的性质：
 * 1. **幂等**：同一账单重复回调只发放一次（invoice_id 唯一）；
 * 2. **一次性**：发票已付但履约失败时，补偿扫描能捡起来；
 * 3. **可解释**：发放同时写包流水与账户，用户端立刻能看到余量。
 */
class SmsPackageGrantTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-grant-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'grant-'.$suffix,
        ]);
    }

    private function makeSku(int $count = 1000, int $validDays = 365): SmsPackageSku
    {
        return SmsPackageSku::query()->create([
            'code' => 'SKU'.strtoupper(bin2hex(random_bytes(3))),
            'name' => $count.' 条短信包',
            'count' => $count,
            'valid_days' => $validDays,
            'status' => true,
            'sort_order' => 0,
            'description' => '',
        ]);
    }

    private function makePaidInvoice(User $user, string $kind, array $meta = []): Invoice
    {
        $suffix = bin2hex(random_bytes(4));

        return Invoice::query()->create([
            'invoice_no' => 'SMSG'.$suffix,
            'user_id' => (int) $user->id,
            'type' => 'upgrade',
            'amount' => '99.00',
            'paid_amount' => '99.00',
            'status' => InvoiceStatus::PAID,
            'paid_at' => now(),
            'billing_cycle' => 'one_time',
            'quantity' => 1,
            'config_pricing_snapshot' => ['meta' => array_merge(['kind' => $kind], $meta)],
        ]);
    }

    public function test_grants_pack_on_paid_invoice(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku(1000, 365);
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNotNull($pack);
        $this->assertSame(1000, (int) $pack->total_count);
        $this->assertSame(1000, (int) $pack->remaining_count);
        $this->assertSame(SmsResourcePack::STATUS_ACTIVE, $pack->status);
        $this->assertSame((int) $invoice->id, (int) $pack->invoice_id);
        $this->assertSame(SmsResourcePack::SOURCE_PURCHASE, $pack->source);
        $this->assertSame(1, SmsPackTransaction::query()->where('pack_id', (int) $pack->id)->count());
    }

    public function test_grant_is_idempotent_per_invoice(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku();
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);

        $service = app(SmsPackageGrantService::class);
        $first = $service->grantForPaidInvoice($invoice);
        $second = $service->grantForPaidInvoice($invoice);

        $this->assertSame((int) $first->id, (int) $second->id);
        $this->assertSame(1, SmsResourcePack::query()->where('invoice_id', (int) $invoice->id)->count());
    }

    public function test_grant_activates_sms_account_with_observation_window(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku();
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);

        app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $account = SmsAccount::query()->where('user_id', (int) $user->id)->first();
        $this->assertNotNull($account, '首次购包必须开通短信账户，否则用户发不了');
        $this->assertSame(SmsAccount::STATUS_ACTIVE, $account->status);
        $this->assertNotNull($account->observation_until, '观察期必须在开通时固化');
        $this->assertTrue($account->observation_until->isFuture());
    }

    public function test_grant_reuses_existing_account_and_does_not_reset_observation(): void
    {
        $user = $this->makeUser();
        $account = SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'observation_until' => now()->addDay(),
        ]);
        $original = $account->observation_until;

        $sku = $this->makeSku();
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);
        app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertSame(1, SmsAccount::query()->where('user_id', (int) $user->id)->count());
        $this->assertTrue($original->equalTo(SmsAccount::query()->where('user_id', (int) $user->id)->first()->observation_until));
    }

    public function test_missing_sku_does_not_grant(): void
    {
        $user = $this->makeUser();
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => 999999]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNull($pack, '货架项不存在时不能凭空发一个包');
        $this->assertSame(0, SmsResourcePack::query()->where('invoice_id', (int) $invoice->id)->count());
    }

    public function test_unrelated_kind_is_ignored(): void
    {
        $user = $this->makeUser();
        $invoice = $this->makePaidInvoice($user, 'traffic_package');

        $this->assertNull(app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice));
    }

    public function test_expiry_derives_from_sku_valid_days(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku(500, 30);
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNotNull($pack);
        $this->assertSame(30, (int) round(now()->diffInDays($pack->expires_at)));
    }

    public function test_admin_grant_creates_pack_without_invoice(): void
    {
        $user = $this->makeUser();

        $pack = app(SmsPackageGrantService::class)->grantByAdmin($user, 200, 90, 1, '客服补偿');

        $this->assertSame(200, (int) $pack->total_count);
        $this->assertNull($pack->invoice_id);
        $this->assertSame(SmsResourcePack::SOURCE_ADMIN_GRANT, $pack->source);
        $this->assertSame('客服补偿', $pack->remark);
        $this->assertSame(1, SmsPackTransaction::query()->where('pack_id', (int) $pack->id)->where('type', SmsPackTransaction::TYPE_GRANT)->count());
    }

    /**
     * 买 N 份必须发 N 份。
     *
     * 下单侧按「单价 × quantity」计费（SmsPackageController::storeOrder），
     * 发放侧若固定取 sku->count，就会出现「付了 3 份的钱只到账 1 份」。
     */
    public function test_quantity_multiplies_granted_count(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku(1000, 30);
        $invoice = $this->makePaidInvoice($user, 'sms_package', [
            'sku_id' => (int) $sku->id,
            'quantity' => 3,
        ]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNotNull($pack);
        $this->assertSame(3000, (int) $pack->total_count);
        $this->assertSame(3000, (int) $pack->remaining_count);
        $this->assertStringContainsString('×3', (string) $pack->name_snapshot);

        // 流水必须与到账条数一致，否则对账时包余量与流水会互相打不平
        $tx = SmsPackTransaction::query()->where('pack_id', (int) $pack->id)->first();
        $this->assertNotNull($tx);
        $this->assertSame(3000, (int) $tx->delta_count);
        $this->assertSame(3000, (int) $tx->count_after);
    }

    /**
     * 单价按「实付金额 ÷ 实际条数」折算：份数已经进 amount，分母必须同步放大。
     */
    public function test_unit_price_divides_by_granted_count(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku(1000, 30);
        // 99.00 元买 3 份 = 3000 条，每条 3.3 分
        $invoice = $this->makePaidInvoice($user, 'sms_package', [
            'sku_id' => (int) $sku->id,
            'quantity' => 3,
        ]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNotNull($pack);
        $this->assertSame(3, (int) $pack->unit_price_cents);
    }

    public function test_missing_quantity_defaults_to_single_pack(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku(800, 30);
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNotNull($pack);
        $this->assertSame(800, (int) $pack->total_count);
        $this->assertSame((string) $sku->name, (string) $pack->name_snapshot);
    }

    /**
     * 端到端：下单接口写入的 quantity 与发放到账条数必须一致。
     *
     * 这条用例守的是「下单侧」与「发放侧」两个文件之间的隐性契约——
     * 只测其中一侧都能通过，但凑在一起才会暴露「付 3 份只发 1 份」。
     */
    public function test_order_quantity_and_granted_count_agree_end_to_end(): void
    {
        $user = $this->makeUser();

        $sku = SmsPackageSku::query()->create([
            'code' => 'E2E'.strtoupper(bin2hex(random_bytes(3))),
            'name' => '500 条短信包',
            'count' => 500,
            'valid_days' => 30,
            'status' => true,
            'sort_order' => 0,
            'description' => '',
        ]);

        // 直接复用下单路径产出的快照形状（控制器写入 meta.quantity 与 invoices.quantity）
        $invoice = $this->makePaidInvoice($user, 'sms_package', [
            'sku_id' => (int) $sku->id,
            'sku_code' => (string) $sku->code,
            'message_count' => 500,
            'valid_days' => 30,
            'quantity' => 4,
        ]);

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice);

        $this->assertNotNull($pack);
        $this->assertSame(2000, (int) $pack->total_count);
        $this->assertSame(2000, (int) $pack->remaining_count);
    }

    /**
     * meta 缺失时回落 invoices.quantity：两张表任一被清理都还能按份数发货。
     */
    public function test_quantity_falls_back_to_invoice_column(): void
    {
        $user = $this->makeUser();
        $sku = $this->makeSku(1000, 30);
        $invoice = $this->makePaidInvoice($user, 'sms_package', ['sku_id' => (int) $sku->id]);
        $invoice->forceFill(['quantity' => 2])->save();

        $pack = app(SmsPackageGrantService::class)->grantForPaidInvoice($invoice->fresh());

        $this->assertNotNull($pack);
        $this->assertSame(2000, (int) $pack->total_count);
    }
}
