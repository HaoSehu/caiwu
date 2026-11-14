<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;

/**
 * 体验模板注册表：购买页与控制台模板。
 *
 * 前端按 kind+key 在自己的注册表里找组件；后端只保证 key 存在、版本已知，
 * 不再把 compute/port_mapping 写成 PHP 常量白名单。
 *
 * @property string $kind
 * @property string $key
 * @property int $version
 * @property array|null $schema_json
 * @property array|null $component_whitelist_json
 * @property bool $is_builtin
 * @property bool $is_enabled
 */
class ExperienceTemplate extends Model
{
    public const KIND_PURCHASE = 'purchase';

    public const KIND_CONSOLE = 'console';

    protected $table = 'experience_templates';

    protected $fillable = [
        'kind',
        'key',
        'name',
        'version',
        'schema_json',
        'component_whitelist_json',
        'checksum',
        'is_builtin',
        'is_enabled',
    ];

    protected function casts(): array
    {
        return [
            'schema_json' => 'array',
            'component_whitelist_json' => 'array',
            'version' => 'integer',
            'is_builtin' => 'boolean',
            'is_enabled' => 'boolean',
        ];
    }

    public static function purchaseExists(string $key): bool
    {
        return static::query()
            ->where('kind', self::KIND_PURCHASE)
            ->where('key', $key)
            ->where('is_enabled', true)
            ->exists();
    }

    public static function consoleExists(string $key): bool
    {
        return static::query()
            ->where('kind', self::KIND_CONSOLE)
            ->where('key', $key)
            ->where('is_enabled', true)
            ->exists();
    }
}
