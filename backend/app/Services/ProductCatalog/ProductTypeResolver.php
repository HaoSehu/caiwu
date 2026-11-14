<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog;

use App\Constants\ProductType;
use App\Models\FirstProductGroup;
use App\Models\Product;
use App\Models\ProductTypeRecord;
use App\Models\Service;
use App\Services\ClientServiceConsole\ServiceResolverService;
use Illuminate\Support\Facades\Cache;

/**
 * 产品类型唯一解析入口。
 *
 * 破坏性重构后的规则：
 * - 数据库列 products.product_type 是权威值（已于 2026-11-14 按一级分组回填）；
 * - 只有当列缺失或非法时，才回落到一级分组 product_type；
 * - 不再允许 accessor 用一级分组覆盖已存储的值——那会让「同一类型多个一级目录」
 *   这类合法配置产生静默漂移。
 *
 * 解析结果缓存 300 秒，按 products.updated_at 失效。
 */
class ProductTypeResolver
{
    private const CACHE_TTL_SECONDS = 300;

    /** @var array<string, ProductTypeRecord|null> */
    private array $records = [];

    public function resolveForProduct(Product $product): string
    {
        $columnValue = trim((string) ($product->getRawOriginal('product_type') ?? ''));

        if ($this->isKnown($columnValue)) {
            return $this->normalize($columnValue);
        }

        [$firstGroup] = $product->resolvedProductGroupHierarchy();

        if ($firstGroup instanceof FirstProductGroup) {
            $groupValue = trim((string) ($firstGroup->product_type ?? ''));

            if ($this->isKnown($groupValue)) {
                return $this->normalize($groupValue);
            }
        }

        $serviceTypeCode = trim((string) ($product->getRawOriginal('service_type_code') ?? ''));

        return $this->isKnown($serviceTypeCode) ? $this->normalize($serviceTypeCode) : ProductType::OTHER;
    }

    public function record(string $code): ?ProductTypeRecord
    {
        $code = $this->normalize($code);

        if (array_key_exists($code, $this->records)) {
            return $this->records[$code];
        }

        return $this->records[$code] = Cache::remember(
            'catalog:type_record:'.$code,
            self::CACHE_TTL_SECONDS,
            static fn () => ProductTypeRecord::query()
                ->where('code', $code)
                ->where('is_enabled', true)
                ->first()
        );
    }

    public function purchaseTemplateKey(string $code): ?string
    {
        return $this->blankToNull($this->record($code)?->purchase_template_key);
    }

    public function consoleTemplateKey(string $code): ?string
    {
        return $this->blankToNull($this->record($code)?->console_template_key);
    }

    /**
     * 购买页模板 key：商品显式覆盖 > 类型默认 > null（不可在线购买）。
     */
    public function resolvePurchaseTemplateKey(Product $product): ?string
    {
        $explicit = $this->blankToNull($product->getAttribute('purchase_template_key'));

        return $explicit ?? $this->purchaseTemplateKey($this->resolveForProduct($product));
    }

    /**
     * 控制台模板 key：商品显式覆盖 > 类型默认 > null（无控制台）。
     *
     * 注意：这里不再回落 compute。未知模板必须由调用方明确拒绝（fail-closed），
     * 否则会把电源/重装/VNC 暴露给不支持这些动作的品类。
     */
    public function resolveConsoleTemplateKey(Product $product): ?string
    {
        $explicit = $this->blankToNull($product->getAttribute('console_template'));

        return $explicit ?? $this->consoleTemplateKey($this->resolveForProduct($product));
    }

    public function billingMode(string $code): string
    {
        $record = $this->record($code);

        return $record === null ? ProductTypeRecord::BILLING_RECURRING : (string) $record->billing_mode;
    }

    public function fulfillmentMode(string $code): string
    {
        $record = $this->record($code);

        return $record === null ? ProductTypeRecord::FULFILLMENT_PROVISIONING : (string) $record->fulfillment_mode;
    }

    public function isOneTime(string $code): bool
    {
        return $this->billingMode($code) === ProductTypeRecord::BILLING_ONE_TIME;
    }

    public function grantsEntitlement(string $code): bool
    {
        return $this->fulfillmentMode($code) === ProductTypeRecord::FULFILLMENT_ENTITLEMENT;
    }

    /**
     * @return list<string>
     */
    public function capabilities(string $code): array
    {
        return $this->record($code)?->capabilities() ?? [];
    }

    public function hasCapability(string $code, string $capability): bool
    {
        return in_array($capability, $this->capabilities($code), true);
    }

    /**
     * 解析服务所属商品类型；服务无商品（孤儿）时回落 other。
     */
    public function resolveForService(Service $service): string
    {
        $product = $service->product;

        if ($product instanceof Product) {
            return $this->resolveForProduct($product);
        }

        return app(ServiceResolverService::class)->resolveGroupedOverviewTypeValue($service);
    }

    public function isKnown(string $code): bool
    {
        if ($code === '') {
            return false;
        }

        return $this->record($code) !== null;
    }

    public function normalize(string $code): string
    {
        return ProductType::normalizeBusinessValue($code);
    }

    public function flush(string $code = ''): void
    {
        if ($code === '') {
            $this->records = [];
            Cache::flush();

            return;
        }

        $code = $this->normalize($code);
        unset($this->records[$code]);
        Cache::forget('catalog:type_record:'.$code);
    }

    private function blankToNull(mixed $value): ?string
    {
        $normalized = trim((string) ($value ?? ''));

        return $normalized === '' ? null : $normalized;
    }
}
