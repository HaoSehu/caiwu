<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 资源包按账单唯一（2026-11-14）。
 *
 * 背景：SmsPackageGrantService 的注释一直写着「唯一索引兜底并发」，但建表时
 * 只给了 invoice_id 普通索引，真正的幂等只靠 lockForUpdate。
 *
 * 为什么必须补：支付回调会重放（网关重试、人工补单、补偿扫描并发），
 * 行锁只在「同一事务已提交」的前提下有效；两个连接几乎同时进入事务时，
 * 后到者可能拿到空结果并各插一行，结果是**一张账单发两次包**（少发货的反面）。
 * 数据库唯一约束是唯一不依赖应用逻辑的兜底。
 *
 * 兼容处理：
 * - 先清理历史上可能已存在的重复行（保留最早发放的那一行，其余置 invoice_id = null
 *   并写日志，不删除资产）；
 * - MySQL 唯一索引允许多个 NULL，管理端发放（invoice_id 为空）不受影响。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_resource_packs')) {
            return;
        }

        // 1. 找出重复的 invoice_id（>1 行），保留 id 最小的一行作为「真实发放」
        $duplicates = DB::table('sms_resource_packs')
            ->select('invoice_id', DB::raw('COUNT(*) as total'), DB::raw('MIN(id) as keep_id'))
            ->whereNotNull('invoice_id')
            ->groupBy('invoice_id')
            ->havingRaw('COUNT(*) > 1')
            ->get();

        foreach ($duplicates as $row) {
            $invoiceId = (int) $row->invoice_id;
            $keepId = (int) $row->keep_id;

            // 解绑重复行而不是删除：资产与流水必须保留，便于人工核实与后续补偿
            $detached = DB::table('sms_resource_packs')
                ->where('invoice_id', $invoiceId)
                ->where('id', '<>', $keepId)
                ->update([
                    'invoice_id' => null,
                    'remark' => DB::raw("CONCAT(remark, ' [重复发放已解绑 invoice=".$invoiceId."]')"),
                ]);

            if ($detached > 0) {
                logger()->warning('[短信资源包] 发现同一账单重复发放，已解绑多余资源包', [
                    'invoice_id' => $invoiceId,
                    'kept_pack_id' => $keepId,
                    'detached_rows' => $detached,
                ]);
            }
        }

        // 2. 普通索引 → 唯一索引（同名替换，避免两条索引并存）
        Schema::table('sms_resource_packs', function (Blueprint $table): void {
            $table->dropIndex('sms_resource_packs_invoice_idx');
        });

        Schema::table('sms_resource_packs', function (Blueprint $table): void {
            $table->unique('invoice_id', 'sms_resource_packs_invoice_unique');
        });
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_resource_packs')) {
            return;
        }

        Schema::table('sms_resource_packs', function (Blueprint $table): void {
            $table->dropUnique('sms_resource_packs_invoice_unique');
        });

        Schema::table('sms_resource_packs', function (Blueprint $table): void {
            $table->index('invoice_id', 'sms_resource_packs_invoice_idx');
        });
    }
};
