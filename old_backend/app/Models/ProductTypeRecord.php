<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\HasMany;

/**
 * 产品类型注册表：业务类型即能力契约。
 *
 * 与 App\Constants\ProductType 的分工：
 * - 本模型是运行时真源：默认购买/控制台模板、计费形态、交付形态、能力清单；
 * - 常量类只保留 8 值枚举的 seed 与「未知值归一」工具，不再决定模板与能力。
 *
 * @property string $code
 * @property string $label
 * @property string|null $purchase_template_key
 * @property string|null $console_template_key
 * @property array|null $capabilities_json
 * @property string $billing_mode
 * @property string $fulfillment_mode
 * @property bool $plugin_driven
 * @property bool $is_enabled
 */
class ProductTypeRecord extends Model
{
    public const BILLING_RECURRING = 'recurring';

    public const BILLING_ONE_TIME = 'one_time';

    public const BILLING_USAGE = 'usage';

    public const FULFILLMENT_PROVISIONING = 'provisioning';

    public const FULFILLMENT_ENTITLEMENT = 'entitlement_grant';

    public const FULFILLMENT_MANUAL = 'manual';

    protected $table = 'product_types';

    protected $fillable = [
        'code',
        'label',
        'icon',
        'purchase_template_key',
        'console_template_key',
        'capabilities_json',
        'billing_mode',
        'fulfillment_mode',
        'plugin_driven',
        'sort_order',
        'is_enabled',
    ];

    protected function casts(): array
    {
        return [
            'capabilities_json' => 'array',
            'plugin_driven' => 'boolean',
            'is_enabled' => 'boolean',
            'sort_order' => 'integer',
        ];
    }

    public function attributeSchemas(): HasMany
    {
        return $this->hasMany(CatalogAttributeSchema::class, 'product_type_code', 'code');
    }

    public function capabilities(): array
    {
        $items = $this->capabilities_json;
        $result = [];

        if (! is_array($items)) {
            return [];
        }

        foreach ($items as $value) {
            if (is_string($value) && trim($value) !== '') {
                $result[] = $value;
            }
        }

        return $result;
    }

    public function hasCapability(string $capability): bool
    {
        return in_array($capability, $this->capabilities(), true);
    }

    public function isOneTime(): bool
    {
        return $this->billing_mode === self::BILLING_ONE_TIME;
    }

    public function grantsEntitlement(): bool
    {
        return $this->fulfillment_mode === self::FULFILLMENT_ENTITLEMENT;
    }
}
