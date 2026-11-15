<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsSignature;
use App\Models\User;
use App\Support\LikeEscape;
use App\Support\SchemaMetadataCache;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Support\Facades\DB;

/**
 * 签名生命周期与发送侧解析。
 *
 * 状态机（不可跳级）：
 *   draft ──submit──▶ pending ──上游通过──▶ approved ──offline──▶ offline（终态）
 *                       └──────上游驳回───▶ rejected ──submit──▶ pending
 *
 * 提审链路由 {@see SmsSignatureUpstreamService} 承接：submit 会把签名直传上游
 * （MC 云 `POST /api/v1/sms/signatures`），上游结论由同步命令/手动刷新回写。
 * 上游未配置时降级为平台人工审核（approve），行为与历史版本一致。
 *
 * 三条必须守住的规则：
 * 1. **改任何字段都打回 pending 并清空审核记录**：否则改完名还能拿旧审核结果发送；
 * 2. **approved 但上游签名信息（ID 或文本）全空不可发送**：平台审核通过不等于
 *    上游存在该签名，发送侧必须能看到上游标识；
 * 3. **归一化后同租户唯一**：`【签名】`、`〖签名〗`、`签名` 必须落到同一条，
 *    否则用户会建出三条互相不认的签名。
 */
class SmsSignatureService
{
    private const NAME_MIN_LENGTH = 2;

    private const NAME_MAX_LENGTH = 20;

    public function __construct(
        private readonly SmsSignatureUpstreamService $upstream,
        private readonly SmsSignatureBlacklistService $blacklist,
    ) {}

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
                $builder->where('name', 'like', LikeEscape::contains($keyword))
                    ->orWhere('normalized_name', 'like', '%'.$normalized.'%');
            });
        }

        return $query->paginate($perPage);
    }

    public function createForUser(
        User $user,
        string $name,
        string $remark = '',
        string $channelType = '',
        string $signType = '',
    ): SmsSignature {
        $raw = trim($name);
        $normalized = SmsSignature::normalizeName($raw);

        $this->assertNameValid($normalized);

        $normalizedChannelType = $this->normalizeEnum($channelType, [
            SmsSignature::CHANNEL_PERSONAL,
            SmsSignature::CHANNEL_ENTERPRISE,
        ], '短信通道');
        $normalizedSignType = $this->normalizeEnum($signType, [
            SmsSignature::SIGN_TYPE_APP,
            SmsSignature::SIGN_TYPE_WEBSITE,
            SmsSignature::SIGN_TYPE_OTHER,
        ], '签名类型');
        $normalizedRemark = mb_substr(trim($remark), 0, 255);

        $existing = SmsSignature::query()
            ->where('user_id', (int) $user->id)
            ->where('normalized_name', $normalized)
            ->first();

        if ($existing instanceof SmsSignature) {
            if (! $this->isRetryAfterUpstreamFailure($existing)) {
                throw new BusinessException('已存在同名签名，请勿重复创建', 42200, 422);
            }

            // 上次提审没被上游受理（provider_status=failed）：这不是「重复创建」，而是重试。
            // 复用同一行并覆盖本次填写，让租户在新增页改完参数后可以直接再提交一次。
            $existing->forceFill([
                'name' => $raw,
                'status' => SmsSignature::STATUS_DRAFT,
                'channel_type' => $normalizedChannelType,
                'sign_type' => $normalizedSignType,
                'remark' => $normalizedRemark,
                'reject_reason' => '',
                'submitted_at' => null,
                'provider_status' => '',
                'provider_status_text' => '',
                'provider_reason' => '',
            ])->save();

            return $existing->fresh() ?? $existing;
        }

        return SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => $raw,
            'normalized_name' => $normalized,
            'status' => SmsSignature::STATUS_DRAFT,
            'channel_type' => $normalizedChannelType,
            'sign_type' => $normalizedSignType,
            'remark' => $normalizedRemark,
            'reject_reason' => '',
            'provider_sign_id' => '',
            'provider_sign_name' => '',
            'is_default' => false,
            'usage_count' => 0,
        ]);
    }

    /**
     * 同名记录是否只是「上次提审被上游拒绝/请求失败」的残留。
     *
     * 只有上游明确没受理（`provider_status=failed`）且本地仍在审核流程中（draft/pending）
     * 才允许同名新建复用该行；已通过、已驳回、已下线的签名都不能被同名新建覆盖，
     * 它们要么走编辑重提，要么先下线。
     */
    private function isRetryAfterUpstreamFailure(SmsSignature $signature): bool
    {
        return (string) $signature->provider_status === SmsSignature::PROVIDER_STATUS_FAILED
            && in_array((string) $signature->status, [
                SmsSignature::STATUS_DRAFT,
                SmsSignature::STATUS_PENDING,
            ], true);
    }

    /**
     * 枚举字段归一：白名单外的非空值直接拒绝，空串原样返回（历史数据 / 同步命令可能没有该值）。
     *
     * @param  list<string>  $allowed
     */
    private function normalizeEnum(string $value, array $allowed, string $label): string
    {
        $value = trim($value);

        if ($value === '') {
            return '';
        }

        if (! in_array($value, $allowed, true)) {
            throw new BusinessException($label.'取值无效', 42200, 422);
        }

        return $value;
    }

    /**
     * 修改签名：改名、改通道或改类型都会回到 pending，并清空上游签名信息与审核记录。
     *
     * @param  array<string, mixed>  $data  name / channel_type / sign_type / remark / is_default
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

        // 通道类型 / 签名类型变更同样让旧审核结论失效：运营已经按旧口径报备过上游了
        $enumRules = [
            'channel_type' => [
                'label' => '短信通道',
                'allowed' => [SmsSignature::CHANNEL_PERSONAL, SmsSignature::CHANNEL_ENTERPRISE],
            ],
            'sign_type' => [
                'label' => '签名类型',
                'allowed' => [SmsSignature::SIGN_TYPE_APP, SmsSignature::SIGN_TYPE_WEBSITE, SmsSignature::SIGN_TYPE_OTHER],
            ],
        ];

        foreach ($enumRules as $field => $rule) {
            if (! array_key_exists($field, $data)) {
                continue;
            }

            $value = $this->normalizeEnum((string) $data[$field], $rule['allowed'], $rule['label']);
            if ($value !== (string) $signature->{$field}) {
                $updates[$field] = $value;
                $statusChanged = true;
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
            // 上游结论同样失效：不能拿旧的上游“已通过”去发改名后的签名
            $updates['provider_status'] = '';
            $updates['provider_status_text'] = '';
            $updates['provider_reason'] = '';
            $updates['provider_submitted_at'] = null;
            $updates['provider_synced_at'] = null;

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

        // 改名/改通道/改类型已把本地打回 pending：必须同步重新提上游，
        // 否则签名会停在「本地待审、上游还是旧结论」，租户改完永远等不到结果。
        if ($statusChanged) {
            $signature = $this->pushToUpstream($signature->fresh() ?? $signature, true);
        }

        if (array_key_exists('is_default', $data) && (bool) $data['is_default']) {
            $this->setDefault($user, (int) $signature->id);
        }

        return $signature->fresh() ?? $signature;
    }

    /**
     * 提交审核：本地进入 pending，同时直传上游（MC 云）审核。
     *
     * 上游未配置（插件未安装/未启用）时安全降级为平台人工审核：
     * 只把本地置 pending，不阻断租户。
     *
     * 上游已配置但调用失败时：本地仍置 pending 并记 `provider_status=failed`
     * + 原因，同时抛 502——租户能在列表里看到「提交上游失败」，
     * 再次点提交即可重试，不会出现「点了没反应」。
     */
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

        return $this->pushToUpstream($signature->fresh() ?? $signature);
    }

    /**
     * 把签名直传上游（MC 云）审核，并把上游回传字段落库。
     *
     * 上游未配置时直接返回（降级为平台人工审核）；调用失败时上游服务已写入
     * `provider_status=failed` 与原因，这里只负责把异常交给调用方，
     * 让租户在页面上看到具体原因并能重试。
     *
     * @param  bool  $force  本地字段刚改过：即使上游已有同名签名也要提交修改（不能直接采用旧记录）
     */
    private function pushToUpstream(SmsSignature $signature, bool $force = false): SmsSignature
    {
        $review = $this->upstream->requestReview($signature, $force);

        if (($review['submitted'] ?? false) !== true) {
            return $signature;
        }

        $signature->forceFill($this->providerFields($review))->save();

        // 上游已有同名已通过签名（或上游即时通过）：直接落成可发送状态
        if (($review['provider_status'] ?? '') === SmsSignature::PROVIDER_STATUS_APPROVED) {
            $signature->forceFill([
                'status' => SmsSignature::STATUS_APPROVED,
                'reject_reason' => '',
                'reviewed_at' => now(),
                'reviewed_by' => null,
            ])->save();
        }

        return $signature->fresh() ?? $signature;
    }

    /**
     * 从上游回传结构里挑出可写入模型的字段。
     *
     * @param  array<string, mixed>  $review
     * @return array<string, mixed>
     */
    private function providerFields(array $review): array
    {
        $fields = [];

        foreach ([
            'provider_key',
            'provider_sign_id',
            'provider_sign_name',
            'provider_status',
            'provider_status_text',
            'provider_reason',
            'provider_submitted_at',
            'provider_synced_at',
        ] as $key) {
            if (array_key_exists($key, $review)) {
                $fields[$key] = $review[$key];
            }
        }

        return $fields;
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

            // 需要运营商审核的上游：待审/驳回/删除时不允许平台先放行，否则租户拿到
            // 一条运营商没通过的签名，发送时只会得到上游原始错误（而且很难定位）。
            // MC 云（售卖）代报备、无需运营商审核，平台审核即是唯一审核关口，不在这里拦。
            if (SmsSignature::providerNeedsCarrierReview((string) $signature->provider_key)
                && in_array((string) $signature->provider_status, [
                    SmsSignature::PROVIDER_STATUS_PENDING,
                    SmsSignature::PROVIDER_STATUS_REJECTED,
                    SmsSignature::PROVIDER_STATUS_DELETED,
                ], true)) {
                throw new BusinessException('该签名仍在运营商审核中或已被运营商驳回，请先同步运营商状态或让租户重新提交', 40900, 409);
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
            // 只有「提上游失败」的待审行可以删：它实际上没进上游审核队列，
            // 留着只会让租户盯着一条永远不会有结果的签名。
            if ((string) $signature->provider_status !== SmsSignature::PROVIDER_STATUS_FAILED) {
                throw new BusinessException('审核中的签名不能删除，请等待审核结果', 42200, 422);
            }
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

        // 长度过了才查黑名单：黑名单命中的文案比长度错误更有指导性，
        // 但空串/超长优先按格式报错，避免拿黑名单文案去解释格式问题。
        $this->blacklist->assertAllowed($normalized);
    }
}
