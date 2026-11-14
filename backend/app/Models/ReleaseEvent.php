<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;

/**
 * 发布事件账本（append-only）。
 *
 * 不继承 SoftDeletes、不提供删除入口：发布、审批、回滚、灰度的举证不依赖
 * activity_logs（后者在线仅 30 天且管理员可按 keep_days 物理删除）。
 *
 * @property string $event
 * @property string $checksum
 */
class ReleaseEvent extends Model
{
    public const EVENT_SUBMITTED = 'submitted';

    public const EVENT_APPROVED = 'approved';

    public const EVENT_REJECTED = 'rejected';

    public const EVENT_PUBLISHED = 'published';

    public const EVENT_ROLLOUT_CHANGED = 'rollout_changed';

    public const EVENT_ROLLED_BACK = 'rolled_back';

    public const EVENT_OFFLINE = 'offline';

    protected $table = 'release_events';

    public const UPDATED_AT = null;

    protected $fillable = [
        'release_id',
        'product_id',
        'event',
        'actor_id',
        'actor_name',
        'before_json',
        'after_json',
        'checksum',
        'reason',
        'trace_id',
        'occurred_at',
        'created_at',
    ];

    protected function casts(): array
    {
        return [
            'before_json' => 'array',
            'after_json' => 'array',
            'occurred_at' => 'datetime',
        ];
    }

    /**
     * 统一写入入口：禁止调用方自行 created_at 或改写 checksum。
     */
    public static function record(
        string $event,
        ?int $releaseId,
        ?int $productId,
        int $actorId,
        string $actorName,
        ?array $before,
        ?array $after,
        string $reason = '',
        string $traceId = '',
    ): self {
        $payload = [
            'release_id' => $releaseId,
            'product_id' => $productId,
            'event' => $event,
            'actor_id' => $actorId,
            'actor_name' => $actorName,
            'before_json' => $before,
            'after_json' => $after,
            'reason' => $reason,
            'trace_id' => $traceId,
            'occurred_at' => now(),
        ];

        $payload['checksum'] = hash('sha256', json_encode($payload, JSON_UNESCAPED_UNICODE));

        return self::query()->create($payload);
    }
}
