<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Support\Carbon;

/**
 * 平台短信通道，对应参考文档的 channel_id。
 *
 * 两层语义必须分清：
 * - 租户看到的 `channel_id` 是本表主键（平台标识）；
 * - 发给上游的 `channel_id` 是 provider_channel_id（上游 int），0 表示不发送该参数、
 *   由上游选默认通道。
 *
 * `provider_key` 指向一个售卖上游（upstream 域、声明 ProvidesSmsSending 的插件）。
 * 同一平台可以并存多个售卖上游，每条通道各指一家；校验在 SmsChannelService 里做，
 * 不靠数据库约束（插件可随时卸载）。
 *
 * 注意：管理端「短信通道」页面与 `/v2/admin/sms/channels` 接口已于 2026-11-15 下线，
 * 本表改为数据层维护（存量通道继续参与发送路由），不要再新建管理端入口。
 *
 * @property int $id
 * @property string $code
 * @property string $name
 * @property string $provider_key
 * @property int $provider_channel_id
 * @property bool $status
 * @property int $priority
 * @property int $weight
 * @property int $price_cents_per_segment
 * @property int $daily_cap
 * @property array<int, string>|null $supports_regions_json
 * @property Carbon|null $last_health_at
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsChannel extends Model
{
    protected $fillable = [
        'code',
        'name',
        'provider_key',
        'provider_channel_id',
        'status',
        'priority',
        'weight',
        'price_cents_per_segment',
        'daily_cap',
        'supports_regions_json',
        'last_health_at',
    ];

    protected function casts(): array
    {
        return [
            'provider_channel_id' => 'integer',
            'status' => 'boolean',
            'priority' => 'integer',
            'weight' => 'integer',
            'price_cents_per_segment' => 'integer',
            'daily_cap' => 'integer',
            'supports_regions_json' => 'array',
            'last_health_at' => 'datetime',
        ];
    }
}
