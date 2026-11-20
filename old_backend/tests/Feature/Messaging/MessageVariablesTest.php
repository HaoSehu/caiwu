<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Support\MessageVariables;
use Tests\TestCase;

/**
 * 场景变量别名：短信模板沿用旧变量名时，从邮件/场景的新变量名补齐，
 * 避免模板渲染成空字段而不改变模板文案。
 */
class MessageVariablesTest extends TestCase
{
    public function test_legacy_sms_aliases_are_derived_from_scene_variables(): void
    {
        $allowed = [
            'site_name', 'customer_name', 'display_name', 'recipient_name',
            'invoice_no', 'amount', 'paid_amount', 'expires_at', 'activated_at',
            'billing_cycle_label', 'reason', 'ticket_id', 'ticket_subject',
            'ticket_created_at', 'login_at', 'invoiceid', 'total',
            'product_end_time', 'product_first_time', 'product_binlly_cycle',
            'description', 'ticket_createtime', 'ticketnumber_tickettitle', 'time',
        ];

        $values = MessageVariables::resolve([
            'invoice_no' => 'INV-001',
            'amount' => '99.00',
            'expires_at' => '2026-12-31 23:59:59',
            'activated_at' => '2026-01-01 10:00:00',
            'billing_cycle_label' => '月付',
            'reason' => '到期未续费',
            'ticket_id' => '12',
            'ticket_subject' => '网络不通',
            'ticket_created_at' => '2026-01-01 10:00:00',
            'login_at' => '2026-01-01 11:00:00',
        ], $allowed);

        $this->assertSame('INV-001', $values['invoiceid']);
        $this->assertSame('99.00', $values['total']);
        $this->assertSame('2026-12-31 23:59:59', $values['product_end_time']);
        $this->assertSame('2026-01-01 10:00:00', $values['product_first_time']);
        $this->assertSame('月付', $values['product_binlly_cycle']);
        $this->assertSame('到期未续费', $values['description']);
        $this->assertSame('2026-01-01 10:00:00', $values['ticket_createtime']);
        $this->assertSame('#12 网络不通', $values['ticketnumber_tickettitle']);
        $this->assertSame('2026-01-01 11:00:00', $values['time']);
    }

    public function test_explicit_value_wins_over_alias(): void
    {
        $values = MessageVariables::resolve(
            ['invoice_no' => 'INV-001', 'invoiceid' => 'INV-CUSTOM'],
            ['site_name', 'customer_name', 'display_name', 'recipient_name', 'invoice_no', 'invoiceid'],
        );

        $this->assertSame('INV-CUSTOM', $values['invoiceid']);
    }
}
