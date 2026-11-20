<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\FinanceLedgerEventType;
use App\Constants\InvoiceType;
use App\Http\Resources\Finance\FinanceLedgerResource;
use App\Models\FinanceLedgerEntry;
use Illuminate\Http\Request;
use Tests\TestCase;

/**
 * 客户账单/台账列表在「payment 关联已预加载但记录为 null」时不得 500。
 *
 * 生产事故（2026-11-17 起）：FinanceLedgerResource::isAutoRenew() 直接
 * method_exists($payment, 'callbackPayload')，而 $payment 来自
 * $this->whenLoaded('payment')——关联已预加载、主键为空时返回 null，
 * 于是 method_exists(null, ...) 抛 TypeError，GET /api/v2/client/ledger 返回 500。
 * 修复后只对 Payment 实例调用 callbackPayload()。
 */
class FinanceLedgerResourceNullPaymentTest extends TestCase
{
    private function renewEntry(): FinanceLedgerEntry
    {
        $entry = new FinanceLedgerEntry;
        $entry->forceFill([
            'id' => 991001,
            'entry_no' => 'LE-TEST-991001',
            'user_id' => 7,
            'account_type' => 'cash',
            'event_type' => FinanceLedgerEventType::INVOICE_PAYMENT,
            'change_amount' => '-9.90',
            'balance_after' => '10.00',
            'currency' => 'CNY',
            'remark' => '续费账单',
            'operator_name' => '',
            'trace_id' => '',
        ]);
        // 关键场景：payment 关联"已加载"但其值为 null
        $entry->setRelation('payment', null);
        $entry->setRelation('user', null);
        $entry->setRelation('invoice', $this->renewInvoice());

        return $entry;
    }

    private function renewInvoice(): \App\Models\Invoice
    {
        $invoice = new \App\Models\Invoice;
        $invoice->forceFill([
            'id' => 88001,
            'invoice_no' => 'zd202611190000000001',
            'type' => InvoiceType::RENEW,
            'status' => 1,
            'amount' => '9.90',
            'paid_amount' => '9.90',
            // 非自动续费：不写 auto_renew，迫使代码走到 payment 分支
            'config_snapshot' => [],
        ]);
        $invoice->setRelation('order', null);

        return $invoice;
    }

    public function test_null_loaded_payment_does_not_throw(): void
    {
        $payload = FinanceLedgerResource::make($this->renewEntry())->resolve(Request::create('/api/v2/client/ledger'));

        // 手动续费（payment 为 null → 无法判定自动续费），且不得抛异常
        $this->assertSame('manual_renew', $payload['business_scene']);
        $this->assertSame('手动续费', $payload['business_scene_label']);
        $this->assertNull($payload['payment']);
    }

    public function test_invoice_absent_still_returns_funds_scene(): void
    {
        $entry = $this->renewEntry();
        $entry->setRelation('invoice', null);

        $payload = FinanceLedgerResource::make($entry)->resolve(Request::create('/api/v2/client/ledger'));

        // 无账单时走既有兜底，不应受本次修复影响
        $this->assertSame('funds', $payload['business_scene']);
    }
}
