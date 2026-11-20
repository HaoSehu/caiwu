<?php

declare(strict_types=1);

namespace App\Services\Finance;

use App\Constants\InvoiceStatus;
use App\Constants\InvoiceType;
use App\Constants\OrderStatus;
use App\Constants\OrderType;
use App\Constants\PaymentStatus;
use App\Constants\ProductType;
use App\Exceptions\BusinessException;
use App\Jobs\SendTemplateEmailJob;
use App\Models\Invoice;
use App\Models\Order;
use App\Models\Payment;
use App\Models\Product;
use App\Models\ProductTypeRecord;
use App\Models\ProductUpstreamBinding;
use App\Models\User;
use App\Services\Finance\Core\FinanceIdempotencyService;
use App\Services\Order\Concerns\HandlesOrderCalculation;
use App\Services\Pricing\MemberGroupDiscountService;
use App\Services\ProductCatalog\ProductCatalogService;
use App\Services\ProductCatalog\ProductDisplayNameResolver;
use App\Services\ProductCatalog\ProductFullPathResolver;
use App\Services\ProductCatalog\ProductTypeResolver;
use App\Services\Provisioning\ProvisionPlanBuilder;
use App\Services\System\NotificationService;
use App\Services\System\OperationLogService;
use App\Services\User\AccountPolicyService;
use App\Support\BillingCycleLabels;
use App\Support\CacheKey;
use App\Support\Logging\SafeLog;
use App\Support\OrderInvoiceNoGenerator;
use Carbon\Carbon;
use Illuminate\Contracts\Cache\LockTimeoutException;
use Illuminate\Support\Facades\Cache;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Log;

/**
 * 账单购买结算服务（Invoice-first Checkout）
 * 直接创建 Invoice，Order 仅作为内部开通投影，不对用户展示为交易主模型。
 */
class CheckoutService
{
    use HandlesOrderCalculation;

    // RANGE_TYPES / OS_TYPES / BILLING_CYCLE_MONTHS / TYPE_FIELD_MAP 已移入 HandlesOrderCalculation Trait

    public function __construct(
        private InvoiceService $invoiceService,
        private MixPaymentService $mixPaymentService,
        private ProductCatalogService $productCatalogService,
        private CheckoutSecurityService $checkoutSecurityService,
        private CouponService $couponService,
        private OperationLogService $operationLogService,
        private AdminOrderNotificationService $adminOrderNotificationService,
        private PaymentCallbackProjector $callbackProjector,
        private TradeLifecycleService $tradeLifecycleService,
        private FinanceIdempotencyService $idempotency,
        private AccountPolicyService $accountPolicy,
        private ?ProductDisplayNameResolver $productDisplayNameResolver = null,
        private ?MemberGroupDiscountService $memberGroupDiscountService = null,
    ) {}

    /**
     * 结算下单时重算会员折扣层；服务不可用时保持原价行为。
     *
     * @return array{discount_amount: string, final_amount: string, level_id: int, level_name: ?string, snapshot: array<string, mixed>}|null
     */
    private function memberDiscountFor(int $userId, Product $product, float $catalogAmount): ?array
    {
        if ($catalogAmount <= 0) {
            return null;
        }

        return $this->resolveMemberGroupDiscountService()->applyForProduct($userId, (int) $product->id, $catalogAmount);
    }

    private function resolveMemberGroupDiscountService(): MemberGroupDiscountService
    {
        return $this->memberGroupDiscountService ??= new MemberGroupDiscountService;
    }

    /**
     * 创建新购账单。
     *
     * 幂等事实落库（finance_operations），Redis 幂等键只作为快路径：
     * 原实现只有 900s/180s 的缓存键，Redis 重启、键过期或 check-then-set 竞态
     * 都会重复建单，且没有任何数据库约束兜底。
     *
     * 注意：幂等外壳必须在业务事务之外（FinanceIdempotencyService 的契约），
     * 本方法内部自己开事务，因此这里不能包在 DB::transaction 里调用。
     */
    public function create(int $userId, array $data, array $context = []): Invoice
    {
        $idempotencyKey = trim((string) ($context['idempotency_key'] ?? ''));
        $quoteToken = trim((string) ($data['quote_token'] ?? ''));

        // 键缺失时保持原有「抛错」行为，由内部执行体做具体校验与报错
        if ($idempotencyKey === '' || $quoteToken === '') {
            return $this->createInvoiceTransaction($userId, $data, $context);
        }

        $result = $this->idempotency->execute(
            'checkout',
            'user',
            $userId,
            'checkout:'.$userId.':'.$idempotencyKey,
            [
                'product_id' => (int) ($data['product_id'] ?? 0),
                'billing_cycle' => trim((string) ($data['billing_cycle'] ?? '')),
                'config' => (array) ($data['config'] ?? []),
                'user_coupon_id' => (int) ($data['user_coupon_id'] ?? 0),
                'quote_token_hash' => hash('sha256', $quoteToken),
            ],
            fn (): array => ['invoice_id' => (int) $this->createInvoiceTransaction($userId, $data, $context)->id],
            ['resource_type' => 'invoice'],
        );

        $invoiceId = (int) ($result->payload['invoice_id'] ?? 0);
        $invoice = $invoiceId > 0 ? $this->freshCheckoutInvoice($invoiceId) : null;

        if (! $invoice instanceof Invoice) {
            throw new BusinessException('幂等命中但账单已不存在或已取消，请重新下单');
        }

        return $invoice;
    }

    /**
     * 下单事务体（原 create 实现）。
     */
    private function createInvoiceTransaction(int $userId, array $data, array $context = []): Invoice
    {
        $productId = (int) ($data['product_id'] ?? 0);
        $billingCycle = trim((string) ($data['billing_cycle'] ?? ''));
        $quantity = max((int) ($data['quantity'] ?? 1), 1);
        $rawConfig = (array) ($data['config'] ?? []);
        $quoteToken = trim((string) ($data['quote_token'] ?? ''));
        $userCouponId = (int) ($data['user_coupon_id'] ?? 0);
        $idempotencyKey = trim((string) ($context['idempotency_key'] ?? ''));
        $startedAt = microtime(true);

        throw_if($productId <= 0, new BusinessException('商品信息错误'));
        throw_if($billingCycle === '', new BusinessException('计费周期不能为空'));

        // 数量口径统一：实例型商品一次只能买一个实例；权益型/一次性商品按商品类型允许批量。
        // 判定走 ProductTypeResolver，与报价侧同一真源，避免「报价 1-10、建单强制 1」。
        $checkoutProduct = Product::query()->find($productId);
        $checkoutType = $checkoutProduct instanceof Product
            ? app(ProductTypeResolver::class)->resolveForProduct($checkoutProduct)
            : ProductType::OTHER;
        $checkoutOneTime = app(ProductTypeResolver::class)->isOneTime($checkoutType);

        throw_if(
            ! $checkoutOneTime && $quantity !== 1,
            new BusinessException('当前暂不支持一次购买多个服务实例，请分次下单')
        );
        throw_if(
            $checkoutOneTime && $quantity > 10,
            new BusinessException('单次最多购买 10 份')
        );
        throw_if($quoteToken === '', new BusinessException('报价凭证已失效，请刷新配置后重试'));
        throw_if($idempotencyKey === '', new BusinessException('请求缺少幂等标识，请刷新页面后重试'));

        $lockKey = CacheKey::lock('lock:invoice:create', $userId.':'.sha1($idempotencyKey));

        try {
            $invoice = Cache::lock($lockKey, 20)->block(5, function () use (
                $userId,
                $productId,
                $billingCycle,
                $quantity,
                $rawConfig,
                $quoteToken,
                $userCouponId,
                $idempotencyKey,
                $context
            ) {
                $idempotentInvoiceId = $this->checkoutSecurityService->resolveIdempotentInvoiceId($userId, $idempotencyKey);
                if ($idempotentInvoiceId) {
                    $existing = $this->freshCheckoutInvoice($idempotentInvoiceId);
                    if ($existing) {
                        return $existing;
                    }
                }

                return DB::transaction(function () use (
                    $userId,
                    $productId,
                    $billingCycle,
                    $quantity,
                    $rawConfig,
                    $quoteToken,
                    $userCouponId,
                    $idempotencyKey,
                    $context
                ) {
                    $product = Product::query()->lockForUpdate()->findOrFail($productId);
                    throw_if($product->status !== 1, new BusinessException('产品已下架'));
                    // 第一遍库存闸门：行锁内按 15 分钟同步快照库存减开放预留校验，不通过直接拦截；
                    // 下单与付款之间的上游库存竞态由履约侧第二遍闸门（assertUpstreamStockForProvision）兜底。
                    $this->productCatalogService->assertSnapshotStockAvailable($product, $quantity);
                    // 分组可见性复核：与前台报价（SiteProductQuoteService::saleProductQuery 的
                    // withVisibleProductGroupPath）同口径。隐藏分组内的商品即使 status=1，
                    // 持有效报价令牌（过期前签发或直接伪造）也不允许结账。
                    throw_if(
                        ! Product::query()
                            ->whereKey($product->getKey())
                            ->withVisibleProductGroupPath(ProductType::visibleValues())
                            ->exists(),
                        new BusinessException('商品所在分组已隐藏，暂不可购买')
                    );
                    $product->loadMissing('supplier');
                    $this->assertPurchaseRequires($product, $userId);

                    $normalizedConfig = $this->normalizeConfig($product, $rawConfig);
                    $fingerprint = $this->checkoutSecurityService->buildCheckoutFingerprint(
                        $product->id, $billingCycle, $quantity, $normalizedConfig, $userCouponId
                    );

                    $recentInvoiceId = $this->checkoutSecurityService->resolveFingerprintInvoiceId($userId, $fingerprint);
                    if ($recentInvoiceId) {
                        $recent = $this->freshCheckoutInvoice($recentInvoiceId);
                        if ($recent) {
                            $this->checkoutSecurityService->rememberCreatedInvoice($userId, $idempotencyKey, $fingerprint, (int) $recent->id);

                            return $recent;
                        }
                    }

                    $quote = $this->quote($product, $billingCycle, $normalizedConfig, $quantity);
                    $amount = (float) ($quote['total_amount'] ?? 0);

                    $configPricingSnapshot = $this->buildConfigPricingSnapshot($product, $billingCycle, $normalizedConfig, $quantity);
                    $displayNamePayload = $this->resolveProductDisplayNameResolver()->resolveForProduct($product, $normalizedConfig);
                    $productDisplayName = $this->resolveCheckoutProductDisplayName($displayNamePayload);
                    $invoiceConfigSnapshot = $this->withProductDisplaySnapshot($product, $normalizedConfig, $productDisplayName);
                    // 0 元商品允许成单：账单照常创建、订单照常投影，收口走余额支付（见 BalanceInvoicePaymentService）。
                    // 周期未配置交给 quote() 的 hasBillingCyclePrice 守卫拦截，此处不再按金额判非法。

                    // 会员折扣层：目录价按「等级 × 营销组」先折算，优惠券以折后价为基数
                    $memberDiscount = $this->memberDiscountFor((int) $userId, $product, $amount);
                    $memberDiscountAmount = (float) ($memberDiscount['discount_amount'] ?? 0);
                    $couponBaseAmount = max((float) ($memberDiscount['final_amount'] ?? $amount), 0);

                    $couponPayload = $this->couponService->reserveOwnedCouponForInvoice(
                        $userCouponId, $userId, $product, $billingCycle, $couponBaseAmount, InvoiceType::NEW_PURCHASE,
                        $memberDiscountAmount > 0
                    );
                    $discountAmount = (float) ($couponPayload['discount_amount'] ?? 0);
                    $payableAmount = max($couponBaseAmount - $discountAmount, 0);

                    $tokenPayload = $this->checkoutSecurityService->assertQuoteToken(
                        $quoteToken, $product->id, $billingCycle, $quantity, $normalizedConfig,
                        $this->formatAmount($amount), $this->formatAmount($payableAmount),
                        $couponPayload['user_coupon_id'] ?? $userCouponId,
                        $memberDiscount === null ? null : $this->formatAmount($memberDiscountAmount),
                        (int) $userId
                    );

                    // 发布版本以令牌冻结值为准；令牌缺失（旧报价）时取商品当前活动指针。
                    $tokenReleaseId = (int) ($tokenPayload['release_id'] ?? 0);
                    $orderReleaseId = $tokenReleaseId > 0
                        ? $tokenReleaseId
                        : (int) ($product->active_release_id ?? 0);

                    $invoice = Invoice::query()->create([
                        'invoice_no' => Invoice::generateInvoiceNo(),
                        'user_id' => $userId,
                        'product_id' => $product->id,
                        'product_spec_snapshot' => $productDisplayName,
                        'product_type_snapshot' => (string) $product->product_type,
                        'coupon_id' => $couponPayload['id'] ?? null,
                        'user_coupon_id' => $couponPayload['user_coupon_id'] ?? null,
                        'coupon_code' => $couponPayload['code'] ?? null,
                        'type' => InvoiceType::NEW_PURCHASE,
                        'amount' => $payableAmount,
                        'discount' => $discountAmount,
                        'member_discount_amount' => $memberDiscountAmount,
                        'member_discount_snapshot' => $memberDiscount['snapshot'] ?? null,
                        'billing_cycle' => $billingCycle,
                        'quantity' => $quantity,
                        'config_snapshot' => $invoiceConfigSnapshot,
                        'config_pricing_snapshot' => $configPricingSnapshot,
                        'coupon_snapshot' => $couponPayload,
                        'status' => InvoiceStatus::UNPAID,
                        'due_date' => now()->addDays(7),
                        'trace_id' => (string) ($context['trace_id'] ?? ''),
                    ]);
                    $this->invoiceService->syncProjection($invoice);

                    // 创建 shadow Order 记录：不对用户展示，仅供上游开通链路使用。
                    // Invoice 是用户侧唯一业务凭证；Order 是内部基础设施。
                    $shadowOrder = $this->createShadowOrderForInvoice(
                        $invoice,
                        $userId,
                        $product,
                        $billingCycle,
                        $quantity,
                        $invoiceConfigSnapshot,
                        $configPricingSnapshot,
                        $productDisplayName,
                        $discountAmount,
                        $payableAmount,
                        $couponPayload,
                        (string) ($context['trace_id'] ?? '')
                    );

                    // 冻结履约计划：option_id → value 与上游标识从此固定，履约只读它。
                    $this->freezeProvisionPlan($shadowOrder, $product, $invoiceConfigSnapshot, $billingCycle, $orderReleaseId);
                    $this->checkoutSecurityService->rememberCreatedInvoice(
                        $userId, $idempotencyKey, $fingerprint, (int) $invoice->id
                    );

                    $this->operationLogService->write(
                        userId: $userId,
                        userType: 'client',
                        action: 'invoice.create',
                        module: 'invoice',
                        targetId: (int) $invoice->id,
                        detail: [
                            'invoice_no' => (string) $invoice->invoice_no,
                            'product_id' => (int) $product->id,
                            'product_name' => $productDisplayName,
                            'product_full_path' => (string) ($invoiceConfigSnapshot['product_full_path'] ?? ''),
                            'billing_cycle' => $billingCycle,
                            'quantity' => $quantity,
                            'amount' => $this->formatAmount($amount),
                            'discount' => $this->formatAmount($discountAmount),
                            'member_discount' => $this->formatAmount((float) ($memberDiscount['discount_amount'] ?? 0)),
                            'coupon_code' => (string) ($couponPayload['code'] ?? ''),
                            'quote_token_hash' => substr(hash('sha256', $quoteToken), 0, 16),
                            'idempotency_key_hash' => substr(hash('sha256', $idempotencyKey), 0, 16),
                            'trace_id' => (string) ($context['trace_id'] ?? ''),
                        ],
                        ipAddress: (string) ($context['ip_address'] ?? ''),
                    );

                    return $invoice->load('product');
                });
            });

            if ($invoice instanceof Invoice && $invoice->wasRecentlyCreated) {
                // 客户新订单待支付通知（模板 100010）
                $this->notifyClientNewInvoicePending($invoice, $userId);
                // 管理员新订单通知（模板 100021；原 paid 通知对未支付账单为空转调用，已替换）
                $this->adminOrderNotificationService->notifyInvoiceCreatedAfterResponse($invoice);
            }

            $this->safeLog('info', '[购买链路] 下单耗时', [
                'result' => $invoice->wasRecentlyCreated ? 'created' : 'reused',
                'user_id' => $userId,
                'product_id' => $productId,
                'invoice_id' => (int) $invoice->id,
                'invoice_no' => (string) $invoice->invoice_no,
                'duration_ms' => $this->elapsedMilliseconds($startedAt),
            ]);

            return $invoice;
        } catch (LockTimeoutException) {
            throw new BusinessException('订单正在处理中，请勿重复提交');
        }
    }

    /**
     * 新订单待支付客户通知（模板 100010）：队列异步发送，失败不阻断下单。
     * 无邮箱（纯手机号账号）静默跳过。
     */
    private function notifyClientNewInvoicePending(Invoice $invoice, int $userId): void
    {
        try {
            $user = User::query()->find($userId);
            $email = trim((string) ($user?->email ?? ''));
            if ($email === '') {
                return;
            }

            SendTemplateEmailJob::dispatch($email, NotificationService::TEMPLATE_CLIENT_ORDER_PENDING, [
                'display_name' => trim((string) ($user?->display_name ?? '')) !== '' ? (string) $user->display_name : $email,
                'order_no' => (string) ($invoice->order?->order_no ?? ''),
                'invoice_no' => (string) ($invoice->invoice_no ?? ''),
                'product_name' => (string) ($invoice->display_product_name ?: $invoice->product?->name ?? ''),
                'billing_cycle_label' => BillingCycleLabels::label((string) ($invoice->billing_cycle ?? '')),
                'amount' => number_format((float) ($invoice->amount ?? 0), 2, '.', ''),
                'due_date' => Carbon::parse($invoice->due_date)->format('Y-m-d'),
                'order_create_time' => $invoice->created_at?->format('Y-m-d H:i:s') ?? now()->format('Y-m-d H:i:s'),
            ]);
        } catch (\Throwable $exception) {
            Log::warning('[购买链路] 新订单待支付通知派发失败', [
                'invoice_id' => (int) $invoice->id,
                'user_id' => $userId,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    /**
     * 取消账单（未支付的用户端取消）
     */
    public function cancel(Invoice $invoice, array $context = []): Invoice
    {
        $updatedInvoice = DB::transaction(function () use ($invoice, $context) {
            $lockedInvoice = Invoice::query()->lockForUpdate()->findOrFail($invoice->id);

            throw_if(
                ! in_array((int) $lockedInvoice->status, [InvoiceStatus::UNPAID], true),
                new BusinessException('当前账单状态不支持取消')
            );

            $pendingPayments = Payment::query()
                ->where('invoice_id', $lockedInvoice->id)
                ->where('status', PaymentStatus::PENDING)
                ->lockForUpdate()
                ->get();

            foreach ($pendingPayments as $pending) {
                if ($this->mixPaymentService->restoreReservedMixBalance($pending, [
                    'trace_id' => (string) ($context['trace_id'] ?? ''),
                    'closed_reason' => 'invoice_cancelled',
                ])) {
                    continue;
                }

                $callbackRaw = (array) ($pending->callback_raw ?? []);
                $callbackRaw['closed_reason'] = 'invoice_cancelled';
                $callbackRaw['closed_by'] = (string) ($context['actor_type'] ?? 'system');
                $callbackRaw['trace_id'] = (string) ($context['trace_id'] ?? '');

                $pending->forceFill([
                    'status' => PaymentStatus::CANCELLED,
                    'callback_raw' => $callbackRaw,
                ])->save();
                $this->callbackProjector->syncProjection($pending);
            }

            // 状态联动收敛到生命周期状态机：账单取消 + PENDING 订单级联 + 券释放。
            $this->tradeLifecycleService->cancelTrade($lockedInvoice, $context);

            return $lockedInvoice->fresh(['user:id,email,nickname', 'product', 'service']) ?? $lockedInvoice;
        });

        $actorType = trim((string) ($context['actor_type'] ?? 'system')) ?: 'system';
        $actorUserId = isset($context['actor_user_id']) ? (int) ($context['actor_user_id'] ?? 0) : 0;
        if ($actorType === 'client' && $actorUserId <= 0) {
            $actorUserId = (int) $updatedInvoice->user_id;
        }

        $this->operationLogService->write(
            userId: $actorUserId > 0 ? $actorUserId : null,
            userType: $actorType,
            action: 'invoice.cancel',
            module: 'invoice',
            targetId: (int) $updatedInvoice->id,
            detail: [
                'invoice_no' => (string) $updatedInvoice->invoice_no,
                'invoice_type' => (string) $updatedInvoice->type,
                'product_id' => (int) ($updatedInvoice->product_id ?? 0),
                'actor_name' => (string) ($context['actor_name'] ?? ''),
                'reason' => (string) ($context['reason'] ?? ''),
                'trace_id' => (string) ($context['trace_id'] ?? ''),
            ],
            ipAddress: ($context['ip_address'] ?? null) ? (string) $context['ip_address'] : null,
        );

        return $updatedInvoice;
    }

    public function cancelExpiredUnpaidInvoice(Invoice $invoice, array $context = []): Invoice
    {
        $freshInvoice = $invoice->fresh() ?? $invoice;

        if (! in_array((int) $freshInvoice->status, [InvoiceStatus::UNPAID], true)) {
            return $freshInvoice;
        }

        // 管理员挂账单按 due_date 计费，不参与支付会话窗口自动清理：
        // 与定时清理（InvoiceCleanupAutomationService）、订单侧（OrderService::isAdminManualOrder）同一口径。
        // 一旦被这里取消，cancel() 会级联取消待开通订单、释放预留库存，用户也失去账单支付入口。
        if ($this->checkoutSecurityService->isAdminManualInvoice($freshInvoice)) {
            return $freshInvoice;
        }

        // 0 元账单（全额优惠/免费商品）没有第三方支付入口，唯一收口方式是用户主动点余额支付；
        // 被支付窗口清理掉就只能重新下单（M-5）。这里直接豁免，等用户/履约侧收口。
        if ($freshInvoice->payableAmount() <= 0) {
            return $freshInvoice;
        }

        if (! $this->checkoutSecurityService->isPaymentSessionExpired($freshInvoice)) {
            return $freshInvoice;
        }

        try {
            return $this->cancel($freshInvoice, array_merge([
                'actor_type' => 'system',
                'actor_name' => 'payment-window-expired',
                'reason' => 'payment_window_expired',
            ], $context));
        } catch (BusinessException) {
            // 部分核销的账单（paid_amount>0）拒绝自动取消（M-54）：懒清理运行在客户端列表/详情的
            // GET 请求内，不能把守卫异常冒泡成 500，保留账单等待人工退款/红字冲抵处理。
            return $freshInvoice;
        }
    }

    public function cancelExpiredUnpaidInvoicesForUser(int $userId, array $context = []): int
    {
        // GET 端点携带写副作用（客户端账单列表/详情会调用本方法做懒清理）。
        // 高频刷新会把读取放大成高频写事务，这里按用户 60 秒节流：
        // 短期内没有任何过期账单可清时直接跳过，避免无意义的行锁与事务。
        // 真实过期账单本来就有 TTL 语义，晚 60 秒收口不影响业务。
        $throttleKey = 'checkout:expired-sweep:'.$userId;

        if (! Cache::add($throttleKey, 1, 60)) {
            return 0;
        }

        $threshold = now()->subSeconds(CheckoutSecurityService::paymentSessionTtlSeconds());
        $count = 0;

        // 候选集约束与定时清理同源（CheckoutSecurityService::applyExpiredInvoiceSweepScope）：
        // 账期内按 due_date 计费的续费账单不进候选集；due_date 已过的续费账单仍会被正常关闭；
        // 管理员挂账单留在候选集内，由 cancelExpiredUnpaidInvoice 的 admin_manual 豁免拒绝。
        $query = Invoice::query()
            ->where('user_id', $userId)
            ->where('status', InvoiceStatus::UNPAID)
            ->where('created_at', '<=', $threshold);

        $this->checkoutSecurityService->applyExpiredInvoiceSweepScope($query);

        // 与订单侧清理（OrderService::cancelExpiredPendingOrdersForUser）一致按主键分批，
        // 避免积压场景（调度停摆、支付窗口调整）一次性把全部过期账单装载进内存。
        $query->chunkById(100, function ($invoices) use (&$count, $context): void {
            foreach ($invoices as $invoice) {
                $updated = $this->cancelExpiredUnpaidInvoice($invoice, $context);
                if ((int) $updated->status === InvoiceStatus::CANCELLED) {
                    $count++;
                }
            }
        });

        return $count;
    }

    /**
     * 为账单创建影子 Order 记录：仅内部使用，不对用户展示。
     * 目的是让原本依赖 Order 的上游开通链路、优惠券统计、退款等逻辑继续工作。
     *
     * @param  array<string,mixed>  $couponPayload
     * @param  array<string,mixed>  $configSnapshot
     * @param  array<string,mixed>  $configPricingSnapshot
     */
    private function createShadowOrderForInvoice(
        Invoice $invoice,
        int $userId,
        Product $product,
        string $billingCycle,
        int $quantity,
        array $configSnapshot,
        array $configPricingSnapshot,
        string $productDisplayName,
        float $discountAmount,
        float $payableAmount,
        ?array $couponPayload,
        string $traceId,
    ): Order {
        $orderNo = OrderInvoiceNoGenerator::deriveOrderNoFromInvoiceNo((string) $invoice->invoice_no)
            ?? Order::generateOrderNo();

        $order = Order::query()->create([
            'order_no' => $orderNo,
            'projection_type' => Order::PROJECTION_TYPE_PROVISIONING,
            'user_id' => $userId,
            'product_id' => $product->id,
            'product_spec_snapshot' => $productDisplayName,
            'product_type_snapshot' => (string) $product->product_type,
            'type' => OrderType::NEW,
            'coupon_id' => $couponPayload['id'] ?? null,
            'user_coupon_id' => $couponPayload['user_coupon_id'] ?? null,
            'coupon_code' => $couponPayload['code'] ?? null,
            'amount' => $payableAmount,
            'discount' => $discountAmount,
            'member_discount_amount' => (float) ($invoice->member_discount_amount ?? 0),
            'member_discount_snapshot' => $invoice->member_discount_snapshot,
            'paid_amount' => 0,
            'billing_cycle' => $billingCycle,
            'quantity' => $quantity,
            'config_snapshot' => $configSnapshot,
            'config_pricing_snapshot' => $configPricingSnapshot,
            'coupon_snapshot' => $couponPayload,
            'status' => OrderStatus::PENDING,
            'trace_id' => $traceId,
        ]);

        // 双向绑定
        $invoice->forceFill(['order_id' => $order->id])->save();

        return $order;
    }

    /**
     * @param  array<string, mixed>  $displayNamePayload
     */
    private function resolveCheckoutProductDisplayName(array $displayNamePayload): string
    {
        foreach (['combined_display_name', 'product_spec_display', 'product_display_name'] as $key) {
            $value = trim((string) ($displayNamePayload[$key] ?? ''));
            if ($value !== '') {
                return $value;
            }
        }

        return '';
    }

    /**
     * 冻结履约计划：在订单侧保存 option_id → 上游值的映射。
     *
     * 一旦冻结，履约只读这份计划；运营后续删选项、改 option id 或回滚发布包
     * 都不会改变已付订单的开通参数。
     */
    private function freezeProvisionPlan(Order $order, Product $product, array $configSnapshot, string $billingCycle, int $releaseId = 0): void
    {
        // 只有实例型商品需要履约计划；权益型/人工交付不产生上游实例参数。
        $typeResolver = app(ProductTypeResolver::class);
        $productType = $typeResolver->resolveForProduct($product);
        $fulfillmentMode = $typeResolver->fulfillmentMode($productType);

        if ($fulfillmentMode !== ProductTypeRecord::FULFILLMENT_PROVISIONING) {
            return;
        }

        try {

            $hostname = trim((string) ($configSnapshot['hostname'] ?? ''));

            $upstreamBinding = ProductUpstreamBinding::query()
                ->where('product_id', $product->id)
                ->orderByDesc('status')
                ->orderByDesc('id')
                ->first();

            $plan = app(ProvisionPlanBuilder::class)->build(
                $product,
                array_merge($configSnapshot, [
                    '__upstream_product_id' => (string) ($upstreamBinding->upstream_product_id ?? ''),
                    '__supplier_binding_id' => (int) ($upstreamBinding->supplier_plugin_binding_id ?? 0),
                ]),
                $hostname,
                $releaseId > 0 ? $releaseId : (int) ($product->active_release_id ?? 0),
                $productType,
                fn (array $item): int => $this->provisionOptionId($item),
                fn (array $item, mixed $selected): ?int => $this->provisionSubId($item, $selected),
                fn (array $item): string => $this->parseField($item),
                self::RANGE_TYPES,
            );

            $plan['billing_cycle'] = $billingCycle;

            $order->forceFill(['provision_plan_json' => $plan])->save();
        } catch (\Throwable $exception) {
            // 计划生成失败不应阻断下单（历史数据/异常配置），但必须显式记录以便收敛。
            Log::error('[购买链路] 履约计划生成失败，订单将以无计划状态履约', [
                'order_id' => (int) $order->id,
                'product_id' => (int) $product->id,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function provisionOptionId(array $item): int
    {
        foreach ([
            $item['id'] ?? null,
            $item['config_id'] ?? null,
            $item['extra']['id'] ?? null,
            $item['extra']['config_id'] ?? null,
        ] as $candidate) {
            if (is_numeric($candidate) && (int) $candidate > 0) {
                return (int) $candidate;
            }
        }

        foreach ([(array) ($item['sub'] ?? []), (array) ($item['extra']['sub'] ?? [])] as $subList) {
            foreach ($subList as $sub) {
                $configId = $sub['config_id'] ?? $sub['configid'] ?? null;

                if (is_numeric($configId) && (int) $configId > 0) {
                    return (int) $configId;
                }
            }
        }

        return 0;
    }

    private function provisionSubId(array $item, mixed $selected): ?int
    {
        $selected = trim((string) $selected);

        if ($selected === '') {
            return null;
        }

        foreach ((array) ($item['sub'] ?? []) as $sub) {
            $subId = (int) ($sub['id'] ?? 0);
            $optionNameFirst = trim((string) ($sub['option_name_first'] ?? ''));
            $optionName = trim((string) ($sub['option_name'] ?? ''));

            if ($selected === (string) $subId || $selected === $optionNameFirst || $selected === $optionName) {
                return $subId > 0 ? $subId : null;
            }
        }

        return is_numeric($selected) ? (int) $selected : null;
    }

    private function assertPurchaseRequires(Product $product, int $userId): void
    {
        $requires = (array) ($product->purchase_requires ?? []);

        $user = User::find($userId);
        if (! $user) {
            return;
        }

        // 实名/手机/邮箱的强制要求由管理端账户策略开关控制，这里只统一断言；
        // 商品自身追加的手机号要求（purchase_requires.require_phone）独立于全局开关。
        $this->accountPolicy->assertSatisfied($user, 'checkout');

        if (! empty($requires['require_phone'])) {
            throw_if(
                empty(trim((string) ($user->phone ?? ''))),
                new BusinessException('该商品需要绑定手机号后才能购买，请先添加手机号', 40302)
            );
        }
    }

    /**
     * 幂等/指纹命中的账单必须仍是待支付才可复用。
     *
     * 只排除「已取消」会让用户第二次购买同一商品（同周期同配置，指纹一致）时
     * 直接拿回上一张已支付账单，前端随即提示「该账单已支付」，购买被卡死。
     * 幂等键命中的场景同理：同一键重复提交应返回原单，但原单已支付后
     * 仍需新建，才能支持重复购买。
     */
    private function freshCheckoutInvoice(int $invoiceId): ?Invoice
    {
        return Invoice::query()
            ->with(['product:id,product_type,service_type_code,product_group_id,config_options,purchase_requires', 'service'])
            ->where('status', InvoiceStatus::UNPAID)
            ->find($invoiceId);
    }

    private function elapsedMilliseconds(float $startedAt): int
    {
        return (int) round((microtime(true) - $startedAt) * 1000);
    }

    private function resolveProductDisplayNameResolver(): ProductDisplayNameResolver
    {
        return $this->productDisplayNameResolver ??= app(ProductDisplayNameResolver::class);
    }

    private function withProductDisplaySnapshot(Product $product, array $configSnapshot, string $productDisplayName): array
    {
        return array_merge(
            $configSnapshot,
            (new ProductFullPathResolver($this->resolveProductDisplayNameResolver()))
                ->snapshotForProduct($product, $productDisplayName, $configSnapshot)
        );
    }

    /**
     * 旁路日志：日志通道故障不得影响下单主流程（体量见 App\Support\Logging\SafeLog）。
     *
     * @param  array<string, mixed>  $context
     */
    private function safeLog(string $level, string $message, array $context = []): void
    {
        SafeLog::log($level, $message, $context);
    }
}
