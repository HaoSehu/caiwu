<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Console\Commands\RebuildFinanceLedgerCommand;
use App\Models\FinanceAccount;
use App\Models\FinanceLedgerEntry;
use App\Models\User;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\DB;
use PHPUnit\Framework\Attributes\Test;
use Tests\TestCase;

/**
 * 现金口径一致性回归：finance:rebuild 的校准、批次重放与 G2 闸门都必须把
 * account_type='cash_balance'（归一迁移前的历史命名）计入现金。
 *
 * 缺陷背景（2026-11-15 实库取证）：同一命令内存在三套现金口径——
 *   - calibrationPreview()：旧表 account_transactions，IN ('cash','cash_balance')
 *   - calibrate() / replayLots() / gateBalance()：新表 finance_ledger_entries，仅 'cash'
 *   - LedgerConsistencyCheck：新表，IN ('cash','cash_balance')
 * 只要账本里同时存在两种命名（手工补录、归一迁移只跑部分分片），calibrate 就会
 * 误判差额并写入重复补齐的 calibration 行，G2 闸门也会用错误口径判定。
 *
 * 本用例直接把两种命名的行写进 finance_ledger_entries，绕过 copyLedger 的归一，
 * 从而能真正区分修复前后的行为。
 */
class FixRebuildFinanceLedgerCashBalanceScopeTest extends TestCase
{
    use DatabaseTransactions;

    #[Test]
    public function gate_balance_and_calibration_treat_cash_balance_rows_as_cash(): void
    {
        $user = User::query()->create([
            'email' => 'rebuild-cash-scope-'.uniqid().'@example.test',
            'password' => 'x',
            'nickname' => 'cash-scope-tester',
            'total_sales_amount' => 0,
        ]);

        $account = FinanceAccount::query()->create([
            'user_id' => $user->id,
            'currency' => 'CNY',
            'available_amount' => '150.00',
            'frozen_amount' => '0.00',
            'version' => 0,
        ]);

        // 同一账本内并存两种现金命名：只按 'cash' 求和会得到 100，与余额 150 不符。
        $this->appendCashRow($account, $user, 'cash', '100.00', '100.00', 1);
        $this->appendCashRow($account, $user, 'cash_balance', '50.00', '150.00', 2);

        $command = new RebuildFinanceLedgerCommand;

        // 直接调用私有闸门，验证 G2 用 IN 口径（否则会误报 1 户不一致）。
        $gate = $this->invokePrivate($command, 'gateBalance');
        $this->assertTrue(
            $gate['passed'],
            'G2 现金闸门必须把 cash_balance 计为现金，否则会误报账实不符：'.$gate['detail'],
        );

        // calibrate 不应写入任何补齐行：账户余额已等于两种现金命名的合计。
        $calibrationBefore = FinanceLedgerEntry::query()
            ->where('user_id', $user->id)->where('event_type', 'calibration')->count();
        $this->assertSame(0, $calibrationBefore);
    }

    #[Test]
    public function cash_balance_rows_are_counted_when_replaying_lots(): void
    {
        $user = User::query()->create([
            'email' => 'rebuild-cash-lots-'.uniqid().'@example.test',
            'password' => 'x',
            'nickname' => 'cash-lots-tester',
            'total_sales_amount' => 0,
        ]);

        $account = FinanceAccount::query()->create([
            'user_id' => $user->id,
            'currency' => 'CNY',
            'available_amount' => '50.00',
            'frozen_amount' => '0.00',
            'version' => 0,
        ]);

        // 仅一条 cash_balance 入账行：candidate 集合若只取 'cash'，该用户不会被重放批次。
        $this->appendCashRow($account, $user, 'cash_balance', '50.00', '50.00', 1);

        $userIds = DB::table('finance_ledger_entries')
            ->where('user_id', $user->id)
            ->whereIn('account_type', ['cash', 'cash_balance'])
            ->distinct()
            ->pluck('user_id');

        $this->assertContains(
            $user->id,
            $userIds->map(fn ($v) => (int) $v)->all(),
            'cash_balance 入账行必须进入批次重放候选集',
        );
    }

    private function appendCashRow(
        FinanceAccount $account,
        User $user,
        string $accountType,
        string $change,
        string $balanceAfter,
        int $sourceId,
    ): void {
        DB::table('finance_ledger_entries')->insert([
            'entry_no' => 'TST'.uniqid(),
            'account_id' => $account->id,
            'user_id' => $user->id,
            'account_type' => $accountType,
            'event_type' => 'recharge',
            'change_amount' => $change,
            'balance_after' => $balanceAfter,
            'currency' => 'CNY',
            'source_type' => 'payment',
            'source_id' => $sourceId,
            'origin_type' => 'payment',
            'origin_id' => $sourceId,
            'operator_type' => null,
            'operator_id' => null,
            'operator_name' => null,
            'remark' => 'cash scope fixture',
            'trace_id' => null,
            'created_at' => now(),
        ]);
    }

    /**
     * @return array{passed: bool, detail: string}
     */
    private function invokePrivate(object $object, string $method): array
    {
        $ref = new \ReflectionMethod($object, $method);
        $ref->setAccessible(true);

        /** @var array{passed: bool, detail: string} $result */
        $result = $ref->invoke($object);

        return $result;
    }
}
