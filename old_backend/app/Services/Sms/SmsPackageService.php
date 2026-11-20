<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsPackTransaction;
use App\Models\SmsPricingRule;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Support\SchemaMetadataCache;
use Illuminate\Support\Facades\DB;

/**
 * 资源包扣减与余量口径。
 *
 * 三条硬规则（对外可解释，改动前先想清楚客诉口径）：
 * 1. **FEFO**：按 expires_at 升序扣，同日按 id —— 让先到期的先花掉，减少过期损失；
 * 2. **可用性以 expires_at 为准，不看 status**：过期任务与结算并发时 status 可能
 *    还没被改成 expired，只信 status 会超扣已过期的包；
 * 3. **流水只增**：每次变动写 sms_pack_transactions（delta_count + count_after），
 *    任意时刻都能用 Σ delta_count 重算剩余做对账。
 *
 * 资源包不足时**不抛错**，返回 shortfall 交给调用方决定按量扣款还是拒绝——
 * 预检与结算两个场景对缺口的处理不同。
 */
class SmsPackageService
{
    /**
     * 从可用资源包扣减指定条数。
     *
     * @return array{consumed: int, shortfall: int, packs: list<array{pack_id: int, count: int}>}
     */
    public function deduct(User $user, int $quantity, ?int $batchId = null): array
    {
        if ($quantity <= 0) {
            throw new BusinessException('扣减条数必须大于零', 42200, 422);
        }

        return DB::transaction(function () use ($user, $quantity, $batchId): array {
            $remaining = $quantity;
            $consumed = 0;
            $allocations = [];

            // FEFO：先到期的先扣；同日按 id 保证顺序稳定（并发下靠行锁串行）
            $packs = SmsResourcePack::query()
                ->where('user_id', (int) $user->id)
                ->where('status', SmsResourcePack::STATUS_ACTIVE)
                ->where('remaining_count', '>', 0)
                ->where('effective_at', '<=', now())
                ->where('expires_at', '>', now())
                ->orderBy('expires_at')
                ->orderBy('id')
                ->lockForUpdate()
                ->get();

            foreach ($packs as $pack) {
                if ($remaining <= 0) {
                    break;
                }

                $take = min($remaining, (int) $pack->remaining_count);
                if ($take <= 0) {
                    continue;
                }

                $after = (int) $pack->remaining_count - $take;
                $pack->forceFill([
                    'used_count' => (int) $pack->used_count + $take,
                    'remaining_count' => $after,
                    'status' => $after === 0 ? SmsResourcePack::STATUS_DEPLETED : SmsResourcePack::STATUS_ACTIVE,
                ])->save();

                $this->writeTransaction(
                    pack: $pack,
                    type: SmsPackTransaction::TYPE_CONSUME,
                    delta: -$take,
                    countAfter: $after,
                    messageId: $batchId,
                    operatorType: 'system',
                    remark: '短信发送扣减',
                );

                $allocations[] = ['pack_id' => (int) $pack->id, 'count' => $take];
                $consumed += $take;
                $remaining -= $take;
            }

            return [
                'consumed' => $consumed,
                'shortfall' => max(0, $remaining),
                'packs' => $allocations,
            ];
        });
    }

    /**
     * 可发放/可收回时写入一条正向或负向流水（管理端发放、补偿、收回共用）。
     */
    public function adjust(
        SmsResourcePack $pack,
        int $delta,
        string $type,
        ?int $operatorId,
        string $operatorType,
        string $remark,
    ): SmsResourcePack {
        if ($delta === 0) {
            return $pack;
        }

        return DB::transaction(function () use ($pack, $delta, $type, $operatorId, $operatorType, $remark): SmsResourcePack {
            /** @var SmsResourcePack $locked */
            $locked = SmsResourcePack::query()->lockForUpdate()->findOrFail((int) $pack->id);

            $after = max(0, (int) $locked->remaining_count + $delta);
            $used = max(0, (int) $locked->total_count - $after);

            $locked->forceFill([
                'used_count' => $used,
                'remaining_count' => $after,
                'status' => $after === 0 ? SmsResourcePack::STATUS_DEPLETED : SmsResourcePack::STATUS_ACTIVE,
            ])->save();

            $this->writeTransaction(
                pack: $locked,
                type: $type,
                delta: $delta,
                countAfter: $after,
                messageId: null,
                operatorType: $operatorType,
                operatorId: $operatorId,
                remark: $remark,
            );

            return $locked;
        });
    }

    /**
     * 余量口径：可用与已过期分列（概览、资源包管理、管理端账户共用同一算法）。
     *
     * @return array{available_remaining: int, expiring_7d_remaining: int, expired_remaining: int, active_pack_count: int}
     */
    public function summaryForUser(int $userId): array
    {
        $rows = SmsResourcePack::query()
            ->where('user_id', $userId)
            ->where('remaining_count', '>', 0)
            ->get(['status', 'remaining_count', 'expires_at']);

        $now = now();
        $sevenDays = $now->copy()->addDays(7);

        $available = 0;
        $expiring = 0;
        $expired = 0;
        $activeCount = 0;

        foreach ($rows as $row) {
            $remaining = (int) $row->remaining_count;
            $expiresAt = $row->expires_at;

            if ($row->status === SmsResourcePack::STATUS_ACTIVE && $expiresAt !== null && $expiresAt->greaterThan($now)) {
                $available += $remaining;
                $activeCount++;

                if ($expiresAt->lessThanOrEqualTo($sevenDays)) {
                    $expiring += $remaining;
                }

                continue;
            }

            $expired += $remaining;
        }

        return [
            'available_remaining' => $available,
            'expiring_7d_remaining' => $expiring,
            'expired_remaining' => $expired,
            'active_pack_count' => $activeCount,
        ];
    }

    /**
     * 是否允许整包退款：只有「一条都没用」的包可退。
     *
     * 允许部分消耗后退款 = 用户先白用大部分再退全款，资金侧没有对冲手段，
     * 所以口径定死为未消耗；已消耗的包只能等下架/收回。
     */
    public function isRefundable(SmsResourcePack $pack): bool
    {
        return (int) $pack->used_count === 0
            && (int) $pack->remaining_count === (int) $pack->total_count;
    }

    /**
     * 解析单价（分/条）：租户专属 > 全局阶梯（按 min_count 命中）> 兜底 0。
     *
     * 兜底返回 0 而不是抛错：单价 0 表示「不按量收费」，未配置时宁可不出账，
     * 也不能因为配置缺失把整批发送打挂。管理端上线前必须配好全局价。
     */
    public function resolveUnitPriceCents(int $userId, int $quantity): int
    {
        if (! SchemaMetadataCache::hasTable('sms_pricing_rules')) {
            return 0;
        }

        $now = now();

        $base = SmsPricingRule::query()
            ->where('status', true)
            ->where(function ($query) use ($now): void {
                $query->whereNull('effective_from')->orWhere('effective_from', '<=', $now);
            })
            ->where(function ($query) use ($now): void {
                $query->whereNull('effective_to')->orWhere('effective_to', '>', $now);
            });

        $tenantRule = (clone $base)
            ->where('scope', SmsPricingRule::SCOPE_TENANT)
            ->where('user_id', $userId)
            ->where('min_count', '<=', $quantity)
            ->orderByDesc('min_count')
            ->orderByDesc('id')
            ->first();

        if ($tenantRule instanceof SmsPricingRule) {
            return (int) $tenantRule->unit_price_cents;
        }

        $globalRule = (clone $base)
            ->where('scope', SmsPricingRule::SCOPE_GLOBAL)
            ->whereNull('user_id')
            ->where('min_count', '<=', $quantity)
            ->orderByDesc('min_count')
            ->orderByDesc('id')
            ->first();

        return $globalRule instanceof SmsPricingRule ? (int) $globalRule->unit_price_cents : 0;
    }

    private function writeTransaction(
        SmsResourcePack $pack,
        string $type,
        int $delta,
        int $countAfter,
        ?int $messageId,
        string $operatorType,
        ?int $operatorId = null,
        string $remark = '',
    ): void {
        SmsPackTransaction::query()->create([
            'pack_id' => (int) $pack->id,
            'user_id' => (int) $pack->user_id,
            'type' => $type,
            'delta_count' => $delta,
            'count_after' => $countAfter,
            'message_id' => $messageId,
            'operator_type' => $operatorType,
            'operator_id' => $operatorId,
            'remark' => $remark,
            'created_at' => now(),
        ]);
    }
}
