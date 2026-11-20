<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Support\SchemaMetadataCache;
use App\Support\SmsProviderReview;
use Illuminate\Support\Carbon;

/**
 * 模板提审运营商（MC 云）。
 *
 * 与签名提审同构，职责边界也一样：
 * - **提审**：租户点「提交审核」→ 插件 `sms.apply_template`（mcloud 翻成 POST /sms/templates）；
 * - **回查**：插件 `sms.fetch_templates`（GET /sms/templates）→ 按「上游 ID 优先、名称兜底」
 *   匹配 → 回写运营商状态；approved → 本地 approved，rejected → rejected，deleted → offline。
 *
 * 三条纪律：
 * 1. **不重复提审**：上游已有同名且待审/已通过的模板时直接采用其结论；
 * 2. **不猜结论**：拉不到列表就保留本地状态，不把「请求失败」写成驳回；
 * 3. **offline 是终态**：同步不得把已下线的模板改回可发送。
 *
 * 上游未配置（插件未安装/未启用）时安全降级：`push()` 只把本地置 pending，
 * 交给平台人工审核，不让提审链路报错。
 */
class SmsTemplateUpstreamService
{
    public function __construct(
        private readonly PluginRuntimeRegistry $runtime,
    ) {}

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
     * 提交/重新提交运营商审核，并把回传字段落库。
     *
     * 上游调用失败时：本地记 `provider_status=failed` 与原因，然后抛 502——
     * 租户能看到原因并重试，不会出现「点了没反应」。
     */
    public function push(SmsTemplate $template): SmsTemplate
    {
        $provider = $this->providerKey();

        if (! $this->isConfigured($provider)) {
            return $template;
        }

        $upstream = $this->fetchUpstreamTemplates($provider);
        $matched = $upstream === null ? null : $this->matchUpstreamTemplate($template, $upstream);

        if ($matched !== null && in_array((string) ($matched['status'] ?? ''), [
            SmsProviderReview::STATUS_PENDING,
            SmsProviderReview::STATUS_APPROVED,
        ], true)) {
            $this->applyUpstreamTemplate($template, $matched);

            return $template->fresh() ?? $template;
        }

        $payload = [
            'name' => (string) $template->name,
            'scene' => (string) $template->scene,
            'content' => (string) $template->content,
            'remark' => (string) $template->remark,
            // 带 id = 在上游修改既有模板，避免同名模板在上游堆出多条
            'id' => (int) ($matched['id'] ?? 0) > 0 ? (int) $matched['id'] : 0,
        ];

        try {
            $response = $this->runtime->execute(PluginDomain::UPSTREAM, $provider, 'sms.apply_template', $payload);
        } catch (\Throwable $exception) {
            $this->recordFailure($template, $provider, $exception->getMessage());

            throw new BusinessException('模板提交运营商失败：'.$exception->getMessage(), 50200, 502);
        }

        if (($response['success'] ?? false) !== true) {
            $message = (string) ($response['message'] ?? '运营商未受理该模板');
            $this->recordFailure($template, $provider, $message);

            throw new BusinessException('模板提交运营商失败：'.$message, 50200, 502);
        }

        $data = is_array($response['data'] ?? null) ? $response['data'] : [];
        $now = Carbon::now();
        $status = (string) ($data['provider_status'] ?? SmsProviderReview::STATUS_PENDING);

        $template->forceFill([
            'provider_key' => $provider,
            'provider_template_id' => mb_substr(trim((string) ($data['provider_template_id'] ?? '')), 0, 120),
            'provider_status' => $status,
            'provider_status_text' => mb_substr((string) ($data['provider_status_text'] ?? ''), 0, 32),
            'provider_reason' => '',
            'provider_submitted_at' => $now,
            'provider_synced_at' => $now,
        ])->save();

        // 运营商即时通过：直接落成可发送状态（与签名同口径）
        if ($status === SmsProviderReview::STATUS_APPROVED) {
            $template->forceFill([
                'status' => SmsTemplate::STATUS_APPROVED,
                'reject_reason' => '',
                'reviewed_at' => now(),
                'reviewed_by' => null,
            ])->save();
        }

        return $template->fresh() ?? $template;
    }

    /**
     * @return array{configured: bool, updated: bool, message: string}
     */
    public function syncTemplate(SmsTemplate $template): array
    {
        $provider = $this->providerKey();

        if (! $this->isConfigured($provider)) {
            return ['configured' => false, 'updated' => false, 'message' => '上游短信插件未启用，仅能平台人工审核'];
        }

        $upstream = $this->fetchUpstreamTemplates($provider);

        if ($upstream === null) {
            return ['configured' => true, 'updated' => false, 'message' => '拉取运营商模板列表失败，请稍后重试'];
        }

        $matched = $this->matchUpstreamTemplate($template, $upstream);

        if ($matched === null) {
            return ['configured' => true, 'updated' => false, 'message' => '运营商暂无该模板，请重新提交审核'];
        }

        $updated = $this->applyUpstreamTemplate($template, $matched);

        return [
            'configured' => true,
            'updated' => $updated,
            'message' => $updated ? '已同步运营商审核状态' : '运营商审核状态无变化',
        ];
    }

    /**
     * @return array{configured: bool, checked: int, updated: int, message: string}
     */
    public function syncAll(?User $user = null, int $limit = 200): array
    {
        $provider = $this->providerKey();

        if (! $this->isConfigured($provider)) {
            return ['configured' => false, 'checked' => 0, 'updated' => 0, 'message' => '上游短信插件未启用，仅能平台人工审核'];
        }

        $upstream = $this->fetchUpstreamTemplates($provider);

        if ($upstream === null) {
            return ['configured' => true, 'checked' => 0, 'updated' => 0, 'message' => '拉取运营商模板列表失败，请稍后重试'];
        }

        $query = SmsTemplate::query()
            ->where('is_platform', false)
            ->where('status', '!=', SmsTemplate::STATUS_OFFLINE)
            ->where(static function ($builder): void {
                $builder->where('provider_key', '!=', '')
                    ->orWhere('status', SmsTemplate::STATUS_PENDING);
            })
            ->orderBy('id')
            ->limit(max(1, $limit));

        if ($user instanceof User) {
            $query->where('user_id', (int) $user->id);
        }

        $templates = $query->get();
        $updated = 0;

        foreach ($templates as $template) {
            $matched = $this->matchUpstreamTemplate($template, $upstream);

            if ($matched === null) {
                continue;
            }

            if ($this->applyUpstreamTemplate($template, $matched)) {
                $updated++;
            }
        }

        return [
            'configured' => true,
            'checked' => $templates->count(),
            'updated' => $updated,
            'message' => sprintf('已同步 %d 条模板的运营商审核状态', $updated),
        ];
    }

    /**
     * 把运营商结论写回本地；返回是否发生变更。
     *
     * @param  array<string, mixed>  $remote
     */
    public function applyUpstreamTemplate(SmsTemplate $template, array $remote): bool
    {
        $status = (string) ($remote['status'] ?? SmsProviderReview::STATUS_PENDING);
        $reason = trim((string) ($remote['reason'] ?? ''));

        $updates = [
            'provider_key' => (string) ($template->provider_key ?: $this->providerKey()),
            'provider_template_id' => trim((string) ($remote['id'] ?? '')) ?: (string) $template->provider_template_id,
            'provider_status' => $status,
            'provider_status_text' => mb_substr((string) ($remote['status_text'] ?? ''), 0, 32),
            'provider_reason' => $status === SmsProviderReview::STATUS_REJECTED ? mb_substr($reason, 0, 500) : '',
        ];

        $current = (string) $template->status;

        if ($current !== SmsTemplate::STATUS_OFFLINE) {
            switch ($status) {
                case SmsProviderReview::STATUS_APPROVED:
                    if ($current === SmsTemplate::STATUS_REJECTED && $template->reviewed_by !== null) {
                        // 平台已人工驳回：运营商通过不覆盖人工结论
                        break;
                    }

                    $updates['status'] = SmsTemplate::STATUS_APPROVED;
                    $updates['reject_reason'] = '';
                    $updates['reviewed_at'] = $template->reviewed_at ?? Carbon::now();
                    $updates['reviewed_by'] = null;
                    break;

                case SmsProviderReview::STATUS_REJECTED:
                    $updates['status'] = SmsTemplate::STATUS_REJECTED;
                    $updates['reject_reason'] = mb_substr(
                        $reason !== '' ? $reason : '运营商审核未通过',
                        0,
                        500
                    );
                    break;

                case SmsProviderReview::STATUS_DELETED:
                    $updates['status'] = SmsTemplate::STATUS_OFFLINE;
                    $updates['reject_reason'] = '运营商已删除该模板';
                    break;

                default:
                    // 运营商仍待审：本地若是 approved 说明结论比运营商新，不回退
                    break;
            }
        }

        $dirty = false;
        foreach ($updates as $key => $value) {
            if ($this->normalizeComparable($template->{$key}) !== $this->normalizeComparable($value)) {
                $dirty = true;
                break;
            }
        }

        if (! $dirty) {
            return false;
        }

        $updates['provider_synced_at'] = Carbon::now();
        $template->forceFill($updates)->save();

        return true;
    }

    /**
     * @return list<array<string, mixed>>|null
     */
    private function fetchUpstreamTemplates(string $provider): ?array
    {
        try {
            $response = $this->runtime->execute(PluginDomain::UPSTREAM, $provider, 'sms.fetch_templates');
        } catch (\Throwable) {
            return null;
        }

        if (($response['success'] ?? false) !== true) {
            return null;
        }

        $list = $response['data']['templates'] ?? null;

        return is_array($list) ? array_values(array_filter($list, 'is_array')) : null;
    }

    /**
     * 匹配运营商模板：上游 ID 优先，名称（归一后）兜底。
     *
     * @param  list<array<string, mixed>>  $remotes
     * @return array<string, mixed>|null
     */
    private function matchUpstreamTemplate(SmsTemplate $template, array $remotes): ?array
    {
        $remoteId = trim((string) $template->provider_template_id);

        if ($remoteId !== '') {
            foreach ($remotes as $remote) {
                if (trim((string) ($remote['id'] ?? '')) === $remoteId) {
                    return $remote;
                }
            }
        }

        $name = trim((string) $template->name);

        if ($name === '') {
            return null;
        }

        foreach ($remotes as $remote) {
            if (trim((string) ($remote['name'] ?? '')) === $name) {
                return $remote;
            }
        }

        return null;
    }

    private function recordFailure(SmsTemplate $template, string $provider, string $reason): void
    {
        $template->forceFill([
            'provider_key' => $provider,
            'provider_status' => SmsProviderReview::STATUS_FAILED,
            'provider_status_text' => '',
            'provider_reason' => mb_substr($reason, 0, 500),
            'provider_synced_at' => Carbon::now(),
        ])->save();
    }

    private function normalizeComparable(mixed $value): string
    {
        if ($value instanceof \DateTimeInterface) {
            return $value->format('Y-m-d H:i:s');
        }

        return trim((string) $value);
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

        return $plugin instanceof IntegrationPlugin ? $plugin : null;
    }
}
