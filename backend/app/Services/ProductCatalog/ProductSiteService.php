<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog;

use App\Constants\ProductType;
use App\Models\FirstProductGroup;
use App\Models\Product;
use App\Models\SecondProductGroup;
use App\Models\ThirdProductGroup;
use App\Services\ProductCatalog\Concerns\HandlesProductCatalogHelpers;
use App\Support\Money;
use App\Support\ProductGroupHierarchyFields;
use App\Support\SiteProductGroupQuery;
use Illuminate\Contracts\Pagination\LengthAwarePaginator as LengthAwarePaginatorContract;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Support\Facades\Cache;

class ProductSiteService
{
    use HandlesProductCatalogHelpers;

    /**
     * @var array<int, array{cpu_model_name: string, cpu_base_frequency: string, cpu_turbo_frequency: string}>|null
     */
    private ?array $cpuModelPayloadByProductId = null;

    public function __construct(
        private readonly CpuModelCatalogService $cpuModelCatalogService,
        private readonly InstanceSpecCatalogService $instanceSpecCatalogService,
        private readonly ?ProductDisplayNameResolver $productDisplayNameResolver = null,
    ) {}

    /**
     * 商品种类/一级分组的增删改与排序会改到首页内嵌的 root_groups，
     * 这些入口不在分类服务里，需由调用方显式触发同一套失效。
     */
    public function flushSiteCatalogCache(): void
    {
        $this->forgetSiteCatalogCache();
    }

    public function siteProductTypes(): array
    {
        return $this->rememberSitePayload(
            self::SITE_PRODUCT_TYPES_CACHE_KEY,
            self::SITE_PRODUCT_TYPES_CACHE_TTL_SECONDS,
            function () {
                $visibleProductTypes = ProductType::visibleValues();
                if ($visibleProductTypes === []) {
                    return [];
                }

                $firstGroups = FirstProductGroup::query()
                    ->whereIn('code', $visibleProductTypes)
                    ->orderBy('sort_order')
                    ->orderBy('id')
                    ->get()
                    ->keyBy('code');

                $groupCounts = SecondProductGroup::query()
                    ->join('first_product_groups', 'first_product_groups.id', '=', 'second_product_groups.first_product_group_id')
                    ->where('second_product_groups.is_visible', 1)
                    ->where('first_product_groups.is_visible', 1)
                    ->whereIn('first_product_groups.code', $visibleProductTypes)
                    ->selectRaw('first_product_groups.code as product_type, COUNT(second_product_groups.id) as group_count')
                    ->groupBy('first_product_groups.code')
                    ->pluck('group_count', 'product_type');

                $productCounts = Product::query()
                    ->onSale()
                    ->join('third_product_groups', 'third_product_groups.id', '=', 'products.product_group_id')
                    ->join('second_product_groups', 'second_product_groups.id', '=', 'third_product_groups.second_product_group_id')
                    ->join('first_product_groups', 'first_product_groups.id', '=', 'second_product_groups.first_product_group_id')
                    ->where('third_product_groups.is_visible', 1)
                    ->where('second_product_groups.is_visible', 1)
                    ->where('first_product_groups.is_visible', 1)
                    ->whereIn('first_product_groups.code', $visibleProductTypes)
                    ->selectRaw('first_product_groups.code as product_type, COUNT(products.id) as product_count')
                    ->groupBy('first_product_groups.code')
                    ->pluck('product_count', 'product_type');

                // 首页产品分类顺序跟随管理端一级分类的 sort_order；
                // 未建分组记录的常量项按常量清单顺序兜底排在其后。
                // 兜底哨兵用 10 位定值而不是 PHP_INT_MAX：后者是 19 位，会撑破 %010d 的定宽，
                // 只剩首位字符 '9' 大于常规序号的 '0' 这一个偶然条件在支撑排序正确性。
                $firstGroupOrder = $firstGroups->keys()->flip();
                $constantOrder = array_flip($visibleProductTypes);
                $sentinel = 9999999999;

                return collect(ProductType::visibleItems())
                    ->sortBy(function (array $item) use ($firstGroupOrder, $constantOrder, $sentinel): string {
                        $value = (string) ($item['value'] ?? '');

                        return sprintf(
                            '%010d-%010d',
                            (int) $firstGroupOrder->get($value, $sentinel),
                            (int) ($constantOrder[$value] ?? $sentinel),
                        );
                    })
                    ->map(function (array $item) use ($firstGroups, $groupCounts, $productCounts) {
                        $value = (string) ($item['value'] ?? '');
                        $firstGroup = $firstGroups->get($value);
                        $groupCount = (int) ($groupCounts[$value] ?? 0);
                        $businessProductType = ProductType::businessValueForFirstGroup(
                            $firstGroup,
                            $item['product_type'] ?? $value
                        );
                        $label = $firstGroup instanceof FirstProductGroup
                            ? (string) $firstGroup->name
                            : (string) ($item['label'] ?? ProductType::labelOf($value));

                        return [
                            'id' => (int) ($item['internal_id'] ?? ProductType::routeIdOf($value)),
                            'value' => $value,
                            'label' => $label,
                            'product_type' => $businessProductType,
                            'product_type_label' => ProductType::businessLabelOf($businessProductType),
                            'product_type_icon' => ProductType::businessIconOf($businessProductType),
                            'product_type_plugin_driven' => ProductType::isPluginDriven($businessProductType),
                            'first_product_group_id' => $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : null,
                            'first_product_group_code' => $value,
                            'first_product_group_name' => $label,
                            'icon' => (string) ($item['icon'] ?? ProductType::iconOf($value)),
                            'group_count' => $groupCount,
                            'product_count' => (int) ($productCounts[$value] ?? 0),
                        ];
                    })
                    ->filter(fn (array $item) => $item['id'] > 0 && $item['value'] !== '' && $item['group_count'] > 0)
                    ->values()
                    ->all();
            }
        );
    }

    public function siteRootGroups(?string $firstGroupCode = null): array
    {
        $cacheSuffix = self::SITE_ROOT_GROUPS_CACHE_KEY.':'.($firstGroupCode ?: 'all');

        return $this->rememberSitePayload(
            $cacheSuffix,
            self::SITE_GROUPS_CACHE_TTL_SECONDS,
            function () use ($firstGroupCode) {
                $visibleProductTypes = ProductType::visibleValues();
                if ($visibleProductTypes === []) {
                    return [];
                }

                return SiteProductGroupQuery::visibleSecondGroups($firstGroupCode)
                    ->select([
                        'second_product_groups.id',
                        'second_product_groups.first_product_group_id',
                        'second_product_groups.name',
                        'second_product_groups.description',
                        'second_product_groups.slug',
                        'second_product_groups.sort_order',
                    ])
                    ->with(['firstProductGroup'])
                    ->withCount([
                        'thirdProductGroups as children_count' => fn (Builder $query) => $query->where('is_visible', 1),
                    ])
                    ->selectSub(
                        Product::query()
                            ->selectRaw('COUNT(*)')
                            ->join('third_product_groups', 'third_product_groups.id', '=', 'products.product_group_id')
                            ->whereColumn('third_product_groups.second_product_group_id', 'second_product_groups.id')
                            ->where('third_product_groups.is_visible', 1)
                            ->where('products.status', 1),
                        'child_product_count'
                    )
                    ->orderBy('sort_order')
                    ->orderBy('id')
                    ->get()
                    ->map(fn (SecondProductGroup $group) => $this->transformSiteRootGroup($group))
                    ->values()
                    ->all();
            }
        );
    }

    public function siteChildGroups(int $groupId): array
    {
        $cacheSuffix = self::SITE_CHILD_GROUPS_CACHE_KEY.':'.$groupId;

        return $this->rememberSitePayload(
            $cacheSuffix,
            self::SITE_GROUPS_CACHE_TTL_SECONDS,
            function () use ($groupId) {
                $secondGroup = $this->resolveVisibleSecondProductGroup($groupId);
                if (! $secondGroup) {
                    return [];
                }

                return ThirdProductGroup::query()
                    ->select([
                        'id',
                        'second_product_group_id',
                        'name',
                        'description',
                        'slug',
                        'sort_order',
                    ])
                    ->where('is_visible', 1)
                    ->where('second_product_group_id', (int) $secondGroup->id)
                    ->with(['secondProductGroup.firstProductGroup'])
                    ->withCount([
                        'products as product_count' => fn (Builder $query) => $query->onSale(),
                    ])
                    ->orderBy('sort_order')
                    ->orderBy('id')
                    ->get()
                    ->map(fn (ThirdProductGroup $group) => $this->transformSiteChildGroup($group))
                    ->values()
                    ->all();
            }
        );
    }

    public function siteGroupCatalog(int $groupId): array
    {
        $cacheSuffix = self::SITE_GROUP_CATALOG_CACHE_KEY.':'.$groupId;

        return $this->rememberSitePayload(
            $cacheSuffix,
            self::SITE_PRODUCTS_CACHE_TTL_SECONDS,
            function () use ($groupId) {
                $secondGroup = $this->resolveVisibleSecondProductGroup($groupId);
                if (! $secondGroup) {
                    return [
                        'effective_product_group_id' => $groupId,
                        'effective_product_group_level' => null,
                        'children' => [],
                        'items_by_group' => [],
                    ];
                }

                $children = $this->siteChildGroups($groupId);
                $groupIds = array_values(array_unique(
                    array_map(
                        static fn (array $item): int => (int) ($item['id'] ?? 0),
                        $children
                    )
                ));

                return [
                    'effective_product_group_id' => (int) $secondGroup->id,
                    'effective_product_group_level' => 2,
                    'children' => $children,
                    'items_by_group' => $this->siteProductsByGroupIds($groupIds),
                ];
            }
        );
    }

    public function siteProductsByGroupIds(array $groupIds): array
    {
        $normalizedGroupIds = $this->normalizeSiteGroupIds($groupIds);
        $visibleProductTypes = ProductType::visibleValues();

        if ($normalizedGroupIds === [] || $visibleProductTypes === []) {
            return [];
        }

        $visibleGroupIds = $this->resolveVisibleProductGroupIds($normalizedGroupIds);

        if ($visibleGroupIds['third'] === []) {
            return [];
        }

        $productsByGroup = Product::query()
            ->onSale()
            ->whereIn('product_group_id', $visibleGroupIds['third'])
            ->with([
                'productGroup.secondProductGroup.firstProductGroup',
            ])
            ->select([
                'id',
                'product_type',
                ...Product::optionalSelectColumns([
                    'custom_display_name',
                    'product_group_id',
                    'service_type_code',
                ]),
                'purchase_requires',
                'config_options',
                'pricing',
                'setup_fee',
                'stock',
                'auto_setup',
                'sort_order',
            ])
            ->orderBy('sort_order')
            ->orderBy('id')
            ->get()
            ->groupBy(fn (Product $product) => (int) $product->product_group_id);

        // 拆分商品的源商品一次预载：目录会把本批商品逐行解析展示名，逐行回源会随行数放大成 N 次单查（N+1）。
        $this->resolveProductDisplayNameResolver()->preloadSourceProducts($productsByGroup->flatten(1));

        $instanceSpecMap = $this->instanceSpecCatalogService->resolveProductSpecMap(
            collect($productsByGroup)
                ->flatten(1)
                ->map(fn (Product $product) => (int) $product->id)
                ->values()
                ->all()
        );

        return collect($normalizedGroupIds)
            ->filter(fn (int $groupId) => in_array($groupId, $visibleGroupIds['third'], true))
            ->map(function (int $groupId) use ($productsByGroup, $instanceSpecMap) {
                return [
                    'effective_product_group_id' => $groupId,
                    'products' => $productsByGroup
                        ->get($groupId, collect())
                        ->map(fn (Product $product) => $this->transformSiteProductCard($product, $instanceSpecMap[(int) $product->id] ?? []))
                        ->values()
                        ->all(),
                ];
            })
            ->values()
            ->all();
    }

    private function transformSiteRootGroup(SecondProductGroup $group): array
    {
        $directProductCount = (int) ($group->direct_product_count ?? 0);
        $childProductCount = (int) ($group->child_product_count ?? 0);
        $firstGroup = $group->firstProductGroup;
        $firstGroupCode = trim((string) ($firstGroup?->code ?? ''));
        $productType = ProductType::businessValueForFirstGroup($firstGroup, $firstGroupCode);
        $productTypeId = $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : ProductType::routeIdOf($firstGroupCode);
        $firstGroupName = (string) ($firstGroup?->name ?? ProductType::labelOf($firstGroupCode));

        return [
            'id' => (int) $group->id,
            'product_type' => $productType,
            'product_type_id' => $productTypeId,
            'product_type_label' => ProductType::businessLabelOf($productType),
            'first_product_group_id' => $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : null,
            'first_product_group_code' => $firstGroupCode,
            'first_product_group_name' => $firstGroupName,
            'second_product_group_id' => (int) $group->id,
            'second_product_group_name' => (string) $group->name,
            'second_product_group_parent_id' => $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : null,
            'second_product_group_parent_name' => $firstGroupName,
            'third_product_group_id' => null,
            'third_product_group_name' => null,
            'effective_product_group_id' => (int) $group->id,
            'effective_product_group_level' => 2,
            ...ProductGroupHierarchyFields::forGroupNode($firstGroupName, (string) $group->name, null, 2),
            'service_type_code' => $productType,
            'name' => (string) $group->name,
            'slogan' => (string) ($group->description ?? ''),
            'slug' => (string) ($group->slug ?? ''),
            'children_count' => (int) ($group->children_count ?? 0),
            'direct_product_count' => $directProductCount,
            'product_count' => $directProductCount + $childProductCount,
        ];
    }

    private function transformSiteChildGroup(ThirdProductGroup $group): array
    {
        $secondGroup = $group->secondProductGroup;
        $firstGroup = $secondGroup?->firstProductGroup;
        $firstGroupCode = trim((string) ($firstGroup?->code ?? ''));
        $productType = ProductType::businessValueForFirstGroup($firstGroup, $firstGroupCode);
        $productTypeId = $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : ProductType::routeIdOf($firstGroupCode);
        $firstGroupName = (string) ($firstGroup?->name ?? ProductType::labelOf($firstGroupCode));
        $secondGroupName = (string) ($secondGroup?->name ?? '');

        return [
            'id' => (int) $group->id,
            'parent_id' => $secondGroup instanceof SecondProductGroup ? (int) $secondGroup->id : null,
            'product_type' => $productType,
            'product_type_id' => $productTypeId,
            'product_type_label' => ProductType::businessLabelOf($productType),
            'first_product_group_id' => $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : null,
            'first_product_group_code' => $firstGroupCode,
            'first_product_group_name' => $firstGroupName,
            'second_product_group_id' => $secondGroup instanceof SecondProductGroup ? (int) $secondGroup->id : null,
            'second_product_group_name' => $secondGroupName,
            'second_product_group_parent_id' => $firstGroup instanceof FirstProductGroup ? (int) $firstGroup->id : null,
            'second_product_group_parent_name' => $firstGroupName,
            'third_product_group_id' => (int) $group->id,
            'third_product_group_name' => (string) $group->name,
            'effective_product_group_id' => (int) $group->id,
            'effective_product_group_level' => 3,
            ...ProductGroupHierarchyFields::forGroupNode($firstGroupName, $secondGroupName, (string) $group->name, 3),
            'service_type_code' => $productType,
            'name' => (string) $group->name,
            'slogan' => (string) ($group->description ?? ''),
            'slug' => (string) ($group->slug ?? ''),
            'product_count' => (int) ($group->product_count ?? 0),
        ];
    }

    private function transformSiteProductCard(Product $product, array $instanceSpec = []): array
    {
        $hierarchyFields = ProductGroupHierarchyFields::fromProduct($product);
        $productType = (string) ($hierarchyFields['service_type_code'] ?? $product->product_type);
        $pricing = (array) ($product->pricing ?? []);
        $primaryCycle = '';
        $primaryPrice = '0.00';
        $displayNamePayload = $this->resolveProductDisplayNameResolver()->resolveForProduct($product, [
            'instance_spec_text' => (string) ($instanceSpec['instance_spec_text'] ?? ''),
        ]);
        $displayName = trim((string) ($displayNamePayload['product_display_name'] ?? ''));
        $combinedDisplayName = trim((string) ($displayNamePayload['combined_display_name'] ?? ''));
        $cpuMemoryDisplay = trim((string) ($displayNamePayload['cpu_memory_display'] ?? ''));
        $instanceSpecText = trim((string) ($displayNamePayload['instance_spec_text'] ?? ''));
        $cpuDisplay = trim((string) ($displayNamePayload['cpu_display'] ?? ''));
        $memoryDisplay = trim((string) ($displayNamePayload['memory_display'] ?? ''));

        foreach ($pricing as $cycle => $amount) {
            if ((float) $amount > 0) {
                $primaryCycle = (string) $cycle;
                $primaryPrice = number_format((float) $amount, 2, '.', '');
                break;
            }
        }

        return [
            'id' => (int) $product->id,
            'name' => (string) $product->name,
            'display_name' => $displayName !== '' ? $displayName : ('未配置规格 #'.(int) $product->id),
            'product_display_name' => $displayName !== '' ? $displayName : ('未配置规格 #'.(int) $product->id),
            'combined_display_name' => $combinedDisplayName !== '' ? $combinedDisplayName : ($displayName !== '' ? $displayName : ('未配置规格 #'.(int) $product->id)),
            'cpu_memory_display' => $cpuMemoryDisplay,
            'instance_spec_id' => (string) ($instanceSpec['instance_spec_id'] ?? ''),
            'instance_spec_value' => (string) ($instanceSpec['instance_spec_value'] ?? ''),
            'instance_spec_text' => $instanceSpecText,
            'instance_spec_alias' => (string) ($instanceSpec['instance_spec_alias'] ?? ''),
            'cpu_display' => $cpuDisplay,
            'memory_display' => $memoryDisplay,
            ...$this->resolveCpuModelPayload($product),
            'product_type' => $productType,
            'type' => $productType,
            'type_label' => ProductType::businessLabelOf($productType),
            ...$hierarchyFields,
            'pricing' => $pricing,
            'pricing_entries' => $this->buildPricingEntries($pricing, number_format((float) ($product->setup_fee ?? 0), 2, '.', '')),
            'primary_cycle' => $primaryCycle,
            'primary_price' => $primaryPrice,
            'setup_fee' => number_format((float) ($product->setup_fee ?? 0), 2, '.', ''),
            'stock' => $this->resolveDisplayStock($product),
            'auto_setup' => (int) ($product->auto_setup ?? 0),
        ];
    }

    private function resolveProductDisplayNameResolver(): ProductDisplayNameResolver
    {
        if ($this->productDisplayNameResolver instanceof ProductDisplayNameResolver) {
            return $this->productDisplayNameResolver;
        }

        // 必须与容器单例一致：预载写在别的实例上等于没预载，逐行解析仍会各发一次源商品查询。
        return app(ProductDisplayNameResolver::class);
    }

    private function normalizeSiteGroupIds(array $groupIds): array
    {
        return collect($groupIds)
            ->map(fn ($id) => (int) $id)
            ->filter(fn (int $id) => $id > 0)
            ->unique()
            ->values()
            ->all();
    }

    private function resolveVisibleSecondProductGroup(int $groupId): ?SecondProductGroup
    {
        return SiteProductGroupQuery::resolveVisibleSecondGroup($groupId);
    }

    /**
     * @param  array<int, int>  $groupIds
     * @return array{second: array<int, int>, third: array<int, int>}
     */
    private function resolveVisibleProductGroupIds(array $groupIds): array
    {
        return SiteProductGroupQuery::resolveVisibleGroupIds($groupIds);
    }

    private function buildPricingEntries(array $pricing, string $setupFee): array
    {
        return collect($pricing)
            ->map(function ($amount, $cycle) use ($setupFee) {
                $normalizedAmount = Money::format((float) $amount);

                return [
                    'cycle' => (string) $cycle,
                    'label' => match ((string) $cycle) {
                        'monthly' => '月付',
                        'quarterly' => '季付',
                        'semiannually' => '半年付',
                        'annually' => '年付',
                        'biennially' => '两年付',
                        'triennially' => '三年付',
                        'one_time', 'onetime' => '一次性',
                        default => (string) $cycle,
                    },
                    'amount' => $normalizedAmount,
                    'setup_fee' => $setupFee,
                    'total_amount' => Money::format((float) $normalizedAmount + (float) $setupFee),
                ];
            })
            ->values()
            ->all();
    }

    /**
     * @return array{cpu_model_name: string, cpu_base_frequency: string, cpu_turbo_frequency: string}
     */
    public function cpuModelPayloadForProduct(Product $product): array
    {
        return $this->resolveCpuModelPayload($product);
    }

    /**
     * 给站点商品分页的每一行挂上 CPU 型号展示字段。
     * 站点全量列表与分组列表共用同一口径，避免两处各自实现后字段漂移。
     */
    public function attachCpuModelPayloads(LengthAwarePaginatorContract $paginator): LengthAwarePaginatorContract
    {
        foreach ($paginator->items() as $item) {
            if (! $item instanceof Product) {
                continue;
            }

            foreach ($this->cpuModelPayloadForProduct($item) as $key => $value) {
                $item->setAttribute($key, $value);
            }
        }

        return $paginator;
    }

    /**
     * @return array{cpu_model_name: string, cpu_base_frequency: string, cpu_turbo_frequency: string}
     */
    private function resolveCpuModelPayload(Product $product): array
    {
        $productId = (int) $product->id;
        if ($productId <= 0) {
            return [
                'cpu_model_name' => '',
                'cpu_base_frequency' => '',
                'cpu_turbo_frequency' => '',
            ];
        }

        $lookupIds = array_values(array_unique(array_filter([
            $productId,
            $this->resolveSplitSourceProductId($product),
        ], static fn (int $id): bool => $id > 0)));

        $cpuModelPayloads = $this->cpuModelPayloadByProductId();
        foreach ($lookupIds as $lookupId) {
            if (isset($cpuModelPayloads[$lookupId])) {
                return $cpuModelPayloads[$lookupId];
            }
        }

        return [
            'cpu_model_name' => '',
            'cpu_base_frequency' => '',
            'cpu_turbo_frequency' => '',
        ];
    }

    private function resolveSplitSourceProductId(Product $product): int
    {
        $split = (array) (($product->purchase_requires ?? [])['upstream_split'] ?? []);
        $sourceProductId = (int) ($split['source_product_id'] ?? 0);

        return $sourceProductId !== (int) $product->id ? $sourceProductId : 0;
    }

    /**
     * @return array<int, array{cpu_model_name: string, cpu_base_frequency: string, cpu_turbo_frequency: string}>
     */
    private function cpuModelPayloadByProductId(): array
    {
        if ($this->cpuModelPayloadByProductId !== null) {
            return $this->cpuModelPayloadByProductId;
        }

        $payloads = [];
        foreach ($this->cpuModelCatalogService->getCatalog() as $group) {
            $models = is_array($group['models'] ?? null) ? $group['models'] : [];

            foreach ($models as $model) {
                if (! is_array($model)) {
                    continue;
                }

                $payload = [
                    'cpu_model_name' => trim((string) ($model['name'] ?? '')),
                    'cpu_base_frequency' => trim((string) ($model['base_frequency'] ?? '')),
                    'cpu_turbo_frequency' => trim((string) ($model['turbo_frequency'] ?? '')),
                ];
                $bindings = is_array($model['bindings'] ?? null) ? $model['bindings'] : [];

                foreach ($bindings as $binding) {
                    if (! is_array($binding)) {
                        continue;
                    }

                    $productId = (int) ($binding['product_id'] ?? 0);
                    if ($productId <= 0 || isset($payloads[$productId])) {
                        continue;
                    }

                    $payloads[$productId] = $payload;
                }
            }
        }

        return $this->cpuModelPayloadByProductId = $payloads;
    }

    private function rememberSitePayload(string $cacheSuffix, int $ttlSeconds, callable $resolver): array
    {
        return Cache::remember(
            $this->siteCacheKey($cacheSuffix),
            now()->addSeconds($ttlSeconds),
            $resolver
        );
    }
}
