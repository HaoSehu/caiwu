<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Upstream\Contracts\ProvidesSmsSending;
use App\Support\SchemaMetadataCache;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Support\Carbon;

/**
 * 签名提审上游（MC 云）。
 *
 * 职责边界：
 * - **提审**：租户点「提交审核」时调用上游 `sms.apply_sign`，把签名送回上游；
 *   上游是否通过由上游说了算，平台只把结论回写本地；
 * - **同步**：拉取上游签名列表，按「上游 ID 优先、归一化名称兜底」匹配本地签名，
 *   回写 provider_status / provider_status_text / provider_reason，并把结论映射到本地状态：
 *   上游 approved → 本地 approved（可发送）；上游 rejected → 本地 rejected（带原因）；
 *   上游 deleted → 本地 offline。
 *
 * 三条必须守住的规则：
 * 1. **不重复提审**：上游已有同名且待审/已通过的签名时直接采用其结论，不再 POST，
 *    否则每点一次「提交」就在上游堆一条同名签名；
 * 2. **不猜上游结论**：拉不到列表就只保留本地状态，不把「请求失败」写成驳回；
 * 3. **离线/已下线是终态**：同步不得把 offline 改回 approved。
 *
 * 上游未配置（插件未安装/未启用）时全部方法安全降级：`requestReview()` 返回
 * `submitted=false`，`sync()` 返回 configured=false，调用方据此回落到平台人工审核，
 * 而不是让整条签名链路报错。
 */
class SmsSignatureUpstreamService
{
    public function __construct(
        private readonly PluginRuntimeRegistry $runtime,
    ) {}

    /**
     * 承接提审的上游插件 key（默认 mcloud）。
     */
    public function providerKey(): string
    {
        $key = trim((string) config('sms.signature.provider', 'mcloud'));

        return $key !== '' ? $key : 'mcloud';
    }

    public function isConfigured(?string $providerKey = null): bool
    {
        $plugin = $this->findPlugin($providerKey ?? $this->providerKey());

        return $plugin instanceof IntegrationPlugin && $plugin->isEnabled();
    }

    /**
     * 提交/重新提交上游审核。
     *
     * 返回结构固定包含 provider_* 字段，调用方直接合并进模型即可；
     * 上游不可用时返回 `['submitted' => false]`，不抛异常（走平台人工审核）。
     *
     * 上游调用失败时抛 502：本地已记录 `provider_status=failed` 与原因，
     * 租户可再次点「提交审核」重试，不会出现「点了没反应」。
     *
     * @param  bool  $forceResubmit  为 true 时即使上游已有同名签名也要提交（带 id 修改）：
     *                               修改通道类型/签名类型时名称不变，直接采用旧记录会丢掉变更。
     * @return array<string, mixed>
     */
    public function requestReview(SmsSignature $signature, bool $forceResubmit = false): array
    {
        $provider = $this->providerKey();

        if (! $this->isConfigured($provider)) {
            return ['submitted' => false];
        }

        $upstream = $this->fetchUpstreamSigns($provider);
        $matched = $upstream === null ? null : $this->matchUpstreamSign($signature, $upstream);

        // 上游已有同名待审/已通过签名：直接采用上游结论，避免重复提审。
        // 但「本地刚改过字段」时不能采用——那会把上游侧还停在旧信息的记录当成新结论。
        if (! $forceResubmit && $matched !== null && in_array((string) $matched['status'], [
            SmsSignature::PROVIDER_STATUS_PENDING,
            SmsSignature::PROVIDER_STATUS_APPROVED,
        ], true)) {
            return array_merge($this->adopt($provider, $matched), ['submitted' => true]);
        }

        $payload = [
            'name' => (string) $signature->normalized_name,
            'sign_type' => $this->resolveUpstreamSignType($signature),
            'remark' => $this->remarkFor($signature),
            // 带 id = 在上游修改该签名，而不是再建一条同名记录；
            // 已被删除的记录无法修改，只能新建。
            'id' => $this->remoteIdForResubmit($matched, $forceResubmit),
        ];

        // 网站签名的表单要求「站点地址」，平台侧统一取配置里的站点 URL。
        if (trim((string) config('sms.signature.site_url', '')) !== '') {
            $payload['url'] = trim((string) config('sms.signature.site_url', ''));
        }

        // 上游签名表单是按通道配置的：不指定通道时上游取「可用通道第一个」，
        // 默认通道漂移会让签名落到别的表单上被拒，因此显式下发改对通道。
        $channelId = $this->channelId();
        if ($channelId > 0) {
            $payload['channel_id'] = $channelId;
        }

        try {
            $response = $this->runtime->execute(PluginDomain::UPSTREAM, $provider, 'sms.apply_sign', $payload);
        } catch (\Throwable $exception) {
            $this->recordFailure($signature, $provider, $exception->getMessage());

            throw new BusinessException('签名提交上游失败：'.$exception->getMessage(), 50200, 502);
        }

        if (($response['success'] ?? false) !== true) {
            $message = (string) ($response['message'] ?? '上游未受理该签名');
            $this->recordFailure($signature, $provider, $message);

            throw new BusinessException('签名提交上游失败：'.$message, 50200, 502);
        }

        $data = is_array($response['data'] ?? null) ? $response['data'] : [];
        $now = Carbon::now();

        return [
            'submitted' => true,
            'provider_key' => $provider,
            'provider_sign_id' => trim((string) ($data['provider_sign_id'] ?? '')),
            'provider_sign_name' => mb_substr((string) $signature->normalized_name, 0, 64),
            'provider_status' => (string) ($data['provider_status'] ?? SmsSignature::PROVIDER_STATUS_PENDING),
            'provider_status_text' => (string) ($data['provider_status_text'] ?? ''),
            'provider_reason' => '',
            'provider_submitted_at' => $now,
            'provider_synced_at' => $now,
        ];
    }

    /**
     * 同步单个签名的上游状态。
     *
     * @return array{configured: bool, updated: bool, message: string}
     */
    public function syncSignature(SmsSignature $signature): array
    {
        $provider = $this->providerKey();

        if (! $this->isConfigured($provider)) {
            return ['configured' => false, 'updated' => false, 'message' => '上游短信插件未启用，仅能平台人工审核'];
        }

        $upstream = $this->fetchUpstreamSigns($provider);

        if ($upstream === null) {
            return ['configured' => true, 'updated' => false, 'message' => '拉取上游签名列表失败，请稍后重试'];
        }

        $matched = $this->matchUpstreamSign($signature, $upstream);

        if ($matched === null) {
            return ['configured' => true, 'updated' => false, 'message' => '运营商暂无该签名，请重新提交审核'];
        }

        $updated = $this->applyUpstreamSign($signature, $matched);

        return [
            'configured' => true,
            'updated' => $updated,
            'message' => $updated ? '已同步运营商审核状态' : '运营商审核状态无变化',
        ];
    }

    /**
     * 批量同步（租户维度或全平台），返回本次处理统计。
     *
     * @return array{configured: bool, checked: int, updated: int, message: string}
     */
    public function syncPending(?User $user = null, int $limit = 200): array
    {
        $provider = $this->providerKey();

        if (! $this->isConfigured($provider)) {
            return ['configured' => false, 'checked' => 0, 'updated' => 0, 'message' => '上游短信插件未启用，仅能平台人工审核'];
        }

        $upstream = $this->fetchUpstreamSigns($provider);

        if ($upstream === null) {
            return ['configured' => true, 'checked' => 0, 'updated' => 0, 'message' => '拉取上游签名列表失败，请稍后重试'];
        }

        $signatures = $this->pendingQuery($user)
            ->orderBy('id')
            ->limit(max(1, $limit))
            ->get();

        $updated = 0;

        foreach ($signatures as $signature) {
            $matched = $this->matchUpstreamSign($signature, $upstream);

            if ($matched === null) {
                continue;
            }

            if ($this->applyUpstreamSign($signature, $matched)) {
                $updated++;
            }
        }

        return [
            'configured' => true,
            'checked' => $signatures->count(),
            'updated' => $updated,
            'message' => sprintf('已同步 %d 条签名的运营商审核状态', $updated),
        ];
    }

    /**
     * 待同步集合：排除终态 offline，线上只处理「已有上游关联」或「平台待审」的行。
     *
     * 不把「本地 draft」也拉进来：草稿从未提审，上游不可能有结论。
     *
     * @return Builder<SmsSignature>
     */
    private function pendingQuery(?User $user)
    {
        $query = SmsSignature::query()
            ->where('status', '!=', SmsSignature::STATUS_OFFLINE)
            ->where(static function ($builder): void {
                $builder->where('provider_key', '!=', '')
                    ->orWhere('status', SmsSignature::STATUS_PENDING);
            });

        if ($user instanceof User) {
            $query->where('user_id', (int) $user->id);
        }

        return $query;
    }

    /**
     * 拉上游签名列表；失败返回 null（调用方据此保留本地状态）。
     *
     * @return list<array<string, mixed>>|null
     */
    private function fetchUpstreamSigns(string $provider): ?array
    {
        try {
            $response = $this->runtime->execute(PluginDomain::UPSTREAM, $provider, 'sms.fetch_signs');
        } catch (\Throwable) {
            return null;
        }

        if (($response['success'] ?? false) !== true) {
            return null;
        }

        $signs = $response['data']['signs'] ?? null;

        return is_array($signs) ? array_values(array_filter($signs, 'is_array')) : null;
    }

    /**
     * 匹配上游签名：上游 ID 优先，归一化名称兜底。
     *
     * @param  list<array<string, mixed>>  $signs
     * @return array<string, mixed>|null
     */
    public function matchUpstreamSign(SmsSignature $signature, array $signs): ?array
    {
        $remoteId = trim((string) $signature->provider_sign_id);

        if ($remoteId !== '') {
            foreach ($signs as $sign) {
                if (trim((string) ($sign['id'] ?? '')) === $remoteId) {
                    return $sign;
                }
            }
        }

        $name = SmsSignature::normalizeName((string) $signature->normalized_name);

        if ($name === '') {
            return null;
        }

        foreach ($signs as $sign) {
            if (SmsSignature::normalizeName((string) ($sign['name'] ?? '')) === $name) {
                return $sign;
            }
        }

        return null;
    }

    /**
     * 把上游结论写回本地；返回是否发生变更。
     *
     * 同步命令与管理端「同步上游」共用本方法：判定口径只能有一份，
     * 否则命令和按钮会得出不同的状态。
     *
     * @param  array<string, mixed>  $sign
     */
    public function applyUpstreamSign(SmsSignature $signature, array $sign): bool
    {
        $status = (string) ($sign['status'] ?? SmsSignature::PROVIDER_STATUS_PENDING);
        $reason = trim((string) ($sign['reason'] ?? ''));

        $updates = [
            'provider_key' => (string) ($signature->provider_key ?: $this->providerKey()),
            'provider_sign_id' => trim((string) ($sign['id'] ?? '')) ?: (string) $signature->provider_sign_id,
            'provider_sign_name' => (string) ($sign['name'] ?? '') ?: (string) $signature->provider_sign_name,
            'provider_status' => $status,
            'provider_status_text' => mb_substr((string) ($sign['status_text'] ?? ''), 0, 32),
            'provider_reason' => $status === SmsSignature::PROVIDER_STATUS_REJECTED ? mb_substr($reason, 0, 500) : '',
        ];

        $current = (string) $signature->status;

        // 已下线是终态：同步只能补上游信息，不能把它改回可发送
        if ($current !== SmsSignature::STATUS_OFFLINE) {
            switch ($status) {
                case SmsSignature::PROVIDER_STATUS_APPROVED:
                    // 平台管理员已人工驳回（reviewed_by 有值）时，上游通过不覆盖人工结论：
                    // 否则管理员驳回一次、下一次同步又把它放回可用集合。
                    if ($current === SmsSignature::STATUS_REJECTED && $signature->reviewed_by !== null) {
                        break;
                    }

                    $updates['status'] = SmsSignature::STATUS_APPROVED;
                    $updates['reject_reason'] = '';
                    $updates['reviewed_at'] = $signature->reviewed_at ?? Carbon::now();
                    $updates['reviewed_by'] = null;
                    break;

                case SmsSignature::PROVIDER_STATUS_REJECTED:
                    $updates['status'] = SmsSignature::STATUS_REJECTED;
                    $updates['reject_reason'] = mb_substr(
                        $reason !== '' ? $reason : '上游审核未通过',
                        0,
                        500
                    );
                    $updates['is_default'] = false;
                    break;

                case SmsSignature::PROVIDER_STATUS_DELETED:
                    $updates['status'] = SmsSignature::STATUS_OFFLINE;
                    $updates['reject_reason'] = '上游已删除该签名';
                    $updates['is_default'] = false;
                    break;

                default:
                    // 上游仍待审：本地若是 approved 说明结论比上游新，不回退
                    break;
            }
        }

        $dirty = false;

        foreach ($updates as $key => $value) {
            if ($this->normalizeComparable($signature->{$key}) !== $this->normalizeComparable($value)) {
                $dirty = true;
                break;
            }
        }

        if (! $dirty) {
            return false;
        }

        // 时间戳只在真有变化时刷新：否则每轮同步都会把全表刷一遍，
        // 「更新 N 条」也会永远等于「检查 N 条」。
        $updates['provider_synced_at'] = Carbon::now();

        $signature->forceFill($updates)->save();

        return true;
    }

    /**
     * 重新提交时的上游签名 ID：修改既有记录而不是再建一条。
     *
     * @param  array<string, mixed>|null  $matched
     */
    private function remoteIdForResubmit(?array $matched, bool $forceResubmit): int
    {
        if ($matched === null) {
            return 0;
        }

        $status = (string) ($matched['status'] ?? '');

        if ($status === SmsSignature::PROVIDER_STATUS_DELETED) {
            return 0;
        }

        // 驳回后重提一直是「修改」；主动改字段（force）时上游可能已通过/待审，同样要修改
        if ($forceResubmit || $status === SmsSignature::PROVIDER_STATUS_REJECTED) {
            return (int) ($matched['id'] ?? 0);
        }

        return 0;
    }

    /**
     * 上游已有结论时的回传结构。
     *
     * @param  array<string, mixed>  $sign
     * @return array<string, mixed>
     */
    private function adopt(string $provider, array $sign): array
    {
        $now = Carbon::now();

        return [
            'provider_key' => $provider,
            'provider_sign_id' => trim((string) ($sign['id'] ?? '')),
            'provider_sign_name' => mb_substr((string) ($sign['name'] ?? ''), 0, 64),
            'provider_status' => (string) ($sign['status'] ?? SmsSignature::PROVIDER_STATUS_PENDING),
            'provider_status_text' => (string) ($sign['status_text'] ?? ''),
            'provider_reason' => (string) ($sign['status'] ?? '') === SmsSignature::PROVIDER_STATUS_REJECTED
                ? mb_substr((string) ($sign['reason'] ?? ''), 0, 500)
                : '',
            'provider_submitted_at' => $now,
            'provider_synced_at' => $now,
        ];
    }

    private function recordFailure(SmsSignature $signature, string $provider, string $message): void
    {
        $signature->forceFill([
            'provider_key' => $provider,
            'provider_status' => SmsSignature::PROVIDER_STATUS_FAILED,
            'provider_status_text' => '提交失败',
            'provider_reason' => mb_substr(trim($message), 0, 500),
            'provider_synced_at' => Carbon::now(),
        ])->save();
    }

    /**
     * 上游报备通道 ID：0 表示不传，交给上游默认通道。
     *
     * 上游按通道配置签名申请表单，默认通道漂移会直接导致提审被拒，
     * 所以平台侧把要落到的通道固定成配置项，而不是依赖上游的「第一个可用通道」。
     */
    private function channelId(): int
    {
        return max(0, (int) config('sms.signature.channel_id', 0));
    }

    /**
     * 提审用的上游签名类型。
     *
     * 平台两个维度并存：「短信通道」= 个人/企业（报备主体），「签名类型」= APP/网站/其他。
     * 上游的签名表单按通道配置枚举，通道 #1 只收 `website`，所以平台选了网站签名
     * 且配置了站点地址时按 website 提交，其余仍按主体类型提交。
     */
    private function resolveUpstreamSignType(SmsSignature $signature): string
    {
        if (
            trim((string) $signature->sign_type) === SmsSignature::SIGN_TYPE_WEBSITE
            && trim((string) config('sms.signature.site_url', '')) !== ''
        ) {
            return 'website';
        }

        return $this->mapSignType($signature);
    }

    /**
     * 平台侧「通道类型」是个人/企业，正好对应上游的报备主体；缺失时报 other。
     */
    private function mapSignType(SmsSignature $signature): string
    {
        $channelType = trim((string) $signature->channel_type);

        return in_array($channelType, [
            SmsSignature::CHANNEL_PERSONAL,
            SmsSignature::CHANNEL_ENTERPRISE,
        ], true) ? $channelType : SmsSignature::SIGN_TYPE_OTHER;
    }

    /**
     * 申请说明是上游必填项。租户没填时补一句通用说明，而不是让提交失败。
     */
    private function remarkFor(SmsSignature $signature): string
    {
        $remark = trim((string) $signature->remark);

        if ($remark !== '') {
            return mb_substr($remark, 0, 255);
        }

        $scene = SmsSignature::signTypeLabel((string) $signature->sign_type);

        return $scene !== '' ? '用于'.$scene.'类业务的短信通知' : '用于业务短信通知';
    }

    private function findPlugin(string $providerKey): ?IntegrationPlugin
    {
        if ($providerKey === '' || ! SchemaMetadataCache::hasTable('integration_plugins')) {
            return null;
        }

        $plugin = IntegrationPlugin::query()
            ->where('domain', PluginDomain::UPSTREAM)
            ->where(static function ($query) use ($providerKey): void {
                $query->where('plugin_key', $providerKey)->orWhere('slug', $providerKey);
            })
            ->orderByDesc('status')
            ->orderBy('id')
            ->first();

        if (! $plugin instanceof IntegrationPlugin) {
            return null;
        }

        // 能力是硬条件：没声明售卖短信能力的插件即使 key 撞上也不能承接提审
        $capabilities = is_array($plugin->capabilities_json) ? $plugin->capabilities_json : [];

        return in_array(ProvidesSmsSending::class, $capabilities, true) ? $plugin : null;
    }

    private function normalizeComparable(mixed $value): string
    {
        if ($value instanceof Carbon) {
            return $value->toDateTimeString();
        }

        return $value === null ? '' : (string) $value;
    }
}
