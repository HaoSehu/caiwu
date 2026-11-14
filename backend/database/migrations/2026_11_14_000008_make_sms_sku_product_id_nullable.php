<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * sms_package_skus.product_id 改为可空并释放唯一约束（2026-11-14）。
 *
 * 前置迁移 2026_11_14_000007 已把价格收回短信域（price_cents），
 * 这一步完成最后的解耦：货架项不再要求绑定商品。
 *
 * 为什么要显式改列：建表迁移写的是 nullable，但实库（含从 dump 恢复的环境）
 * 该列是 NOT NULL，靠 hasTable 守卫跳过了建表语句，导致两侧定义漂移。
 * 这里用 information_schema 判断当前可空性，再决定是否改列，避免在
 * 已经是 nullable 的库上重复执行 ALTER。
 *
 * 唯一约束一并删除：原意是「一个商品只能配一个包」，解耦后该约束失去语义，
 * 留着会阻止多个货架项共用 NULL（MySQL 虽允许多个 NULL，但语义上已无意义）。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_package_skus')) {
            return;
        }

        $column = DB::selectOne(
            'SELECT IS_NULLABLE FROM information_schema.COLUMNS
             WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?',
            ['sms_package_skus', 'product_id']
        );

        if ($column !== null && strtoupper((string) $column->IS_NULLABLE) === 'NO') {
            Schema::table('sms_package_skus', function (Blueprint $table): void {
                $table->unsignedBigInteger('product_id')->nullable()
                    ->comment('历史溯源用，已不参与定价与下单；新货架项为空')
                    ->change();
            });
        }

        if ($this->indexExists('sms_package_skus', 'sms_package_skus_product_unique')) {
            Schema::table('sms_package_skus', function (Blueprint $table): void {
                $table->dropUnique('sms_package_skus_product_unique');
            });
        }

        // 查询形态：按上下架 + 排序取货架
        if (! $this->indexExists('sms_package_skus', 'sms_package_skus_status_sort_idx')) {
            Schema::table('sms_package_skus', function (Blueprint $table): void {
                $table->index(['status', 'sort_order'], 'sms_package_skus_status_sort_idx');
            });
        }
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_package_skus')) {
            return;
        }

        if (! $this->indexExists('sms_package_skus', 'sms_package_skus_product_unique')) {
            Schema::table('sms_package_skus', function (Blueprint $table): void {
                $table->unique('product_id', 'sms_package_skus_product_unique');
            });
        }
    }

    private function indexExists(string $table, string $index): bool
    {
        return DB::selectOne(
            'SELECT 1 as found FROM information_schema.STATISTICS
             WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ? LIMIT 1',
            [$table, $index]
        ) !== null;
    }
};
