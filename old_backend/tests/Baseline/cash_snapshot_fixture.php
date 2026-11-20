<?php

declare(strict_types=1);

use App\Constants\InvoiceStatus;
use App\Constants\OrderStatus;
use App\Exceptions\BusinessException;
use App\Models\Invoice;
use App\Models\User;
use App\Services\Finance\BalanceInvoicePaymentService;
use App\Services\Finance\Core\FinanceAccountService;
use App\Services\Finance\InvoicePaidOrchestrator;
use App\Services\Finance\InvoiceSettlementService;
use App\Support\Money;
use Illuminate\Cache\ArrayStore;
use Illuminate\Cache\Repository as CacheRepository;
use Illuminate\Config\Repository;
use Illuminate\Container\Container;
use Illuminate\Database\Capsule\Manager as Capsule;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Facade;

function cashFixtureContainer(array $connection): Container
{
    $container = new Container;
    Container::setInstance($container);
    $container->instance('config', new Repository(['finance' => ['hot_standby' => false]]));
    $capsule = new Capsule($container);
    $capsule->addConnection($connection);
    $capsule->bootEloquent();
    $container->instance('db', $capsule->getDatabaseManager());
    $container->instance('db.schema', $capsule->getConnection()->getSchemaBuilder());
    $container->instance('cache', new CacheRepository(new ArrayStore));
    Facade::setFacadeApplication($container);

    return $container;
}

function cashFixtureAttempts(string $scenario): array
{
    return match ($scenario) {
        'a_first' => [11 => true, 42 => false],
        'b_first' => [42 => true, 11 => false],
        'first_credits' => [],
        'split_and_zero' => [11 => true, 73 => true, 42 => true],
    };
}

function seedCashFixture(Container $container, string $scenario, string $prefix): void
{
    DB::table('users')->insert(['id' => 7, 'password' => '!']);
    if ($scenario === 'first_credits') {
        return;
    }
    $amounts = $scenario === 'split_and_zero' ? [11 => 3000, 42 => 7000, 73 => 0] : [11 => 8000, 42 => 8000];
    foreach ($amounts as $id => $amountCents) {
        DB::table('orders')->insert(['id' => $id, 'order_no' => $prefix.$id, 'user_id' => 7, 'type' => 'new',
            'amount' => Money::formatCents($amountCents), 'status' => OrderStatus::PENDING, 'paid_amount' => 0]);
        DB::table('invoices')->insert([
            'id' => $id, 'order_id' => $id, 'user_id' => 7, 'invoice_no' => $prefix.$id,
            'type' => 'new_purchase', 'amount' => Money::formatCents($amountCents), 'paid_amount' => 0, 'status' => InvoiceStatus::UNPAID,
        ]);
    }

    $accounts = $container->make(FinanceAccountService::class);
    $accounts->credit(7, 4000, 'recharge');
    $accounts->credit(7, 6000, 'recharge');
}

// Exercise the real payment transaction, replacing only downstream orchestration and gateway dependencies.
function payCashFixture(Container $container, int $id, bool $shouldSettle): array
{
    $calls = [];
    $orchestrator = Mockery::mock(InvoicePaidOrchestrator::class);
    $orchestrator->shouldReceive('handlePaidInvoice')->andReturnUsing(static function (Invoice $invoice) use (&$calls): void {
        if (DB::transactionLevel() !== 0) {
            throw new RuntimeException('Fulfillment called before commit');
        }
        $calls[] = (int) $invoice->id;
    });
    $container->instance(InvoicePaidOrchestrator::class, $orchestrator);
    $container->instance(InvoiceSettlementService::class, Mockery::mock(InvoiceSettlementService::class)->makePartial());
    try {
        $container->make(BalanceInvoicePaymentService::class)->payByBalance(Invoice::query()->findOrFail($id), User::query()->findOrFail(7));
        if (! $shouldSettle) {
            throw new RuntimeException("账单 {$id} 不应结清");
        }
    } catch (BusinessException $error) {
        if ($shouldSettle || $error->getMessage() !== '余额不足') {
            throw $error;
        }
    }
    Mockery::close();
    if ($calls !== ($shouldSettle ? [$id] : [])) {
        throw new RuntimeException("账单 {$id} 的编排调用不符");
    }

    return $calls;
}

// Caller establishes one read-only snapshot before reading any committed rows.
function readCashSnapshot(array $attempts): array
{
    if (DB::table('payments')->exists()) {
        throw new RuntimeException('纯余额样本不应产生渠道支付单');
    }
    $account = DB::table('finance_accounts')->sole();
    if ((int) $account->user_id !== 7 || $account->currency !== 'CNY') {
        throw new RuntimeException('只允许单户 CNY 现金样本');
    }
    $checkOwner = static function ($row) use ($account): void {
        if ((int) $row->account_id !== (int) $account->id || (int) $row->user_id !== (int) $account->user_id) {
            throw new RuntimeException('明细不属于该现金账户');
        }
    };
    $invoices = DB::table('invoices')->orderBy('id')->get()->map(static function ($i) use ($attempts): array {
        $settled = $attempts[$i->id];
        $order = DB::table('orders')->where('id', $i->order_id)->sole();
        if ((int) $i->user_id !== 7 || (int) $order->user_id !== 7 || Money::toCents($i->paid_amount) !== Money::toCents($order->paid_amount)
            || (int) $i->status !== ($settled ? InvoiceStatus::PAID : InvoiceStatus::UNPAID)
            || (int) $order->status !== ($settled ? OrderStatus::PAID : OrderStatus::PENDING)) {
            throw new RuntimeException("账单 {$i->id} 或对应订单的终态异常");
        }

        return [
            'id' => (string) $i->id, 'amountCents' => Money::toCents($i->amount), 'paidCents' => Money::toCents($i->paid_amount),
            'paid' => (int) $i->status === InvoiceStatus::PAID,
        ];
    });
    $entries = DB::table('finance_ledger_entries')->orderBy('id')->get()->map(static function ($e) use ($checkOwner): array {
        $checkOwner($e);
        if ($e->account_type !== 'cash' || $e->currency !== 'CNY') {
            throw new RuntimeException('只允许 CNY 现金流水');
        }
        $row = ['id' => (string) $e->id, 'eventType' => $e->event_type, 'changeCents' => Money::toCents($e->change_amount), 'balanceAfterCents' => Money::toCents($e->balance_after)];
        if ($e->source_type === 'invoice') {
            $row['invoiceId'] = (string) $e->source_id;
        }
        if ($e->funding_lot_id !== null) {
            $row['fundingLotId'] = (string) $e->funding_lot_id;
        }

        return $row;
    });
    $lots = DB::table('finance_funding_lots')->orderBy('id')->get()->map(static function ($l) use ($checkOwner): array {
        $checkOwner($l);

        return [
            'id' => (string) $l->id, 'creditEntryId' => (string) $l->entry_id,
            'amountCents' => Money::toCents($l->amount), 'remainingCents' => Money::toCents($l->remaining_amount),
        ];
    });
    $consumptions = DB::table('finance_consumptions')->orderBy('id')->get()->map(static function ($c) use ($checkOwner): array {
        $checkOwner($c);
        if ($c->source_type !== 'invoice' || Money::toCents($c->refunded_amount) !== 0 || Money::toCents($c->restored_amount) !== 0) {
            throw new RuntimeException('样本包含非账单消费或退款、恢复分摊');
        }

        return [
            'debitEntryId' => (string) $c->entry_id, 'lotId' => (string) $c->lot_id,
            'invoiceId' => (string) $c->source_id, 'amountCents' => Money::toCents($c->amount),
        ];
    });

    return ['accountId' => (string) $account->id, 'availableCents' => Money::toCents($account->available_amount),
        'invoices' => $invoices, 'entries' => $entries, 'lots' => $lots, 'consumptions' => $consumptions];
}
