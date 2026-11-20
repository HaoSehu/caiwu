<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 发布灰度定向。
 *
 * scope_type=all 时对所有人生效；user 时为白名单；segment 时为 customer_type 命中；
 * percent 时按 user_id + salt 做稳定哈希，同一用户每次请求落同一侧。
 *
 * @property int $release_id
 * @property string $scope_type
 * @property array|null $scope_value
 * @property int $percentage
 * @property Carbon|null $starts_at
 * @property Carbon|null $ends_at
 * @property bool $is_enabled
 */
class ReleaseRollout extends Model
{
    public const SCOPE_ALL = 'all';

    public const SCOPE_USER = 'user';

    public const SCOPE_SEGMENT = 'segment';

    public const SCOPE_PERCENT = 'percent';

    protected $table = 'release_rollouts';

    protected $fillable = [
        'release_id',
        'scope_type',
        'scope_value',
        'percentage',
        'starts_at',
        'ends_at',
        'is_enabled',
    ];

    protected function casts(): array
    {
        return [
            'scope_value' => 'array',
            'percentage' => 'integer',
            'is_enabled' => 'boolean',
            'starts_at' => 'datetime',
            'ends_at' => 'datetime',
        ];
    }

    public function release(): BelongsTo
    {
        return $this->belongsTo(ProductRelease::class, 'release_id');
    }

    public function isWithinWindow(): bool
    {
        $now = now();

        if ($this->starts_at !== null && $this->starts_at->greaterThan($now)) {
            return false;
        }

        return ! ($this->ends_at !== null && $this->ends_at->lessThan($now));
    }

    /**
     * 灰度命中判定。percent 用稳定哈希，不做随机，避免同一用户刷新两次看到不同版本。
     */
    public function matches(int $userId, string $customerType, string $salt): bool
    {
        if (! $this->is_enabled || ! $this->isWithinWindow()) {
            return false;
        }

        $value = (array) ($this->scope_value ?? []);

        return match ($this->scope_type) {
            self::SCOPE_ALL => true,
            self::SCOPE_USER => in_array($userId, array_map('intval', $value), true),
            self::SCOPE_SEGMENT => in_array($customerType, array_map('strval', $value), true),
            self::SCOPE_PERCENT => $this->bucket($userId, $salt) < max(0, min(100, $this->percentage)),
            default => false,
        };
    }

    private function bucket(int $userId, string $salt): int
    {
        $hash = hexdec(substr(hash('sha256', $userId.'|'.$this->release_id.'|'.$salt), 0, 8));

        return (int) ($hash % 100);
    }
}
