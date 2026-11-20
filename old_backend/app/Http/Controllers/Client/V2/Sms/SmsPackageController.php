<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2\Sms;

use App\Constants\InvoiceStatus;
use App\Constants\InvoiceType;
use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\Sms\ListSmsPackagesRequest;
use App\Http\Requests\Client\V2\Sms\StoreSmsPackageOrderRequest;
use App\Http\Resources\Client\V2\Sms\SmsPackageCatalogResource;
use App\Http\Resources\Client\V2\Sms\SmsPackTransactionResource;
use App\Http\Resources\Client\V2\Sms\SmsResourcePackResource;
use App\Models\Invoice;
use App\Models\SmsPackageSku;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Services\Finance\InvoiceService;
use App\Services\Sms\SmsPackageService;
use App\Services\Sms\SmsQueryService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 用户端资源包管理（模块 5）：货架、余量、购包、流水。
 *
 * 购买**只创建账单**，不在这里扣款：支付走既有 /invoices/{id}/pay/*，
 * 支付成功后由 InvoicePaidOrchestrator 按 kind=sms_package 发放资源包。
 * 这样优惠券、会员折扣、混合支付、退款都自动复用，不需要短信模块再造收银台。
 */
class SmsPackageController extends Controller
{
    public function __construct(
        private readonly SmsPackageService $packages,
        private readonly SmsQueryService $query,
        private readonly InvoiceService $invoices,
    ) {}

    /**
     * 可购买货架。
     */
    public function catalog(): JsonResponse
    {
        $skus = SmsPackageSku::query()
            ->where('status', true)
            ->orderBy('sort_order')
            ->orderBy('id')
            ->get();

        return $this->success([
            'list' => $skus
                ->map(static fn (SmsPackageSku $sku): array => (new SmsPackageCatalogResource($sku))->resolve())
                ->values()
                ->all(),
        ]);
    }

    /**
     * 我的资源包 + 可用/过期余量汇总。
     */
    public function index(ListSmsPackagesRequest $request): JsonResponse
    {
        $user = $this->user($request);
        $paginator = $this->query->paginatePackages($user, $request->filters(), $request->perPage());

        return $this->paginate(
            $paginator,
            SmsResourcePackResource::class,
            ['summary' => $this->packages->summaryForUser((int) $user->id)],
        );
    }

    /**
     * 创建购包账单（未支付）。同一 SKU 的未付账单复用，不重复建。
     */
    public function storeOrder(StoreSmsPackageOrderRequest $request): JsonResponse
    {
        $user = $this->user($request);
        $payload = $request->payload();

        $sku = SmsPackageSku::query()
            ->where('status', true)
            ->find((int) $payload['sku_id']);

        if (! $sku instanceof SmsPackageSku) {
            throw new BusinessException('资源包不存在或已下架', 40400, 404);
        }

        // 价格自持在 SKU：没有正价说明运营还没配好，直接拒绝比建成 0 元账单更安全
        if (! $sku->isPurchasable()) {
            throw new BusinessException('资源包价格未配置，暂不可购买', 42200, 422);
        }

        $quantity = (int) $payload['quantity'];
        $amount = round($sku->priceYuan() * $quantity, 2);

        // 复用未付的同 SKU 账单：用户反复点「购买」不该攒出一堆待付账单。
        // 但必须同时匹配数量——用户把 1 份改成 5 份再点购买时，复用 1 份的旧账单
        // 会让页面显示 5 份的价钱预期、实际只发 1 份的包。
        $existing = Invoice::query()
            ->where('user_id', (int) $user->id)
            ->where('type', InvoiceType::NEW_PURCHASE)
            ->where('status', InvoiceStatus::UNPAID)
            ->where('config_pricing_snapshot->meta->kind', 'sms_package')
            ->where('config_pricing_snapshot->meta->sku_id', (int) $sku->id)
            ->where('config_pricing_snapshot->meta->quantity', $quantity)
            ->latest('id')
            ->first();

        if ($existing instanceof Invoice) {
            return $this->success(
                $this->invoicePayload($existing),
                '已存在待支付的资源包账单',
            );
        }

        $invoice = $this->invoices->createDirect([
            'user_id' => (int) $user->id,
            // 短信是独立售卖域：账单不关联商品（发票该列本就可空），
            // 履约只读 meta.sku_id，不依赖商品。
            'product_id' => null,
            // 账单位展示名：短信是「新购」一件商品，不是给已有主机加配置。
            // 无商品/订单的账单只能拿这一列当产品链路文案，所以要带上前缀。
            'product_spec_snapshot' => '短信资源包 · '.$sku->name,
            'product_type_snapshot' => 'sms',
            // 新购语义（InvoiceType::NEW_PURCHASE）：支付页/账单列表按「新购账单」展示，
            // 并走通用的新购履约口径；无订单时由 InvoicePaidOrchestrator 按
            // snapshot.meta.kind=sms_package 分派到 SmsPackageGrantService。
            'type' => InvoiceType::NEW_PURCHASE,
            'amount' => $amount,
            'billing_cycle' => 'one_time',
            'quantity' => $quantity,
            'config_pricing_snapshot' => [
                'base_amount' => number_format($amount, 2, '.', ''),
                'config_amount' => '0.00',
                'setup_fee' => '0.00',
                'items' => [[
                    'field' => 'sms_package',
                    'label' => '短信资源包',
                    'value_label' => $sku->name.' ×'.$quantity,
                    'amount' => number_format($amount, 2, '.', ''),
                ]],
                'meta' => [
                    'kind' => 'sms_package',
                    'sku_id' => (int) $sku->id,
                    'sku_code' => (string) $sku->code,
                    'sku_name' => (string) $sku->name,
                    'unit_price_cents' => (int) $sku->price_cents,
                    'message_count' => (int) $sku->count,
                    'valid_days' => (int) $sku->valid_days,
                    'quantity' => $quantity,
                ],
            ],
        ]);

        return $this->success($this->invoicePayload($invoice), '账单已创建，请完成支付');
    }

    /**
     * 单包消耗明细。
     */
    public function transactions(Request $request, int $id): JsonResponse
    {
        $user = $this->user($request);
        $pack = SmsResourcePack::query()
            ->where('user_id', (int) $user->id)
            ->find($id);

        if (! $pack instanceof SmsResourcePack) {
            throw new BusinessException('资源包不存在', 40400, 404);
        }

        return $this->paginate(
            $this->query->paginatePackTransactions($pack, 20),
            SmsPackTransactionResource::class,
        );
    }

    /**
     * @return array<string, mixed>
     */
    private function invoicePayload(Invoice $invoice): array
    {
        return [
            'invoice_id' => (int) $invoice->id,
            'invoice_no' => (string) $invoice->invoice_no,
            'amount' => number_format((float) $invoice->amount, 2, '.', ''),
            'status' => (int) $invoice->status,
            'status_label' => InvoiceStatus::$labels[(int) $invoice->status] ?? '',
            'pay_path' => '/client/invoices/'.(int) $invoice->id,
        ];
    }

    private function user(Request $request): User
    {
        $user = $request->user();

        if (! $user instanceof User) {
            throw new BusinessException('未登录或登录已过期', 40100, 401);
        }

        return $user;
    }
}
