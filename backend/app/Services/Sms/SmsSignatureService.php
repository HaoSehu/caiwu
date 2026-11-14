<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsSignature;
use App\Models\User;
use App\Support\SchemaMetadataCache;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Support\Facades\DB;

/**
 * 签名生命周期与发送侧解析。
 *
 * 状态机（不可跳级）：
 *   draft ──submit──▶ pending ──approve──▶ approved ──offline──▶ offline（终态）
 *                       └──────reject───▶ rejected ──submit──▶ pending
 *
 * 三条必须守住的规则：
 * 1. **改任何字段都打回 pending 并清空审核记录**：否则改完名还能拿旧审核结果发送；
 * 2. **approved 但上游签名信息（ID 或文本）全空不可发送**：上游只提供签名查询、
 *    没有创建/提审 API，平台审核通过时运营必须在上游后台建好并回填。
 *    MC 云（mcloud）只有签名文案、没有签名 ID，所以回填 provider_sign_name 即可；
 *    stay33 这类只认 ID 的上游仍回填 provider_sign_id；
 * 3. **归一化后同租户唯一**：`【签名】`、`〖签名〗`、`签名` 必须落到同一条，
 *    否则用户会建出三条互相不认的签名。
 */
class SmsSignatureService
{
    private const NAME_MIN_LENGTH = 2;

    private const NAME_MAX_LENGTH = 20;

    /**
     * @return LengthAwarePaginator<int, SmsSignature>
     */
    public function paginateForUser(User $user, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsSignature::query()
            ->where('user_id', (int) $user->id)
            ->orderByDesc('id');

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '') {
            $query->where('status', $status);
        }

        $keyword = trim((string) ($filters['keyword'] ?? ''));
        if ($keyword !== '') {
            $normalized = SmsSignature::normalizeName($keyword);
            $query->where(function ($builder) use ($keyword, $normalized): void {
                $builder->where('name', 'like', '%'.$keyword.'%')
                    ->orWhere('normalized_name', 'like', '%'.$normalized.'%');
            });
        }

        return $query->paginate($perPage);
    }

    public function createForUser(User $user, string $name, string $remark = ''): SmsSignature
    {
        $raw = trim($name);
        $normalized = SmsSignature::normalizeName($raw);

        $this->assertNameValid($normalized);

        $exists = SmsSignature::query()
            ->where('user_id', (int) $user->id)
            ->where('normalized_name', $normalized)
            ->exists();

        if ($exists) {
            throw new BusinessException('已存在同名签名，请勿重复创建', 42200, 422);
        }

        return SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => $raw,
            'normalized_name' => $normalized,
            'status' => SmsSignature::STATUS_DRAFT,
            'remark' => mb_substr(trim($remark), 0, 255),
            'reject_reason' => '',
            'provider_sign_id' => '',
            'provider_sign_name' => '',
            'is_default' => false,
            'usage_count' => 0,
        ]);
    }

    /**
     * 修改签名：任何字段变化都回到 pending，并清空上游签名信息与审核记录。
     *
     * @param  array<string, mixed>  $data  name / remark / is_default
     */
    public function updateForUser(User $user, int $id, array $data): SmsSignature
    {
        $signature = $this->findForUserOrFail($user, $id);

        $updates = [];
        $statusChanged = false;

        if (array_key_exists('name', $data)) {
            $raw = trim((string) $data['name']);
            $normalized = SmsSignature::normalizeName($raw);
            $this->assertNameValid($normalized);

            if ($normalized !== $signature->normalized_name) {
                $duplicated = SmsSignature::query()
                    ->where('user_id', (int) $user->id)
                    ->where('normalized_name', $normalized)
                    ->where('id', '!=', (int) $signature->id)
                    ->exists();

                if ($duplicated) {
                    throw new BusinessException('已存在同名签名，请勿重复创建', 42200, 422);
                }
            }

            if ($raw !== $signature->name) {
                $updates['name'] = $raw;
                $updates['normalized_name'] = $normalized;
                $statusChanged = true;
            }
        }

        if (array_key_exists('remark', $data)) {
            $remark = mb_substr(trim((string) $data['remark']), 0, 255);
            if ($remark !== (string) $signature->remark) {
                $updates['remark'] = $remark;
            }
        }

        if ($statusChanged) {
            // 改名后旧审核结论不再适用：必须重新走审核
            $updates['status'] = SmsSignature::STATUS_PENDING;
            $updates['submitted_at'] = now();
            $updates['reviewed_at'] = null;
            $updates['reviewed_by'] = null;
            $updates['reject_reason'] = '';
            $updates['provider_sign_id'] = '';
            $updates['provider_sign_name'] = '';

            // 改名让这条签名重新进入待审，它已不再是可发的默认签名。
            // 若保留 is_default，之后的「不指定签名的发送」会稳定命中一条待审签名
            // 并 42202，即使租户还有别的可用签名——必须同时摘掉默认标记。
            if ((bool) $signature->is_default) {
                $updates['is_default'] = false;
            }
        }

        if ($updates !== []) {
            $signature->forceFill($updates)->save();
        }

        if (array_key_exists('is_default', $data) && (bool) $data['is_default']) {
            $this->setDefault($user, (int) $signature->id);
        }

        return $signature->fresh() ?? $signature;
    }

    public function submit(User $user, int $id): SmsSignature
    {
        $signature = $this->findForUserOrFail($user, $id);

        if ($signature->status === SmsSignature::STATUS_OFFLINE) {
            throw new BusinessException('已下线的签名不能重新提交，请新建签名', 42200, 422);
        }

        if ($signature->status === SmsSignature::STATUS_APPROVED) {
            throw new BusinessException('签名已通过审核，无需重复提交', 42200, 422);
        }

        $signature->forceFill([
            'status' => SmsSignature::STATUS_PENDING,
            'submitted_at' => now(),
            'reject_reason' => '',
        ])->save();

        return $signature->fresh() ?? $signature;
    }

    /**
     * 管理端审核通过：必须回填上游签名信息，否则该签名不可发送。
     *
     * 上游签名文本与签名 ID 至少填一个：MC 云（mcloud）没有签名 ID，只有签名文案，
     * 发送时下发的正是这段文本；stay33 这类老上游则给 ID。两条都留空等于「审过了但发不出去」，
     * 直接拒绝审核，避免租户拿到一个永远 42202 的签名。
     */
    public function approve(int $id, string $providerSignId, string $providerSignName, ?int $adminId): SmsSignature
    {
        $providerSignId = trim($providerSignId);
        $providerSignName = trim($providerSignName);

        if ($providerSignId === '' && $providerSignName === '') {
            throw new BusinessException('请填写上游签名文本（MC 云只有签名文本，没有签名 ID）', 42200, 422);
        }

        return DB::transaction(function () use ($id, $providerSignId, $providerSignName, $adminId): SmsSignature {
            $signature = SmsSignature::query()->lockForUpdate()->find($id);

            if (! $signature instanceof SmsSignature) {
                throw new BusinessException('签名不存在', 40400, 404);
            }

            if ($signature->status !== SmsSignature::STATUS_PENDING) {
                // CAS：并发重复审核直接拒绝，避免两次点击写出两份不同结论
                throw new BusinessException('签名当前状态不允许审核通过', 40900, 409);
            }

            $signature->forceFill([
                'status' => SmsSignature::STATUS_APPROVED,
                'provider_sign_id' => mb_substr($providerSignId, 0, 120),
                'provider_sign_name' => mb_substr($providerSignName, 0, 64),
                'reject_reason' => '',
                'reviewed_by' => $adminId,
                'reviewed_at' => now(),
            ])->save();

            return $signature->fresh() ?? $signature;
        });
    }

    public function reject(int $id, string $reason, ?int $adminId): SmsSignature
    {
        $reason = trim($reason);
        if ($reason === '') {
            throw new BusinessException('请填写驳回原因', 42200, 422);
        }

        return DB::transaction(function () use ($id, $reason, $adminId): SmsSignature {
            $signature = SmsSignature::query()->lockForUpdate()->find($id);

            if (! $signature instanceof SmsSignature) {
                throw new BusinessException('签名不存在', 40400, 404);
            }

            if ($signature->status !== SmsSignature::STATUS_PENDING) {
                throw new BusinessException('签名当前状态不允许驳回', 40900, 409);
            }

            $signature->forceFill([
                'status' => SmsSignature::STATUS_REJECTED,
                'reject_reason' => mb_substr($reason, 0, 500),
                'reviewed_by' => $adminId,
                'reviewed_at' => now(),
                'provider_sign_id' => '',
                'provider_sign_name' => '',
            ])->save();

            return $signature->fresh() ?? $signature;
        });
    }

    /**
     * 下线（租户主动或管理端强制）：终态，只能新建签名。
     */
    public function offline(int $id, string $reason, ?int $adminId): SmsSignature
    {
        return DB::transaction(function () use ($id, $reason, $adminId): SmsSignature {
            $signature = SmsSignature::query()->lockForUpdate()->find($id);

            if (! $signature instanceof SmsSignature) {
                throw new BusinessException('签名不存在', 40400, 404);
            }

            $signature->forceFill([
                'status' => SmsSignature::STATUS_OFFLINE,
                'reject_reason' => mb_substr(trim($reason), 0, 500),
                'reviewed_by' => $adminId,
                'reviewed_at' => now(),
                'is_default' => false,
            ])->save();

            return $signature->fresh() ?? $signature;
        });
    }

    public function deleteForUser(User $user, int $id): void
    {
        $signature = $this->findForUserOrFail($user, $id);

        if ($signature->status === SmsSignature::STATUS_APPROVED) {
            throw new BusinessException('已通过的签名需先下线才能删除', 42200, 422);
        }

        if ($signature->status === SmsSignature::STATUS_PENDING) {
            throw new BusinessException('审核中的签名不能删除，请等待审核结果', 42200, 422);
        }

        $signature->delete();
    }

    /**
     * 设为默认签名：事务内先清后设，保证同租户最多一个默认。
     */
    public function setDefault(User $user, int $id): SmsSignature
    {
        $signature = $this->findForUserOrFail($user, $id);

        return DB::transaction(function () use ($user, $signature): SmsSignature {
            SmsSignature::query()
                ->where('user_id', (int) $user->id)
                ->where('id', '!=', (int) $signature->id)
                ->where('is_default', true)
                ->update(['is_default' => false]);

            $signature->forceFill(['is_default' => true])->save();

            return $signature->fresh() ?? $signature;
        });
    }

    /**
     * 发送侧解析：显式 ID 优先，其次按名称匹配，最后回落到默认签名。
     *
     * 三条路径都必须满足「本租户 + approved + 上游签名 ID/文本至少一个」，
     * 任一不满足统一 42202：对调用方来说这些都是「签名不可用」，
     * 细分原因只写管理端日志（避免把「别人的签名存在」这类信息泄露给调用方）。
     */
    public function resolveForSend(User $user, ?int $signatureId, ?string $signatureName): SmsSignature
    {
        $query = SmsSignature::query()->where('user_id', (int) $user->id);

        if ($signatureId !== null && $signatureId > 0) {
            $signature = (clone $query)->where('id', $signatureId)->first();
        } elseif ($signatureName !== null && trim($signatureName) !== '') {
            $signature = (clone $query)
                ->where('normalized_name', SmsSignature::normalizeName($signatureName))
                ->first();
        } else {
            // 默认签名可能因改名重新进入待审（is_default 保留但已不可发）。
            // 此时不能直接报错：租户往往还有别的可用签名，让「默认」把整条发送链路卡死
            // 只会表现为「签名不可用」而无可操作线索。按「可用默认 → 任意可用」降级。
            $signature = $this->whereHasUpstreamSign(clone $query)
                ->where('is_default', true)
                ->where('status', SmsSignature::STATUS_APPROVED)
                ->first();

            if (! $signature instanceof SmsSignature) {
                $signature = $this->whereHasUpstreamSign(clone $query)
                    ->where('status', SmsSignature::STATUS_APPROVED)
                    ->orderByDesc('usage_count')
                    ->orderByDesc('id')
                    ->first();
            }
        }

        if (! $signature instanceof SmsSignature || ! $signature->isSendable()) {
            throw new BusinessException('签名不可用，请先在签名管理中选择已通过的签名', 42202, 422);
        }

        return $signature;
    }

    /**
     * 限定「已有上游签名信息」的签名：ID 或文本任一非空即可。
     *
     * MC 云（mcloud）只有签名文本，历史行则可能只有 ID，因此不能只查
     * provider_sign_id，否则 MC 云审核通过的签名永远进不了兜底候选。
     */
    private function whereHasUpstreamSign(Builder $query): Builder
    {
        return $query->where(static function ($builder): void {
            $builder->where('provider_sign_id', '!=', '')
                ->orWhere('provider_sign_name', '!=', '');
        });
    }

    /**
     * 发送成功后累加使用量（仅展示用，失败不影响发送）。
     */
    public function incrementUsage(int $signatureId, int $count): void
    {
        if ($count <= 0 || ! SchemaMetadataCache::hasTable('sms_signatures')) {
            return;
        }

        SmsSignature::query()->where('id', $signatureId)->increment('usage_count', $count);
    }

    public function findForUserOrFail(User $user, int $id): SmsSignature
    {
        $signature = SmsSignature::query()
            ->where('user_id', (int) $user->id)
            ->where('id', $id)
            ->first();

        // 越权一律 404：不承认「存在但不属于你」
        if (! $signature instanceof SmsSignature) {
            throw new BusinessException('签名不存在', 40400, 404);
        }

        return $signature;
    }

    private function assertNameValid(string $normalized): void
    {
        $length = mb_strlen($normalized);

        if ($length < self::NAME_MIN_LENGTH || $length > self::NAME_MAX_LENGTH) {
            throw new BusinessException(
                sprintf('签名长度为 %d–%d 个字符（不含【】〖〗）', self::NAME_MIN_LENGTH, self::NAME_MAX_LENGTH),
                42200,
                422,
            );
        }
    }
}
