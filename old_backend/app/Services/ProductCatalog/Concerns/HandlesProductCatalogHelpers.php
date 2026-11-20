<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog\Concerns;

use App\Exceptions\BusinessException;
use App\Models\Product;
use App\Support\CacheKey;
use App\Support\Concerns\NormalizesNullableString;
use App\Support\SiteHomeCacheVersion;
use Illuminate\Support\Facades\Cache;
use Illuminate\Support\Facades\DB;

trait HandlesProductCatalogHelpers
{
    use NormalizesNullableString;

    private const ADMIN_SUMMARY_CACHE_KEY = 'catalog:admin_summary:v1';

    private const SITE_CATALOG_CACHE_KEY = 'catalog:site:v1';

    private const SITE_PRODUCT_TYPES_CACHE_KEY = 'catalog:site:types';

    private const SITE_ROOT_GROUPS_CACHE_KEY = 'catalog:site:root_groups';

    private const SITE_CHILD_GROUPS_CACHE_KEY = 'catalog:site:children';

    private const SITE_GROUP_CATALOG_CACHE_KEY = 'catalog:site:group_catalog';

    private const SITE_PRODUCTS_CACHE_KEY = 'catalog:site:products';

    private const SITE_PRODUCT_STOCK_CACHE_KEY = 'catalog:site:product_stock';

    private const SITE_PRODUCT_TYPES_CACHE_TTL_SECONDS = 900; // 优化：从 300s 提升到 900s（15分钟）

    private const SITE_GROUPS_CACHE_TTL_SECONDS = 900; // 优化：从 300s 提升到 900s（15分钟）

    private const SITE_PRODUCTS_CACHE_TTL_SECONDS = 600; // 优化：从 120s 提升到 600s（10分钟）

    private const SITE_PRODUCT_STOCK_CACHE_TTL_SECONDS = 10; // 保持实时性，不调整

    private function forgetSiteCatalogCache(): void
    {
        // 整体注册为 afterCommit 回调：多数调用方（如 ProductCategoryService）在 DB::transaction()
        // 内触发失效。若在事务提交前就 bump 版本号，并发请求会用新版本键缓存住提交前的旧目录，
        // 提交后不再有第二次失效——旧数据要挂满整个 600-900 秒 TTL。afterCommit 的语义（Laravel 实测）：
        // 无事务立即执行、事务提交后执行、事务回滚则丢弃——三种场景都是想要的行为。
        DB::afterCommit(function (): void {
            Cache::forget(self::ADMIN_SUMMARY_CACHE_KEY);
            Cache::forget(self::SITE_CATALOG_CACHE_KEY);

            // 站点商品缓存由 bumpSiteCatalogCacheVersion() 的版本号统一控制失效，
            // 无需单独清理带 tag 的缓存键（且整个仓库从未向 tag 写入任何键）。
            $this->bumpSiteCatalogCacheVersion();

            // 首页聚合缓存内嵌 root_groups（含分类顺序），分类排序/移动后必须一并失效。
            SiteHomeCacheVersion::bump();
        });
    }

    private function bumpSiteCatalogCacheVersion(): void
    {
        Cache::put(CacheKey::siteCatalogSplitVersion(), $this->siteCacheVersion() + 1, now()->addYear());
    }

    private function siteCacheVersion(): int
    {
        return max(1, (int) Cache::get(CacheKey::siteCatalogSplitVersion(), 1));
    }

    private function siteCacheKey(string $cacheSuffix): string
    {
        return $cacheSuffix.':v'.$this->siteCacheVersion();
    }

    private function resolveDisplayStock(Product $product): int
    {
        $liveStock = $product->getAttribute('live_stock');

        if ($liveStock === null || $liveStock === '') {
            return (int) ($product->stock ?? 0);
        }

        return (int) $liveStock;
    }

    private function buildReorderedIds(
        array $scopeIds,
        int $movingId,
        ?int $referenceId,
        string $position,
        string $entityLabel,
    ): array {
        $currentIds = collect($scopeIds)
            ->map(fn ($id) => (int) $id)
            ->filter(fn (int $id) => $id > 0)
            ->values()
            ->all();

        if ($referenceId !== null && $referenceId === $movingId) {
            return $currentIds;
        }

        $filteredIds = array_values(array_filter($currentIds, fn (int $id) => $id !== $movingId));

        if ($referenceId === null || $position === 'append') {
            $filteredIds[] = $movingId;

            return $filteredIds;
        }

        $referenceIndex = array_search((int) $referenceId, $filteredIds, true);
        throw_if($referenceIndex === false, new BusinessException("目标{$entityLabel}位置已失效，请刷新后重试"));

        $insertIndex = $position === 'before' ? (int) $referenceIndex : ((int) $referenceIndex + 1);
        array_splice($filteredIds, $insertIndex, 0, [$movingId]);

        return $filteredIds;
    }

    private function normalizePricing(mixed $pricing): array
    {
        if (! is_array($pricing)) {
            return [];
        }

        $normalized = [];

        foreach ($pricing as $cycle => $amount) {
            if ($amount === null || $amount === '') {
                continue;
            }

            if (! is_numeric($amount)) {
                continue;
            }

            $value = (float) $amount;

            // 显式 0 元是合法配置（免费商品/免费首月），必须原样保留：
            // 丢弃它会让「0 元商品」在库里退化成「该周期未配置」，
            // 下单被 hasBillingCyclePrice() 判为配置错误，0 元账单永远产生不出来。
            // 负数与非法值仍然丢弃。
            if ($value < 0) {
                continue;
            }

            $normalized[(string) $cycle] = number_format($value, 2, '.', '');
        }

        $monthly = isset($normalized['monthly']) && is_numeric($normalized['monthly'])
            ? (float) $normalized['monthly']
            : null;

        // 月价为正时才按月数推导其它周期；月价为 0 不做推导——
        // 免费周期必须由管理员显式配置，避免把 0 元误推成「所有周期全免费」。
        if ($monthly !== null && $monthly > 0) {
            $importPricingMonths = ['monthly' => 1, 'quarterly' => 3, 'semiannually' => 6, 'annually' => 12];
            foreach ($importPricingMonths as $cycle => $months) {
                if (! array_key_exists($cycle, $normalized)) {
                    $normalized[$cycle] = number_format($monthly * $months, 2, '.', '');
                }
            }
        }

        return $normalized;
    }

    private function normalizeConfigOptions(mixed $configOptions): array
    {
        return is_array($configOptions) ? $configOptions : [];
    }

    private function normalizeNullableInt(mixed $value): ?int
    {
        if ($value === null || $value === '' || (int) $value <= 0) {
            return null;
        }

        return (int) $value;
    }
}
