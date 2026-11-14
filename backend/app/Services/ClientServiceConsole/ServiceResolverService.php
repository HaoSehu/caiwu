<?php

declare(strict_types=1);

namespace App\Services\ClientServiceConsole;

use App\Constants\ProductType;
use App\Models\FirstProductGroup;
use App\Models\Service;
use App\Services\ProductCatalog\ProductTypeResolver;

/**
 * 服务属性解析共享服务（无外部依赖）
 * 负责：resolveServiceRootGroup、resolveGroupedOverviewTypeValue、resolveConsoleMode
 * 被 ServiceOverviewService 和 ServiceTransformService 共同依赖，以打破循环依赖。
 */
class ServiceResolverService
{
    private const CONSOLE_MODE_DEFAULT = 'default';

    private const CONSOLE_MODE_NAT = 'nat';

    public function resolveServiceRootGroup(Service $service): ?FirstProductGroup
    {
        $service->loadMissing('product.productGroup.secondProductGroup.firstProductGroup');

        return $service->product?->productGroup?->secondProductGroup?->firstProductGroup;
    }

    public function resolveGroupedOverviewTypeValue(Service $service): string
    {
        $service->loadMissing('product.productGroup.secondProductGroup.firstProductGroup');

        // ?? 对属性链本身是 null 安全的（isset 语义），无需 ?->；
        // 保留 ?? 兜底商品行缺失（软删除/孤儿 FK）时的空串。
        $productType = trim((string) ($service->product->product_type ?? ''));
        if ($productType !== '') {
            return ProductType::normalizeBusinessValue($productType);
        }

        $serviceTypeCode = trim((string) ($service->product->service_type_code ?? ''));
        if ($serviceTypeCode !== '') {
            return ProductType::normalizeBusinessValue($serviceTypeCode);
        }

        $firstGroup = $service->product?->productGroup?->secondProductGroup?->firstProductGroup;
        if ($firstGroup instanceof FirstProductGroup) {
            return ProductType::businessValueForFirstGroup($firstGroup);
        }

        return ProductType::OTHER;
    }

    public function resolveConsoleMode(Service $service): string
    {
        // 破坏性重构：不再读二值 console_template。模板 key 由 ProductTypeResolver 解析，
        // ConsoleActionPolicy 负责 fail-closed；这里保留 nat 语义供既有前端分支使用。
        $product = $service->product;

        if ($product === null) {
            return self::CONSOLE_MODE_DEFAULT;
        }

        $key = app(ProductTypeResolver::class)->resolveConsoleTemplateKey($product);

        return $key === 'port_mapping' ? self::CONSOLE_MODE_NAT : self::CONSOLE_MODE_DEFAULT;
    }
}
