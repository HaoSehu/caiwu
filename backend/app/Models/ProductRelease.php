<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Database\Eloquent\Relations\HasMany;
use Illuminate\Database\Eloquent\Relations\HasOne;

/**
 * 商品发布包：不可变配置快照。
 *
 * 发布、灰度、回滚、审计都以它为单位；products 行降级为「草稿 + 活动指针」。
 * manifest_json 冻结：产品类型、购买/控制台模板 key、价格、配置项、购买限制、能力、
 * 属性 Schema 版本。已发布行不允许原地修改，只能新建版本。
 *
 * @property int $product_id
 * @property int $version
 * @property array $manifest_json
 * @property string $status
 */
class ProductRelease extends Model
{
    public const STATUS_DRAFT = 'draft';

    public const STATUS_REVIEWING = 'reviewing';

    public const STATUS_APPROVED = 'approved';

    public const STATUS_SCHEDULED = 'scheduled';

    public const STATUS_PUBLISHED = 'published';

    public const STATUS_OFFLINE = 'offline';

    public const STATUS_SUPERSEDED = 'superseded';

    public const PUBLISHED_STATUSES = [self::STATUS_PUBLISHED, self::STATUS_SCHEDULED];

    public const EDITABLE_STATUSES = [self::STATUS_DRAFT];

    protected $table = 'product_releases';

    protected $fillable = [
        'product_id',
        'version',
        'manifest_json',
        'checksum',
        'status',
        'requested_by',
        'approved_by',
        'publish_at',
        'published_at',
        'superseded_by',
        'reason',
    ];

    protected function casts(): array
    {
        return [
            'manifest_json' => 'array',
            'version' => 'integer',
            'publish_at' => 'datetime',
            'published_at' => 'datetime',
            'requested_by' => 'integer',
            'approved_by' => 'integer',
            'superseded_by' => 'integer',
        ];
    }

    public function product(): BelongsTo
    {
        return $this->belongsTo(Product::class, 'product_id');
    }

    public function rollouts(): HasMany
    {
        return $this->hasMany(ReleaseRollout::class, 'release_id');
    }

    public function events(): HasMany
    {
        return $this->hasMany(ReleaseEvent::class, 'release_id')->orderBy('occurred_at');
    }

    public function activeRollout(): HasOne
    {
        return $this->hasOne(ReleaseRollout::class, 'release_id')
            ->where('is_enabled', true)
            ->latestOfMany();
    }

    public function isEditable(): bool
    {
        return in_array($this->status, self::EDITABLE_STATUSES, true);
    }

    public function manifest(string $key, mixed $default = null): mixed
    {
        $manifest = $this->manifest_json;

        return array_key_exists($key, $manifest) ? $manifest[$key] : $default;
    }
}
