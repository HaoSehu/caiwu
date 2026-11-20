<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog;

use App\Models\Product;
use App\Models\ProductRelease;
use App\Models\ReleaseRollout;
use App\Models\User;
use Illuminate\Support\Facades\Cache;

/**
 * 发布包解析：给定商品与访问者，返回「此刻应生效」的发布包。
 *
 * 规则（破坏性重构后为唯一读路径之一）：
 * 1. products.active_release_id 指向 PUBLISHED 的发布包 → 基线；
 * 2. 若该商品存在启用中的灰度规则，且命中当前访问者 → 使用灰度包；
 * 3. 两者都不满足 → null，调用方 fail-closed（不回落「当前商品行」）。
 *
 * percent 分桶用 user_id + release_id + salt 稳定哈希；匿名访问 user_id=0，
 * 按 cookie/会话哈希在调用方传入的 salt 中体现，避免匿名用户每次刷新换版本。
 */
class ReleaseResolver
{
    private const CACHE_TTL_SECONDS = 60;

    /** @var array<int, ProductRelease|null> */
    private array $memo = [];

    /**
     * @return array{release: ProductRelease|null, release_id: int|null, rollout_id: int|null, hit_reason: string}
     */
    public function resolve(Product $product, ?User $user = null, string $salt = ''): array
    {
        $userId = $user instanceof User ? (int) $user->id : 0;
        $customerType = $user instanceof User ? (string) $user->customer_type : 'personal';
        $activeReleaseId = (int) ($product->active_release_id ?? 0);

        if ($activeReleaseId <= 0) {
            return ['release' => null, 'release_id' => null, 'rollout_id' => null, 'hit_reason' => 'no_active_release'];
        }

        $rollout = $this->matchingRollout($product->id, $userId, $customerType, $salt);

        if ($rollout !== null) {
            $release = $this->release($rollout->release_id);

            if ($release !== null) {
                return [
                    'release' => $release,
                    'release_id' => (int) $release->id,
                    'rollout_id' => (int) $rollout->id,
                    'hit_reason' => $rollout->scope_type,
                ];
            }
        }

        $release = $this->release($activeReleaseId);

        return [
            'release' => $release,
            'release_id' => $release?->id,
            'rollout_id' => null,
            'hit_reason' => $release === null ? 'active_release_missing' : 'active_release',
        ];
    }

    public function release(int $releaseId): ?ProductRelease
    {
        if ($releaseId <= 0) {
            return null;
        }

        if (array_key_exists($releaseId, $this->memo)) {
            return $this->memo[$releaseId];
        }

        return $this->memo[$releaseId] = Cache::remember(
            'catalog:release:'.$releaseId,
            self::CACHE_TTL_SECONDS,
            static fn () => ProductRelease::query()->find($releaseId)
        );
    }

    /**
     * 取商品当前生效的发布包（不含灰度），用于写路径与回滚基准。
     */
    public function activeRelease(Product $product): ?ProductRelease
    {
        return $this->release((int) ($product->active_release_id ?? 0));
    }

    /**
     * 读取发布包中的冻结字段；发布包缺失时返回调用方给的默认值。
     */
    public function manifestValue(?ProductRelease $release, string $key, mixed $default = null): mixed
    {
        if (! $release instanceof ProductRelease) {
            return $default;
        }

        $manifest = (array) ($release->manifest_json ?? []);

        return array_key_exists($key, $manifest) ? $manifest[$key] : $default;
    }

    public function flush(int $releaseId): void
    {
        unset($this->memo[$releaseId]);
        Cache::forget('catalog:release:'.$releaseId);
    }

    private function matchingRollout(int $productId, int $userId, string $customerType, string $salt): ?ReleaseRollout
    {
        $rollouts = Cache::remember(
            'catalog:rollouts:'.$productId,
            self::CACHE_TTL_SECONDS,
            static fn () => ReleaseRollout::query()
                ->where('is_enabled', true)
                ->whereIn('release_id', ProductRelease::query()
                    ->select('id')
                    ->where('product_id', $productId)
                    ->whereIn('status', ProductRelease::PUBLISHED_STATUSES))
                ->orderByDesc('id')
                ->get()
                ->all()
        );

        foreach ($rollouts as $rollout) {
            if ($rollout->matches($userId, $customerType, $salt)) {
                return $rollout;
            }
        }

        return null;
    }
}
