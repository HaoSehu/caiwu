<?php

declare(strict_types=1);

namespace App\Http\Controllers\Site\V2;

use App\Http\Controllers\Controller;
use App\Http\Resources\Client\V2\Sms\SmsPackageCatalogResource;
use App\Models\SmsPackageSku;
use Illuminate\Http\JsonResponse;

/**
 * 短信资源包公开货架（未登录可见）。
 *
 * 为什么单独开一个公开端点：客户端 `/v2/client/sms/packages/catalog` 挂在
 * auth:sanctum + ensure.client 组里，官网购买页在未登录时拿不到货架，
 * 只能把价格硬编码到前端——那会在改价后立即失真。
 *
 * 只读、不返回任何租户数据；价格仍取绑定商品的 pricing，不在 SKU 上另存。
 */
class SmsCatalogController extends Controller
{
    public function index(): JsonResponse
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
}
