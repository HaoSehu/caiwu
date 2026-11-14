<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 产品类型注册表 + 体验模板注册表（2026-11-14）。
 *
 * 把「8 个 PHP 常量」与「compute/port_mapping 二值枚举」升级为数据：
 * - product_types：业务类型即能力契约，声明默认购买/控制台模板与能力清单；
 * - experience_templates：购买页与控制台模板注册表，key 由前端组件注册表实现，
 *   后端只校验 key 存在并下发 schema；
 * - catalog_attribute_schemas：按类型版本化的属性字典，驱动服务端配置校验。
 *
 * 全部为新增表，不改既有列；已有 products.console_template 与 product_type 继续作为
 * 取值来源，但白名单改为查询注册表，不再写死两值。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('product_types')) {
            Schema::create('product_types', function (Blueprint $table): void {
                $table->comment('产品类型注册表：业务类型即能力契约，替代 8 值 PHP 常量作为运行时真源');
                $table->id();
                $table->string('code', 50)->unique('product_types_code_unique')->comment('稳定业务类型编码，如 cloud_server');
                $table->string('label', 50)->comment('展示名称');
                $table->string('icon', 50)->default('')->comment('前端图标键');
                $table->string('purchase_template_key', 64)->nullable()->comment('默认购买页模板 key；null=不可在线购买');
                $table->string('console_template_key', 64)->nullable()->comment('默认控制台模板 key；null=无控制台');
                $table->json('capabilities_json')->nullable()->comment('能力清单，如 provisioning/entitlement_grant/manual');
                $table->string('billing_mode', 16)->default('recurring')->comment('计费形态：recurring/one_time/usage');
                $table->string('fulfillment_mode', 16)->default('provisioning')->comment('交付形态：provisioning/entitlement_grant/manual');
                $table->boolean('plugin_driven')->default(false)->comment('是否由上游插件声明购买/控制台能力');
                $table->unsignedSmallInteger('sort_order')->default(0)->comment('排序值');
                $table->boolean('is_enabled')->default(true)->comment('是否启用');
                $table->timestamps();

                $table->index(['is_enabled', 'sort_order'], 'product_types_enabled_sort_idx');
            });
        }

        if (! Schema::hasTable('experience_templates')) {
            Schema::create('experience_templates', function (Blueprint $table): void {
                $table->comment('体验模板注册表：购买页与控制台模板，kind+key 唯一，前端按 key 渲染');
                $table->id();
                $table->string('kind', 16)->comment('模板类型：purchase 购买页 / console 控制台');
                $table->string('key', 64)->comment('模板键，如 compute / port_mapping / package');
                $table->string('name', 64)->comment('展示名称');
                $table->unsignedInteger('version')->default(1)->comment('模板版本，前端按此协商');
                $table->json('schema_json')->nullable()->comment('布局与槽位描述');
                $table->json('component_whitelist_json')->nullable()->comment('允许使用的注册组件键');
                $table->string('checksum', 64)->default('')->comment('schema 内容校验和');
                $table->boolean('is_builtin')->default(false)->comment('是否内置模板（不可删除）');
                $table->boolean('is_enabled')->default(true)->comment('是否启用');
                $table->timestamps();

                $table->unique(['kind', 'key'], 'experience_templates_kind_key_unique');
            });
        }

        if (! Schema::hasTable('catalog_attribute_schemas')) {
            Schema::create('catalog_attribute_schemas', function (Blueprint $table): void {
                $table->comment('品类属性 Schema：按产品类型版本化的字段字典，驱动服务端配置校验');
                $table->id();
                $table->string('product_type_code', 50)->comment('所属产品类型 code');
                $table->unsignedInteger('version')->default(1)->comment('Schema 版本');
                $table->json('schema_json')->comment('字段定义数组');
                $table->string('checksum', 64)->default('')->comment('内容校验和');
                $table->boolean('is_active')->default(false)->comment('是否为该类型当前生效版本');
                $table->timestamps();

                $table->unique(['product_type_code', 'version'], 'catalog_attribute_schemas_type_version_unique');
                $table->index(['product_type_code', 'is_active'], 'catalog_attribute_schemas_active_idx');
            });
        }
    }

    public function down(): void
    {
        Schema::dropIfExists('catalog_attribute_schemas');
        Schema::dropIfExists('experience_templates');
        Schema::dropIfExists('product_types');
    }
};
