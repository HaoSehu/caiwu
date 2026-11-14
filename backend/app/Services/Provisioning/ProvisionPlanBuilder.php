<?php

declare(strict_types=1);

namespace App\Services\Provisioning;

use App\Models\Order;
use App\Models\Product;

/**
 * 履约计划：下单时冻结 option_id → value 与上游标识，履约只读计划。
 *
 * 为什么必须冻结：ProvisionService 原来遍历「当前」products.config_options 重建
 * option 映射，再用订单里保存的 field 值去查 sub_id。一旦运营删选项、改 option id
 * 或回滚发布包，已付订单会按新映射开通（用户买 8C16G 拿到默认规格），或静默丢项。
 *
 * 计划形状：
 * [
 *   'schema_version' => 1,
 *   'product_id' => 12,
 *   'product_type' => 'cloud_server',
 *   'release_id' => 34,
 *   'upstream_product_id' => '1001',
 *   'supplier_binding_id' => 7,
 *   'option_map' => [ '1' => 2, '3' => 11 ],   // option_id => upstream sub id / 区间值
 *   'hostname' => 'web01',
 *   'password_hash' => '...',                   // 只存哈希，密码本身在 config_snapshot
 *   'config_hash' => 'sha256...',
 * ]
 */
class ProvisionPlanBuilder
{
    public const SCHEMA_VERSION = 1;

    /**
     * @param  callable(array<string, mixed>, mixed): (int|null)  $resolveSubId  option → 上游 sub id
     * @param  callable(array<string, mixed>): int  $resolveOptionId
     * @param  callable(array<string, mixed>): string  $parseField
     * @param  list<int>  $rangeTypes
     */
    public function build(
        Product $product,
        array $configSnapshot,
        string $hostname,
        int $releaseId,
        string $productType,
        callable $resolveOptionId,
        callable $resolveSubId,
        callable $parseField,
        array $rangeTypes,
    ): array {
        $optionMap = [];

        foreach ((array) ($product->config_options ?? []) as $item) {
            if (! is_array($item)) {
                continue;
            }

            $optionId = (int) $resolveOptionId($item);
            $field = trim((string) $parseField($item));

            if ($optionId <= 0 || $field === '') {
                continue;
            }

            $type = (int) ($item['option_type'] ?? -1);

            if (in_array($type, $rangeTypes, true)) {
                $value = $configSnapshot[$field] ?? null;

                if ($value === null || $value === '') {
                    continue;
                }

                $optionMap[(string) $optionId] = (int) $value;

                continue;
            }

            if ($field === 'os' && ! empty($configSnapshot['os_sub_id'])) {
                $optionMap[(string) $optionId] = (int) $configSnapshot['os_sub_id'];

                continue;
            }

            $selected = $configSnapshot[$field] ?? null;

            if ($selected === null || $selected === '') {
                continue;
            }

            $subId = $resolveSubId($item, $selected);

            if ($subId !== null) {
                $optionMap[(string) $optionId] = (int) $subId;
            }
        }

        return [
            'schema_version' => self::SCHEMA_VERSION,
            'product_id' => (int) $product->id,
            'product_type' => $productType,
            'release_id' => $releaseId > 0 ? $releaseId : null,
            'upstream_product_id' => (string) ($configSnapshot['__upstream_product_id'] ?? ''),
            'supplier_binding_id' => (int) ($configSnapshot['__supplier_binding_id'] ?? 0) ?: null,
            'option_map' => $optionMap,
            'hostname' => $hostname,
            'password_hash' => trim((string) ($configSnapshot['password'] ?? '')) !== ''
                ? hash('sha256', (string) $configSnapshot['password'])
                : '',
            'config_hash' => hash('sha256', json_encode($configSnapshot, JSON_UNESCAPED_UNICODE)),
            'built_at' => now()->toIso8601String(),
        ];
    }

    public function fromOrder(Order $order): ?array
    {
        $plan = $order->getAttribute('provision_plan_json');

        if (! is_array($plan) || (int) ($plan['schema_version'] ?? 0) !== self::SCHEMA_VERSION) {
            return null;
        }

        return $plan;
    }
}
