<?php

declare(strict_types=1);

use App\Models\ExperienceTemplate;
use App\Models\ProductTypeRecord;
use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\Schema;

/**
 * 产品类型 / 体验模板 / 属性 Schema 的初始注册数据（2026-11-14）。
 *
 * 破坏性重构前提：注册表成为运行时真源后，必须先把现有 6 个一级分组用到的类型、
 * 两个内置控制台模板、以及一条兜底购买模板种进去，否则上线即全部不可售。
 *
 * 幂等：按 code / (kind,key) 做 updateOrInsert；重复执行只更新描述字段。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('product_types')) {
            return;
        }

        $now = now();

        /** @var list<array<string, mixed>> $types */
        $types = [
            ['code' => 'cloud_server', 'label' => '云服务器', 'icon' => 'Platform', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => false, 'capabilities_json' => ['provisioning', 'renewal', 'console_actions'], 'sort_order' => 1],
            ['code' => 'game_cloud', 'label' => '游戏云', 'icon' => 'Gamepad', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => false, 'capabilities_json' => ['provisioning', 'renewal', 'console_actions'], 'sort_order' => 2],
            ['code' => 'cloud_desktop', 'label' => '云电脑', 'icon' => 'Desktop', 'purchase_template_key' => 'compute', 'console_template_key' => 'port_mapping', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => false, 'capabilities_json' => ['provisioning', 'renewal', 'console_actions', 'network_forwarding'], 'sort_order' => 3],
            ['code' => 'bare_metal', 'label' => '裸金属', 'icon' => 'Server', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => false, 'capabilities_json' => ['provisioning', 'renewal', 'console_actions'], 'sort_order' => 4],
            ['code' => 'cdn', 'label' => 'CDN', 'icon' => 'Node', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => false, 'capabilities_json' => ['provisioning', 'renewal'], 'sort_order' => 5],
            ['code' => 'physical_machine', 'label' => '物理机', 'icon' => 'Server', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'manual', 'plugin_driven' => false, 'capabilities_json' => ['manual_delivery'], 'sort_order' => 6],
            ['code' => 'web_hosting', 'label' => '虚拟主机', 'icon' => 'Monitor', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => false, 'capabilities_json' => ['provisioning', 'renewal'], 'sort_order' => 7],
            ['code' => 'other', 'label' => '其他', 'icon' => 'Grid', 'purchase_template_key' => 'compute', 'console_template_key' => 'compute', 'billing_mode' => 'recurring', 'fulfillment_mode' => 'provisioning', 'plugin_driven' => true, 'capabilities_json' => [], 'sort_order' => 8],
        ];

        foreach ($types as $type) {
            ProductTypeRecord::query()->updateOrInsert(
                ['code' => $type['code']],
                array_merge($type, [
                    'capabilities_json' => json_encode($type['capabilities_json'], JSON_UNESCAPED_UNICODE),
                    'is_enabled' => true,
                    'created_at' => $now,
                    'updated_at' => $now,
                ])
            );
        }

        if (! Schema::hasTable('experience_templates')) {
            return;
        }

        /** @var list<array<string, mixed>> $templates */
        $templates = [
            ['kind' => 'purchase', 'key' => 'compute', 'name' => '标准配置器', 'schema_json' => ['blocks' => ['region', 'plan', 'config', 'cycle', 'summary']], 'component_whitelist_json' => ['region-select', 'plan-table', 'config-fields', 'cycle-select', 'quantity-input', 'hostname-input', 'contact-fields'], 'is_builtin' => true],
            ['kind' => 'purchase', 'key' => 'package', 'name' => '套餐/数量型', 'schema_json' => ['blocks' => ['plan', 'quantity', 'summary']], 'component_whitelist_json' => ['plan-table', 'quantity-input', 'contact-fields'], 'is_builtin' => true],
            ['kind' => 'console', 'key' => 'compute', 'name' => '实例控制台', 'schema_json' => ['screens' => ['overview', 'monitor', 'security', 'nat', 'logs', 'finance', 'vnc']], 'component_whitelist_json' => [], 'is_builtin' => true],
            ['kind' => 'console', 'key' => 'port_mapping', 'name' => '端口映射控制台', 'schema_json' => ['screens' => ['overview', 'monitor', 'security', 'nat', 'logs', 'finance', 'vnc']], 'component_whitelist_json' => [], 'is_builtin' => true],
            ['kind' => 'console', 'key' => 'package', 'name' => '资源包控制台', 'schema_json' => ['screens' => ['overview', 'logs', 'finance']], 'component_whitelist_json' => [], 'is_builtin' => true],
        ];

        foreach ($templates as $template) {
            ExperienceTemplate::query()->updateOrInsert(
                ['kind' => $template['kind'], 'key' => $template['key']],
                array_merge($template, [
                    'schema_json' => json_encode($template['schema_json'], JSON_UNESCAPED_UNICODE),
                    'component_whitelist_json' => json_encode($template['component_whitelist_json'], JSON_UNESCAPED_UNICODE),
                    'version' => 1,
                    'checksum' => hash('sha256', json_encode($template['schema_json'])),
                    'is_enabled' => true,
                    'created_at' => $now,
                    'updated_at' => $now,
                ])
            );
        }
    }

    public function down(): void
    {
        if (Schema::hasTable('product_types')) {
            ProductTypeRecord::query()->whereIn('code', [
                'cloud_server', 'game_cloud', 'cloud_desktop', 'bare_metal',
                'cdn', 'physical_machine', 'web_hosting', 'other',
            ])->delete();
        }

        if (Schema::hasTable('experience_templates')) {
            ExperienceTemplate::query()->where('is_builtin', true)->delete();
        }
    }
};
