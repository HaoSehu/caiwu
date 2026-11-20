<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 客户端角色与菜单模板（2026-11-14）。
 *
 * 现状：客户侧没有角色/权限模型，菜单是前端静态路由，后端无法按客户类型裁剪。
 * 本迁移只加最小可用的两类资源：
 * - users.customer_type：商业分群（personal/enterprise/channel），只影响菜单、展示与
 *   价格资格，不授予任何管理动作；
 * - customer_menu_profiles：按客户类型的菜单键清单，后端下发、前端按 key 映射路由。
 *
 * 不做组织/项目/多租户，那些属于后续阶段；这里不预留无效字段。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (Schema::hasTable('users') && ! Schema::hasColumn('users', 'customer_type')) {
            Schema::table('users', function (Blueprint $table): void {
                $table->string('customer_type', 16)->default('personal')->after('member_level_id')
                    ->comment('商业分群：personal 个人 / enterprise 企业 / channel 渠道；不授予管理权限');
                $table->index('customer_type', 'users_customer_type_idx');
            });
        }

        if (! Schema::hasTable('customer_menu_profiles')) {
            Schema::create('customer_menu_profiles', function (Blueprint $table): void {
                $table->comment('客户类型菜单模板：后端下发菜单键，前端按 key 映射静态路由');
                $table->id();
                $table->string('customer_type', 16)->unique('customer_menu_profiles_type_unique')
                    ->comment('对应 users.customer_type');
                $table->json('menu_keys_json')->comment('菜单键数组，按顺序下发');
                $table->json('action_whitelist_json')->nullable()->comment('该分群允许的动作键；null=按能力与状态判定');
                $table->unsignedInteger('version')->default(1)->comment('模板版本，进缓存键');
                $table->timestamps();
            });
        }
    }

    public function down(): void
    {
        Schema::dropIfExists('customer_menu_profiles');

        if (Schema::hasTable('users') && Schema::hasColumn('users', 'customer_type')) {
            Schema::table('users', function (Blueprint $table): void {
                $table->dropIndex('users_customer_type_idx');
                $table->dropColumn('customer_type');
            });
        }
    }
};
