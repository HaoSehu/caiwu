<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;

/**
 * 品类属性 Schema：按产品类型版本化的字段字典。
 *
 * schema_json 结构（数组）：
 * [
 *   ['code' => 'cpu', 'data_type' => 'integer', 'purpose' => ['purchase','pricing'],
 *    'required' => true, 'min' => 1, 'max' => 256, 'enum' => null,
 *    'depends_on' => [['field' => 'os', 'in' => ['linux']]]],
 * ]
 *
 * 服务端只做声明式校验（必填/范围/枚举/依赖），不执行任意脚本。
 *
 * @property string $product_type_code
 * @property int $version
 * @property array $schema_json
 * @property bool $is_active
 */
class CatalogAttributeSchema extends Model
{
    protected $table = 'catalog_attribute_schemas';

    protected $fillable = [
        'product_type_code',
        'version',
        'schema_json',
        'checksum',
        'is_active',
    ];

    protected function casts(): array
    {
        return [
            'schema_json' => 'array',
            'version' => 'integer',
            'is_active' => 'boolean',
        ];
    }

    public static function activeFor(string $productTypeCode): ?self
    {
        return static::query()
            ->where('product_type_code', $productTypeCode)
            ->where('is_active', true)
            ->orderByDesc('version')
            ->first();
    }
}
