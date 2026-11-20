<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Constants\InvoiceStatus;
use App\Models\Invoice;
use App\Models\SmsAccount;
use App\Models\SmsPackageSku;
use App\Models\SmsPackTransaction;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Support\SchemaMetadataCache;
use Illuminate\Database\Eloquent\Collection;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Log;

/**
 * 资源包发放（购买履约 + 管理端赠予/补偿）。
 *
 * 与 InvoicePaidOrchestrator 的关系：后者按 `config_pricing_snapshot.meta.kind`
 * 分派，`sms_package` 落到本服务。**幂等靠 invoice_id 唯一**：
 * 支付回调会重放，同一账单只能发一次包。
 *
 * 首次发放同时开通短信账户：没有账户就发不了短信，让用户「买了包但发不出去」
 * 是最典型的客诉来源。观察期在这一刻按全局配置固化。
 */
class SmsPackageGrantService
{
    /** 账单 kind：与 InvoicePaidOrchestrator 的分派键一致 */
    public const KIND = 'sms_package';

    /**
     * 账单支付成功后的履约入口。
     *
     * 返回 null 表示「不是短信资源包账单」或「货架项缺失」——两种情况都不该
     * 抛异常打断支付编排（前者是正常分流，后者由补偿扫描与人工处理）。
     */
    public function grantForPaidInvoice(Invoice $invoice): ?SmsResourcePack
    {
        if (! SchemaMetadataCache::hasTable('sms_resource_packs')) {
            return null;
        }

        $kind = (string) data_get($invoice->config_pricing_snapshot ?? [], 'meta.kind', '');
        if ($kind !== self::KIND) {
            // 只认 sms_package；其余 kind 由 InvoicePaidOrchestrator 分派到别的 handler
            return null;
        }

        $existing = SmsResourcePack::query()
            ->where('invoice_id', (int) $invoice->id)
            ->first();

        if ($existing instanceof SmsResourcePack) {
            // 重放：直接返回已发放的包，绝不二次发放
            return $existing;
        }

        $meta = (array) data_get($invoice->config_pricing_snapshot ?? [], 'meta', []);
        $skuId = (int) ($meta['sku_id'] ?? 0);

        $sku = $skuId > 0 ? SmsPackageSku::query()->find($skuId) : null;
        if (! $sku instanceof SmsPackageSku) {
            Log::error('[短信资源包] 已付账单缺少有效货架项，无法发放', [
                'invoice_id' => (int) $invoice->id,
                'invoice_no' => (string) $invoice->invoice_no,
                'sku_id' => $skuId,
            ]);

            return null;
        }

        $user = User::query()->find((int) $invoice->user_id);
        if (! $user instanceof User) {
            return null;
        }

        return DB::transaction(function () use ($invoice, $sku, $user, $meta): SmsResourcePack {
            // 唯一索引兜底并发：两个回调同时进来时，后到者会拿到已存在的行
            $existing = SmsResourcePack::query()
                ->where('invoice_id', (int) $invoice->id)
                ->lockForUpdate()
                ->first();

            if ($existing instanceof SmsResourcePack) {
                return $existing;
            }

            $this->ensureAccount($user);

            // 份数必须参与发放：下单按「单价 × quantity」计费，发少了就是少发货。
            // 取值顺序：meta.quantity（下单时写入的权威快照）→ invoices.quantity（同单冗余列）
            // → 1（本字段上线前的历史账单）。上限 10 与 StoreSmsPackageOrderRequest 一致，
            // 避免异常快照把条数放大成天文数字。
            $rawQuantity = $meta['quantity'] ?? $invoice->quantity ?? 1;
            $quantity = max(1, min(10, (int) $rawQuantity));
            $count = max(1, (int) $sku->count) * $quantity;
            $validDays = max(1, (int) $sku->valid_days);

            // 每条的实付单价 = 账单金额 / 实际条数；quantity 已在 amount 里，
            // 这里用相乘后的 count 做分母，口径才对得上。
            $unitPriceCents = (int) round(((float) $invoice->amount) * 100 / $count);

            $pack = SmsResourcePack::query()->create([
                'user_id' => (int) $user->id,
                'package_no' => $this->generatePackageNo(),
                'sku_id' => (int) $sku->id,
                // 发票已不再关联商品（短信独立售卖），履约只认 meta.sku_id
                'invoice_id' => (int) $invoice->id,
                'source' => SmsResourcePack::SOURCE_PURCHASE,
                'name_snapshot' => mb_substr(
                    $quantity > 1 ? (string) $sku->name.' ×'.$quantity : (string) $sku->name,
                    0,
                    100
                ),
                'total_count' => $count,
                'used_count' => 0,
                'remaining_count' => $count,
                'unit_price_cents' => $unitPriceCents,
                'status' => SmsResourcePack::STATUS_ACTIVE,
                'effective_at' => now(),
                'expires_at' => now()->addDays($validDays),
                'remark' => '账单 '.$invoice->invoice_no.($quantity > 1 ? '（'.$quantity.' 份）' : ''),
            ]);

            SmsPackTransaction::query()->create([
                'pack_id' => (int) $pack->id,
                'user_id' => (int) $user->id,
                'type' => SmsPackTransaction::TYPE_GRANT,
                'delta_count' => $count,
                'count_after' => $count,
                'message_id' => null,
                'operator_type' => 'system',
                'operator_id' => null,
                'remark' => '购包发放（账单 '.$invoice->invoice_no.'）',
                'created_at' => now(),
            ]);

            return $pack;
        });
    }

    /**
     * 管理端发放/补偿：不经过账单，直接建包并留痕（资金类写口，审计由调用方 writeStrict）。
     */
    public function grantByAdmin(User $user, int $count, int $validDays, ?int $adminId, string $remark): SmsResourcePack
    {
        $count = max(1, $count);
        $validDays = max(1, $validDays);

        return DB::transaction(function () use ($user, $count, $validDays, $adminId, $remark): SmsResourcePack {
            $this->ensureAccount($user);

            $pack = SmsResourcePack::query()->create([
                'user_id' => (int) $user->id,
                'package_no' => $this->generatePackageNo(),
                'sku_id' => null,
                'invoice_id' => null,
                'source' => SmsResourcePack::SOURCE_ADMIN_GRANT,
                'name_snapshot' => $count.' 条（后台发放）',
                'total_count' => $count,
                'used_count' => 0,
                'remaining_count' => $count,
                'unit_price_cents' => 0,
                'status' => SmsResourcePack::STATUS_ACTIVE,
                'effective_at' => now(),
                'expires_at' => now()->addDays($validDays),
                'remark' => mb_substr($remark, 0, 255),
            ]);

            SmsPackTransaction::query()->create([
                'pack_id' => (int) $pack->id,
                'user_id' => (int) $user->id,
                'type' => SmsPackTransaction::TYPE_GRANT,
                'delta_count' => $count,
                'count_after' => $count,
                'message_id' => null,
                'operator_type' => 'admin',
                'operator_id' => $adminId,
                'remark' => mb_substr($remark, 0, 255),
                'created_at' => now(),
            ]);

            return $pack;
        });
    }

    /**
     * 确保短信账户存在。已存在时**不动**已有配置（尤其观察期与防刷设置）。
     */
    private function ensureAccount(User $user): SmsAccount
    {
        $account = SmsAccount::query()->where('user_id', (int) $user->id)->lockForUpdate()->first();

        if ($account instanceof SmsAccount) {
            return $account;
        }

        $observationDays = max(0, (int) config('sms.smart_check.observation_days', 7));

        return SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => false,
            'billing_status' => SmsAccount::BILLING_OK,
            'observation_until' => $observationDays > 0 ? now()->addDays($observationDays) : null,
        ]);
    }

    private function generatePackageNo(): string
    {
        return 'SMS'.now()->format('ymd').strtoupper(bin2hex(random_bytes(5)));
    }

    /**
     * 已付但未发放的账单（补偿扫描用）：kind=sms_package 且无对应资源包。
     *
     * @return Collection<int, Invoice>
     */
    public function findPaidInvoicesWithoutPack(int $limit = 100): Collection
    {
        if (! SchemaMetadataCache::hasTable('sms_resource_packs')) {
            return Invoice::query()->whereRaw('1 = 0')->get();
        }

        return Invoice::query()
            // 不按 type 过滤：短信账单曾是 upgrade、现在是 new（新购），
            // 补偿扫描只认快照里的 kind，否则改类型前的已付账单永远补不到。
            ->where('status', InvoiceStatus::PAID)
            ->where('config_pricing_snapshot->meta->kind', self::KIND)
            ->whereNotExists(function ($query): void {
                $query->select(DB::raw(1))
                    ->from('sms_resource_packs')
                    ->whereColumn('sms_resource_packs.invoice_id', 'invoices.id');
            })
            ->orderBy('id')
            ->limit($limit)
            ->get();
    }
}
