<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog;

use App\Exceptions\BusinessException;
use App\Models\CatalogAttributeSchema;

/**
 * 属性 Schema 校验器：声明式，不执行脚本。
 *
 * 支持的约束：required / min / max / step / enum / depends_on。
 * depends_on 形状：[['field' => 'os', 'in' => ['linux','windows']]]，全部满足才要求本字段。
 *
 * 设计取舍：
 * - 只做「配置合法性」校验，不做计价——价格仍由 HandlesOrderCalculation 的唯一算价路径决定；
 * - 校验失败抛 BusinessException，与 checkout 其它守卫同口径（42200 统一映射）；
 * - 无 Schema 时放行（存量商品尚未建 Schema，不能因缺配置而拒绝下单）。
 */
class AttributeSchemaValidator
{
    public function validate(string $productTypeCode, array $config): void
    {
        $schema = CatalogAttributeSchema::activeFor($productTypeCode);

        if ($schema === null) {
            return;
        }

        foreach ((array) ($schema->schema_json ?? []) as $field) {
            if (! is_array($field)) {
                continue;
            }

            $code = trim((string) ($field['code'] ?? ''));

            if ($code === '') {
                continue;
            }

            if (! $this->isApplicable($field, $config)) {
                continue;
            }

            $value = $config[$code] ?? null;

            if ($this->isBlank($value)) {
                if ((bool) ($field['required'] ?? false)) {
                    $label = trim((string) ($field['label'] ?? $code));
                    throw new BusinessException('该商品需要填写「'.$label.'」', 42201);
                }

                continue;
            }

            $this->assertType($field, $code, $value);
            $this->assertRange($field, $code, $value);
            $this->assertEnum($field, $code, $value);
        }
    }

    /**
     * depends_on 全部条件满足时该字段才生效；无条件时永远生效。
     */
    private function isApplicable(array $field, array $config): bool
    {
        $dependsOn = $field['depends_on'] ?? null;

        if (! is_array($dependsOn) || $dependsOn === []) {
            return true;
        }

        foreach ($dependsOn as $condition) {
            if (! is_array($condition)) {
                return false;
            }

            $dependField = trim((string) ($condition['field'] ?? ''));
            $expected = $condition['in'] ?? $condition['equals'] ?? null;

            if ($dependField === '') {
                return false;
            }

            $actual = $config[$dependField] ?? null;

            if (is_array($expected)) {
                if (! in_array((string) $actual, array_map('strval', $expected), true)) {
                    return false;
                }

                continue;
            }

            if ((string) $actual !== (string) $expected) {
                return false;
            }
        }

        return true;
    }

    private function assertType(array $field, string $code, mixed $value): void
    {
        $type = (string) ($field['data_type'] ?? 'string');
        $label = trim((string) ($field['label'] ?? $code));

        if ($type === 'integer' && ! is_numeric($value)) {
            throw new BusinessException('「'.$label.'」必须是数字', 42201);
        }

        if ($type === 'integer' && is_numeric($value) && (float) $value !== floor((float) $value)) {
            throw new BusinessException('「'.$label.'」必须是整数', 42201);
        }

        if ($type === 'decimal' && ! is_numeric($value)) {
            throw new BusinessException('「'.$label.'」必须是数字', 42201);
        }

        if ($type === 'boolean' && ! is_bool($value) && ! in_array($value, ['0', '1', 0, 1], true)) {
            throw new BusinessException('「'.$label.'」取值非法', 42201);
        }
    }

    private function assertRange(array $field, string $code, mixed $value): void
    {
        if (! is_numeric($value)) {
            return;
        }

        $label = trim((string) ($field['label'] ?? $code));
        $numeric = (float) $value;

        if (isset($field['min']) && $numeric < (float) $field['min']) {
            throw new BusinessException('「'.$label.'」不能小于 '.$field['min'], 42201);
        }

        if (isset($field['max']) && $numeric > (float) $field['max']) {
            throw new BusinessException('「'.$label.'」不能大于 '.$field['max'], 42201);
        }

        if (isset($field['step']) && (float) $field['step'] > 0) {
            $step = (float) $field['step'];
            $remainder = fmod($numeric - (float) ($field['min'] ?? 0), $step);

            if ($remainder > 1e-6 && abs($remainder - $step) > 1e-6) {
                throw new BusinessException('「'.$label.'」必须是 '.$field['step'].' 的整数倍', 42201);
            }
        }
    }

    private function assertEnum(array $field, string $code, mixed $value): void
    {
        $enum = $field['enum'] ?? null;

        if (! is_array($enum) || $enum === []) {
            return;
        }

        $label = trim((string) ($field['label'] ?? $code));
        $allowed = array_map('strval', $enum);

        if (! in_array((string) $value, $allowed, true)) {
            throw new BusinessException('「'.$label.'」取值不在允许范围内', 42201);
        }
    }

    private function isBlank(mixed $value): bool
    {
        return $value === null || (is_string($value) && trim($value) === '');
    }
}
