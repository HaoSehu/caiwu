<?php

namespace App\Services\Site;

use App\Constants\ProductType;
use App\Exceptions\BusinessException;
use App\Models\Product;
use App\Models\User;
use App\Services\Finance\CheckoutSecurityService;
use App\Services\Finance\CheckoutService;
use App\Services\Finance\CouponService;
use App\Services\Pricing\MemberGroupDiscountService;
use App\Services\ProductCatalog\AttributeSchemaValidator;
use App\Services\ProductCatalog\ProductTypeResolver;
use App\Services\ProductCatalog\ReleaseResolver;
use Illuminate\Database\Eloquent\Builder;

class SiteProductQuoteService
{
    public function __construct(
        private CheckoutService $checkoutService,
        private CheckoutSecurityService $checkoutSecurityService,
        private CouponService $couponService,
        private MemberGroupDiscountService $memberGroupDiscountService,
    ) {}

    public function resolveQuotePayload(int $productId, array $validated, array $requestContext = []): ?array
    {
        $product = $this->findSaleProductForQuote($productId);

        if (! $product) {
            return null;
        }

        return $this->quote($product, $validated, $requestContext);
    }

    public function quote(Product $product, array $validated, array $requestContext = []): array
    {
        $billingCycle = (string) $validated['billing_cycle'];
        $typeResolver = app(ProductTypeResolver::class);
        $productType = $typeResolver->resolveForProduct($product);
        $isOneTime = $typeResolver->isOneTime($productType);

        // 数量口径统一：实例型商品一次只能买一个实例（与建单约束一致，报价即拒绝，
        // 不再「报价允许 1-10、建单强制 1」）；权益型/一次性商品允许 1-10。
        $requestedQuantity = (int) ($validated['quantity'] ?? 1);

        if (! $isOneTime && $requestedQuantity > 1) {
            throw new BusinessException('当前商品一次只能购买一个实例，请分次下单', 42202);
        }

        $quantity = $isOneTime ? max($requestedQuantity, 1) : 1;

        $releaseResolver = app(ReleaseResolver::class);
        $userId = (int) ($requestContext['user_id'] ?? 0);
        $user = $userId > 0 ? User::query()->find($userId) : null;
        $release = $releaseResolver->resolve($product, $user, (string) ($requestContext['release_salt'] ?? ''));

        $releaseId = (int) ($release['release_id'] ?? 0);
        $templateKey = (string) ($typeResolver->resolvePurchaseTemplateKey($product) ?? '');
        // 属性 Schema 版本取发布包冻结值；无发布包时为 0
        $schemaVersion = (int) $releaseResolver->manifestValue($release['release'], 'attribute_schema.version', 0);

        // 属性 Schema 校验：声明式必填/范围/枚举/依赖；无 Schema 时放行
        app(AttributeSchemaValidator::class)->validate(
            $productType,
            (array) ($validated['config'] ?? [])
        );

        $normalizedConfig = $this->checkoutService->normalizeConfig($product, (array) ($validated['config'] ?? []));
        $quote = $this->checkoutService->quote($product, $billingCycle, $normalizedConfig, $quantity);
        // 会员折扣层：目录价先按「等级 × 营销组」折算，优惠券以折后价为基数
        $catalogAmount = round((float) ($quote['total_amount'] ?? 0), 2);
        $memberDiscount = $userId > 0
            ? $this->memberGroupDiscountService->applyForProduct($userId, (int) $product->id, $catalogAmount)
            : null;
        $memberDiscountAmount = round((float) ($memberDiscount['discount_amount'] ?? 0), 2);
        $couponBaseAmount = max((float) ($memberDiscount['final_amount'] ?? $catalogAmount), 0.0);
        // P3-11 叠加开关：本单实际享受会员折扣减免且券声明互斥（is_discount=0）时，券不参与
        $memberDiscountApplied = $memberDiscountAmount > 0;
        $coupon = null;
        if ($userId > 0) {
            $selectedPayload = $this->couponService->previewOwnedCoupon(
                isset($validated['user_coupon_id']) ? (int) $validated['user_coupon_id'] : null,
                $userId,
                $product,
                $billingCycle,
                $couponBaseAmount,
                'new',
                $memberDiscountApplied
            );
            // 与 available_coupons 使用同一规范形状，资源层只做透传
            $coupon = is_array($selectedPayload)
                ? $this->couponService->clientCouponOption($selectedPayload)
                : null;
        }
        $availableCoupons = $userId > 0
            ? $this->couponService->availableCouponsForCheckout(
                $userId,
                $product,
                $billingCycle,
                $couponBaseAmount,
                'new',
                $memberDiscountApplied
            )
            : [];

        $discountAmount = (float) ($coupon['discount_amount'] ?? 0);
        $quote['subtotal_amount'] = number_format($catalogAmount, 2, '.', '');
        $quote['member_level_id'] = $memberDiscount['level_id'] ?? null;
        $quote['member_level_name'] = $memberDiscount['level_name'] ?? null;
        $quote['member_discount_amount'] = number_format($memberDiscountAmount, 2, '.', '');
        $quote['discount_amount'] = number_format($discountAmount, 2, '.', '');
        $quote['total_amount'] = number_format(max($catalogAmount - $memberDiscountAmount - $discountAmount, 0), 2, '.', '');
        $quote['coupon'] = $coupon;
        $quote['user_coupon_id'] = (int) ($coupon['id'] ?? 0);
        $quote['available_coupons'] = $availableCoupons;

        $securityPayload = $this->checkoutSecurityService->issueQuoteToken(
            (int) $product->id,
            $billingCycle,
            $normalizedConfig,
            $quote,
            [
                'request_id' => (string) ($requestContext['request_id'] ?? ''),
                'ip_address' => (string) ($requestContext['ip_address'] ?? ''),
                'user_id' => $userId,
                // 报价令牌绑定发布版本与模板：下单按令牌复现，不重新取当前商品
                'release_id' => $releaseId,
                'template_key' => $templateKey,
                'schema_version' => $schemaVersion,
            ]
        );

        return array_merge($quote, $securityPayload);
    }

    private function saleProductQuery(): Builder
    {
        $visibleProductTypes = ProductType::visibleValues();

        if ($visibleProductTypes === []) {
            return Product::query()->whereRaw('1 = 0');
        }

        return Product::query()
            ->onSale()
            ->whereNotNull('product_group_id')
            ->withVisibleProductGroupPath($visibleProductTypes);
    }

    private function findSaleProductForQuote(int $productId): ?Product
    {
        return $this->saleProductQuery()
            ->select([
                'id',
                'product_group_id',
                'service_type_code',
                'product_type',
                'pricing',
                'setup_fee',
                'config_options',
                'purchase_requires',
                // 发布版本指针：ReleaseResolver::resolve() 读这一列决定报价绑定哪一版。
                // 漏选它会让 release_id 恒为 0，报价令牌记录的版本随之丢失，
                // 下单时只能回落到「当前商品」，灰度窗口内的价格/配置就不再可复现。
                'active_release_id',
                // 模板覆盖：resolvePurchaseTemplateKey() 读它（null 时回落类型默认）
                'console_template',
                'purchase_template_key',
            ])
            ->whereKey($productId)
            ->first();
    }
}
