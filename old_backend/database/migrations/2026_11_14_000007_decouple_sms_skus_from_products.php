<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 短信资源包脱离商品体系（2026-11-14）。
 *
 * 背景：短信是独立售卖域，早期实现曾把货架项绑到 product_type=sms 的商品上
 * （借商品承担价格/优惠券/账单展示）。这把两个域耦合在一起：
 * - 商品目录里会混进「短信资源包」这类非资源品；
 * - 产品类型枚举（8 个业务类型）里根本没有 sms，绑上去语义就是错的；
 * - 管理端建货架必须先建商品，运营多两步且容易配错价。
 *
 * 本迁移把价格与售卖属性收回短信域自身：
 * - sms_package_skus 增加 price_cents（售价，分），成为价格唯一真源；
 * - product_id 改为可空并保留（仅作为历史溯源，不再参与定价与下单）；
 * - 释放 product_id 的唯一约束，避免「一个商品只能配一个包」的历史限制继续误导。
 *
 * 订单侧同时不再写 product_id：发票商品列本就允许为空（手工账单即如此），
 * 履约只读 meta.sku_id，不依赖商品。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_package_skus')) {
            return;
        }

        if (! Schema::hasColumn('sms_package_skus', 'price_cents')) {
            Schema::table('sms_package_skus', function (Blueprint $table): void {
                $table->unsignedInteger('price_cents')->default(0)->after('valid_days')
                    ->comment('售价（分）：短信域自持价格，不再借用商品 pricing');
            });
        }

        // 历史数据回填：曾绑商品的按商品月付价折分；无商品的保持 0（视为未定价，不可购买）
        DB::table('sms_package_skus')
            ->where('price_cents', 0)
            ->whereNotNull('product_id')
            ->orderBy('id')
            ->chunkById(200, function ($rows): void {
                foreach ($rows as $row) {
                    $pricing = DB::table('products')->where('id', (int) $row->product_id)->value('pricing');
                    $decoded = is_string($pricing) ? json_decode($pricing, true) : $pricing;
                    $monthly = is_array($decoded) ? (float) ($decoded['monthly'] ?? 0) : 0.0;

                    if ($monthly > 0) {
                        DB::table('sms_package_skus')
                            ->where('id', (int) $row->id)
                            ->update(['price_cents' => (int) round($monthly * 100)]);
                    }
                }
            });
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_package_skus') || ! Schema::hasColumn('sms_package_skus', 'price_cents')) {
            return;
        }

        Schema::table('sms_package_skus', function (Blueprint $table): void {
            $table->dropColumn('price_cents');
        });
    }
};
