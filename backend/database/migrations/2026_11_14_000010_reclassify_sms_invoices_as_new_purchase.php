<?php

declare(strict_types=1);

use App\Constants\InvoiceType;
use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;

/**
 * 短信资源包账单改判为「新购」（2026-11-14）。
 *
 * 背景：短信是独立售卖域的独立商品，购买链路直接建账单（无订单、无商品）。
 * 初版为了复用「无订单账单」的履约分派，把 type 写成了 upgrade，于是
 * 支付页/账单列表把它标成「附加配置账单」——语义错位：附加配置是给已有
 * 主机加带宽/IP，而这里买的是一份全新的资源包。
 *
 * 现在下单侧已改为 type=new（InvoiceType::NEW_PURCHASE），履约仍按
 * config_pricing_snapshot.meta.kind=sms_package 分派，与 type 无关。
 * 本迁移只回填历史数据，让老账单与新账单展示一致。
 *
 * 只动 meta.kind=sms_package 的账单：其它 upgrade 账单（主机升降级、流量包）
 * 的语义确实是「附加配置」，不能一起改。
 */
return new class extends Migration
{
    public function up(): void
    {
        $affected = DB::table('invoices')
            ->where('type', InvoiceType::UPGRADE)
            ->where('config_pricing_snapshot->meta->kind', 'sms_package')
            ->update([
                'type' => InvoiceType::NEW_PURCHASE,
                'updated_at' => now(),
            ]);

        if ($affected > 0) {
            logger()->info('[短信资源包] 历史账单类型已由 upgrade 回填为 new', [
                'affected' => $affected,
            ]);
        }
    }

    public function down(): void
    {
        // 回滚只撤掉「仍然是短信账单」的行；已经被其它流程改过类型的行不猜。
        DB::table('invoices')
            ->where('type', InvoiceType::NEW_PURCHASE)
            ->where('config_pricing_snapshot->meta->kind', 'sms_package')
            ->update([
                'type' => InvoiceType::UPGRADE,
                'updated_at' => now(),
            ]);
    }
};
