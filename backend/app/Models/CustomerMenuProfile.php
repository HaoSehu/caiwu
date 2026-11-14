<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;

/**
 * 客户类型菜单模板。
 *
 * 菜单是后端下发的「键」，不是前端自由决定的路由：前端维护 key→路由的静态映射，
 * 后端只决定某个客户类型能拿到哪些 key。菜单隐藏不等于授权，动作仍由
 * ConsoleActionPolicy 按能力、状态与资源归属判定。
 *
 * @property string $customer_type
 * @property array $menu_keys_json
 * @property array|null $action_whitelist_json
 * @property int $version
 */
class CustomerMenuProfile extends Model
{
    public const TYPE_PERSONAL = 'personal';

    public const TYPE_ENTERPRISE = 'enterprise';

    public const TYPE_CHANNEL = 'channel';

    protected $table = 'customer_menu_profiles';

    protected $fillable = [
        'customer_type',
        'menu_keys_json',
        'action_whitelist_json',
        'version',
    ];

    protected function casts(): array
    {
        return [
            'menu_keys_json' => 'array',
            'action_whitelist_json' => 'array',
            'version' => 'integer',
        ];
    }

    /**
     * 未配置时的默认菜单：与当前控制台静态路由保持一致，避免升级后菜单消失。
     *
     * @return list<string>
     */
    public static function defaultMenuKeys(): array
    {
        return [
            'dashboard',
            'services',
            'sms',
            'orders',
            'invoices',
            'payments',
            'recharges',
            'coupons',
            'tickets',
            'notices',
            // 帮助中心：控制台把 ClientHelp 映射到 'help'，默认键里缺它会让
            // 「帮助中心」对全部客户从侧栏消失（菜单裁剪只认下发键）。
            'help',
            'referral',
            'api-keys',
            'api-docs',
            'profile',
        ];
    }

    /**
     * @return list<string>
     */
    public static function menuKeysFor(string $customerType): array
    {
        $profile = static::query()->where('customer_type', $customerType)->first();

        if ($profile === null) {
            return self::defaultMenuKeys();
        }

        $keys = array_values(array_filter(
            (array) $profile->menu_keys_json,
            static fn ($value): bool => is_string($value) && trim($value) !== ''
        ));

        return $keys !== [] ? $keys : self::defaultMenuKeys();
    }

    /**
     * 动作白名单：null 表示不额外限制，仍按能力与状态判定。
     *
     * @return list<string>|null
     */
    public static function actionWhitelistFor(string $customerType): ?array
    {
        $profile = static::query()->where('customer_type', $customerType)->first();

        if ($profile === null || $profile->action_whitelist_json === null) {
            return null;
        }

        return array_values(array_filter(
            (array) $profile->action_whitelist_json,
            static fn ($value): bool => is_string($value) && trim($value) !== ''
        ));
    }
}
