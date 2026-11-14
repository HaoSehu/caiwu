<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 删除 sms_package_skus.product_id（2026-11-14）。
 *
 * 短信是独立售卖域：货架项的价格、条数、有效期全部自持，不再有任何商品关联。
 * 前置迁移 000007/000008 已把价格收回（price_cents）并把该列放开为可空，
 * 这一步把残留列彻底删掉——留着会让人误以为还能绑商品，且新代码已不写它。
 *
 * 安全约束：只有在**全部货架项都没有 product_id**时才允许删列。
 * 若仍有非空值，说明有人还在用旧语义建货架，此时直接失败比静默丢关联更安全。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_package_skus') || ! Schema::hasColumn('sms_package_skus', 'product_id')) {
            return;
        }

        $bound = DB::table('sms_package_skus')->whereNotNull('product_id')->count();

        if ($bound > 0) {
            throw new RuntimeException(sprintf(
                '仍有 %d 条货架项绑定了 product_id，请先迁移为自持价格（price_cents）后再删除该列。',
                $bound
            ));
        }

        // 先删依赖该列的唯一索引，再删列（否则部分 MySQL 版本会拒绝）
        if ($this->indexExists('sms_package_skus', 'sms_package_skus_product_unique')) {
            Schema::table('sms_package_skus', function (Blueprint $table): void {
                $table->dropUnique('sms_package_skus_product_unique');
            });
        }

        Schema::table('sms_package_skus', function (Blueprint $table): void {
            $table->dropColumn('product_id');
        });
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_package_skus') || Schema::hasColumn('sms_package_skus', 'product_id')) {
            return;
        }

        Schema::table('sms_package_skus', function (Blueprint $table): void {
            $table->unsignedBigInteger('product_id')->nullable()->after('id')
                ->comment('已废弃：短信独立售卖，货架项不再关联商品');
        });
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
