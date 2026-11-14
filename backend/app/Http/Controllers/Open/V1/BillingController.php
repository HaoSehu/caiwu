<?php

declare(strict_types=1);

namespace App\Http\Controllers\Open\V1;

use App\Http\Controllers\Controller;
use App\Http\Requests\Open\V1\ListInvoicesRequest;
use App\Http\Requests\Open\V1\ListLedgerRequest;
use App\Http\Requests\Open\V1\ListOrdersRequest;
use App\Http\Resources\Client\V2\ClientInvoiceSummaryResource;
use App\Services\Finance\ClientLedgerV2QueryService;
use App\Services\Finance\InvoiceV2QueryService;
use App\Services\Order\ClientOrderQueryService;
use Illuminate\Http\Request;

/**
 * 开放 API：账单 / 订单 / 余额流水（全部只读）。
 *
 * 复用用户端查询服务：内部按 user_id 收敛，A 的密钥永远读不到 B 的账单。
 * 账单列表与详情沿用用户端的「过期未支付自动取消」口径，避免开放 API 与网页端
 * 对同一张账单给出不同状态。
 */
class BillingController extends Controller
{
    public function __construct(
        private readonly InvoiceV2QueryService $invoices,
        private readonly ClientOrderQueryService $orders,
        private readonly ClientLedgerV2QueryService $ledger,
    ) {}

    public function invoices(ListInvoicesRequest $request)
    {
        return $this->paginate(
            $this->invoices->paginateClientInvoices((int) $request->user()->id, $request->validated()),
            ClientInvoiceSummaryResource::class
        );
    }

    public function invoiceDetail(Request $request, int $id)
    {
        $invoice = $this->invoices->findClientInvoice((int) $request->user()->id, $id);

        return $this->success($this->invoices->clientInvoiceDetail($invoice));
    }

    public function orders(ListOrdersRequest $request)
    {
        return $this->success($this->orders->paginate(
            (int) $request->user()->id,
            $request->validated(),
            $this->paymentWindowExpiredContext($request),
        ));
    }

    public function orderDetail(Request $request, int $id)
    {
        return $this->success($this->orders->detail(
            (int) $request->user()->id,
            $id,
            $this->paymentWindowExpiredContext($request),
        ));
    }

    public function ledger(ListLedgerRequest $request)
    {
        return $this->success($this->ledger->paginate(
            $request->user(),
            $request->validated(),
            $request->perPage(20)
        ));
    }

    /**
     * @return array<string, mixed>
     */
    private function paymentWindowExpiredContext(Request $request): array
    {
        return [
            'actor_type' => 'system',
            'actor_name' => 'payment-window-expired',
            'reason' => 'payment_window_expired',
            'ip_address' => $request->ip(),
        ];
    }
}
