<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * products 增加稳定名称与活动发布指针（2026-11-14）。
 *
 * 现状：products 没有 name 列，商品名在读取时由 ProductDisplayNameResolver 实时推导，
 * 账单、官网、控制台、券展示各自推导，容易出现同一商品多个名字。发布与审计也需要
 * 一个稳定标识。
 *
 * 本迁移：
 * - 新增 name 列并回填（优先 custom_display_name，否则取推导值，最后回落「商品 #id」）；
 * - 新增 active_release_id：指向当前生效的发布包，读路径以它为准；
 * - 不删除 custom_display_name，它继续作为「运营改名」的覆盖层。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('products')) {
            return;
        }

        if (! Schema::hasColumn('products', 'name')) {
            Schema::table('products', function (Blueprint $table): void {
                $table->string('name', 190)->default('')->after('id')->comment('稳定商品名，发布与审计的标识');
            });
        }

        if (! Schema::hasColumn('products', 'active_release_id')) {
            Schema::table('products', function (Blueprint $table): void {
                $table->unsignedBigInteger('active_release_id')->nullable()->after('console_template')
                    ->comment('当前生效的发布包 ID；读路径以它为准');
                $table->index('active_release_id', 'products_active_release_idx');
            });
        }

        // 购买页模板的按商品覆盖：ProductTypeResolver::resolvePurchaseTemplateKey()
        // 读的就是这一列（商品显式值 > 类型默认）。此前 StoreProductRequest 放行了
        // purchase_template_key 但表里没有列，运营的选择会被静默丢弃。
        if (! Schema::hasColumn('products', 'purchase_template_key')) {
            Schema::table('products', function (Blueprint $table): void {
                $table->string('purchase_template_key', 64)->nullable()->after('console_template')
                    ->comment('购买页模板 key 的按商品覆盖；null=跟随产品类型默认');
            });
        }

        // 回填名称：只填空值，不覆盖运营已手工维护的 custom_display_name
        DB::table('products')
            ->where('name', '')
            ->orderBy('id')
            ->chunkById(200, function ($rows): void {
                foreach ($rows as $row) {
                    $custom = trim((string) ($row->custom_display_name ?? ''));
                    $fallback = trim((string) ($row->remark ?? ''));

                    DB::table('products')->where('id', $row->id)->update([
                        'name' => $custom !== ''
                            ? $custom
                            : ($fallback !== '' ? $fallback : '商品 #'.$row->id),
                    ]);
                }
            });
    }

    public function down(): void
    {
        if (! Schema::hasTable('products')) {
            return;
        }

        if (Schema::hasColumn('products', 'active_release_id')) {
            Schema::table('products', function (Blueprint $table): void {
                $table->dropIndex('products_active_release_idx');
                $table->dropColumn('active_release_id');
            });
        }

        if (Schema::hasColumn('products', 'name')) {
            Schema::table('products', function (Blueprint $table): void {
                $table->dropColumn('name');
            });
        }

        if (Schema::hasColumn('products', 'purchase_template_key')) {
            Schema::table('products', function (Blueprint $table): void {
                $table->dropColumn('purchase_template_key');
            });
        }
    }
};
