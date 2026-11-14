<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 发布与审批账本 + 订单履约计划（2026-11-14）。
 *
 * 解决的问题：
 * - 商品当前「保存即生效」，没有草稿/审批/发布/灰度/回滚，改价与下架不可复核；
 * - 发布与审批记录若写 activity_logs，会被 30 天在线 + keep_days 清理掉，无法举证；
 * - 履约按当前 products.config_options 重建 option 映射，改配置后历史订单会错配。
 *
 * 本迁移只新增表与可空列，不改既有数据：
 * - product_releases：不可变发布快照 + 活动指针；
 * - release_rollouts：灰度定向；
 * - release_events：append-only 发布事件账本（无删除入口）；
 * - approval_requests：审批队列（append-only 决策记录）；
 * - orders.provision_plan_json：下单时冻结的履约计划。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('product_releases')) {
            Schema::create('product_releases', function (Blueprint $table): void {
                $table->comment('商品发布包：不可变配置快照，发布/灰度/回滚的唯一单元');
                $table->id();
                $table->unsignedBigInteger('product_id')->comment('所属商品');
                $table->unsignedInteger('version')->comment('商品维度递增版本号');
                $table->json('manifest_json')->comment('冻结的发布内容：类型、模板、价格、配置、购买限制、能力');
                $table->string('checksum', 64)->comment('manifest 内容校验和');
                $table->string('status', 16)->default('draft')->comment('draft/reviewing/approved/scheduled/published/offline/superseded');
                $table->unsignedBigInteger('requested_by')->nullable()->comment('提交人 admin_users.id');
                $table->unsignedBigInteger('approved_by')->nullable()->comment('审批人 admin_users.id');
                $table->dateTime('publish_at')->nullable()->comment('定时生效时间');
                $table->dateTime('published_at')->nullable()->comment('实际生效时间');
                $table->unsignedBigInteger('superseded_by')->nullable()->comment('被哪个版本替换');
                $table->string('reason', 255)->default('')->comment('提交/驳回/回滚原因');
                $table->timestamps();

                $table->unique(['product_id', 'version'], 'product_releases_product_version_unique');
                $table->index(['product_id', 'status'], 'product_releases_product_status_idx');
                $table->index(['status', 'publish_at'], 'product_releases_status_publish_idx');
            });
        }

        if (! Schema::hasTable('release_rollouts')) {
            Schema::create('release_rollouts', function (Blueprint $table): void {
                $table->comment('发布灰度定向：白名单、分群、百分比，按稳定哈希命中');
                $table->id();
                $table->unsignedBigInteger('release_id')->comment('目标发布包');
                $table->string('scope_type', 16)->default('all')->comment('all/user/segment/percent');
                $table->json('scope_value')->nullable()->comment('白名单用户 ID 或分群值');
                $table->unsignedTinyInteger('percentage')->default(100)->comment('百分比 0-100，按 user_id+salt 稳定哈希');
                $table->dateTime('starts_at')->nullable()->comment('开始时间');
                $table->dateTime('ends_at')->nullable()->comment('结束时间');
                $table->boolean('is_enabled')->default(true)->comment('是否启用');
                $table->timestamps();

                $table->index(['release_id', 'is_enabled'], 'release_rollouts_release_enabled_idx');
            });
        }

        if (! Schema::hasTable('release_events')) {
            Schema::create('release_events', function (Blueprint $table): void {
                $table->comment('发布事件账本，append-only，无删除入口，用于发布/回滚/灰度举证');
                $table->id();
                $table->unsignedBigInteger('release_id')->nullable()->comment('关联发布包');
                $table->unsignedBigInteger('product_id')->nullable()->comment('关联商品');
                $table->string('event', 32)->comment('submitted/approved/rejected/published/rollout_changed/rolled_back/offline');
                $table->unsignedBigInteger('actor_id')->nullable()->comment('操作人 admin_users.id');
                $table->string('actor_name', 100)->default('')->comment('操作人快照');
                $table->json('before_json')->nullable()->comment('变更前快照');
                $table->json('after_json')->nullable()->comment('变更后快照');
                $table->string('checksum', 64)->default('')->comment('事件内容校验和');
                $table->string('reason', 255)->default('')->comment('原因');
                $table->string('trace_id', 64)->default('')->comment('链路 ID');
                $table->dateTime('occurred_at')->comment('发生时间');
                $table->timestamp('created_at')->nullable();

                $table->index(['product_id', 'occurred_at'], 'release_events_product_time_idx');
                $table->index(['release_id', 'occurred_at'], 'release_events_release_time_idx');
            });
        }

        if (! Schema::hasTable('approval_requests')) {
            Schema::create('approval_requests', function (Blueprint $table): void {
                $table->comment('审批队列：编辑与发布分权，决策记录 append-only 语义');
                $table->id();
                $table->string('subject_type', 32)->comment('审批对象：product_release/template/product');
                $table->unsignedBigInteger('subject_id')->comment('对象主键');
                $table->string('action', 32)->comment('publish/price_change/offline/template_change');
                $table->string('risk_level', 16)->default('medium')->comment('low/medium/high');
                $table->string('payload_hash', 64)->default('')->comment('提交内容指纹，防止审批后被篡改');
                $table->string('status', 16)->default('pending')->comment('pending/approved/rejected/expired');
                $table->unsignedBigInteger('requested_by')->nullable()->comment('提交人');
                $table->unsignedBigInteger('decided_by')->nullable()->comment('决策人');
                $table->string('reason', 255)->default('')->comment('提交或驳回原因');
                $table->dateTime('decided_at')->nullable()->comment('决策时间');
                $table->timestamps();

                $table->index(['status', 'created_at'], 'approval_requests_status_created_idx');
                $table->index(['subject_type', 'subject_id'], 'approval_requests_subject_idx');
            });
        }

        if (Schema::hasTable('orders') && ! Schema::hasColumn('orders', 'provision_plan_json')) {
            Schema::table('orders', function (Blueprint $table): void {
                $table->json('provision_plan_json')->nullable()->after('config_pricing_snapshot')
                    ->comment('下单时冻结的履约计划：option_id→value、上游商品、供应商绑定、主机名、os_sub_id');
            });
        }
    }

    public function down(): void
    {
        if (Schema::hasTable('orders') && Schema::hasColumn('orders', 'provision_plan_json')) {
            Schema::table('orders', function (Blueprint $table): void {
                $table->dropColumn('provision_plan_json');
            });
        }

        Schema::dropIfExists('approval_requests');
        Schema::dropIfExists('release_events');
        Schema::dropIfExists('release_rollouts');
        Schema::dropIfExists('product_releases');
    }
};
