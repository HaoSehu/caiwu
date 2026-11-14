<?php

declare(strict_types=1);

namespace App\Console\Commands;

use App\Models\IntegrationPlugin;
use App\Models\SmsSignature;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Sms\SmsSignatureUpstreamService;
use App\Services\System\OperationLogService;
use Illuminate\Console\Command;

/**
 * 从短信插件同步签名信息（售卖链路的前置缺口）。
 *
 * 背景（2026-11 更新）：MC 云已提供「提交签名」接口，租户提交签名时平台会直传上游
 * 审核（见 `SmsSignatureUpstreamService`）。本命令把上游的审核结论同步回本地：
 * - 上游 approved → 本地 approved，并回填 provider_sign_id / provider_sign_name；
 * - 上游 rejected → 本地 rejected，驳回原因取上游 reason；
 * - 上游 deleted → 本地 offline；
 * - 上游 pending → 只记录上游状态，不改变本地可用性。
 *
 * 匹配规则：上游 ID 优先，归一化名称兜底。只处理本地已有签名，不凭空创建——
 * 签名主体由租户提交、上游审核，这条链路不能被同步命令绕过。
 *
 * 默认 dry-run，显式 --execute 才写库，与 `plugins:backfill-source-hash` 同口径。
 */
class SmsSyncSignaturesCommand extends Command
{
    protected $signature = 'sms:sync-signatures
        {--plugin= : 从哪个短信插件拉取签名（slug 或 key），留空取 sms.signature.provider}
        {--user= : 只同步指定租户（user id），留空表示全部}
        {--execute : 实际写入本地签名状态（默认仅比对）}
        {--scheduled : 定时模式：插件未启用时静默成功，避免每分钟报错}
        {--json : 以 JSON 输出结果}';

    protected $description = '从短信插件同步签名审核状态（默认 dry-run）';

    public function handle(
        PluginRuntimeRegistry $runtime,
        SmsSignatureUpstreamService $upstreamService,
        OperationLogService $operationLogs,
    ): int {
        $pluginKey = trim((string) $this->option('plugin'));
        $execute = (bool) $this->option('execute');
        $scheduled = (bool) $this->option('scheduled');
        $onlyUser = (int) ($this->option('user') ?? 0);

        if ($pluginKey === '') {
            $pluginKey = trim((string) config('sms.signature.provider', 'mcloud'));
        }

        if ($pluginKey === '') {
            $this->error('请通过 --plugin 指定短信插件。');

            return self::FAILURE;
        }

        // 上游可能是 sms 域驱动（stay33/aliyun），也可能是 upstream 域的售卖上游
        // （mcloud）。动作名一样，但 runtime 必须按插件真实所属域调用，这里不猜域。
        $plugin = IntegrationPlugin::query()
            ->whereIn('domain', [PluginDomain::SMS, PluginDomain::UPSTREAM])
            ->where(static function ($query) use ($pluginKey): void {
                $query->where('slug', $pluginKey)->orWhere('plugin_key', $pluginKey);
            })
            // 同 slug 在两域并存时优先已启用的那条，避免停在旧域停用行上报错
            ->orderByDesc('status')
            ->orderBy('id')
            ->first();

        if (! $plugin instanceof IntegrationPlugin || ! $plugin->isEnabled()) {
            // 定时模式下这是常态（上游账号还没开通），不该每分钟记一次命令失败
            if ($scheduled) {
                $this->info(sprintf('短信插件 %s 未安装或未启用，跳过本轮同步。', $pluginKey));

                return self::SUCCESS;
            }

            $this->error(sprintf('短信插件 %s 未安装或未启用。', $pluginKey));

            return self::FAILURE;
        }

        try {
            $response = $runtime->execute((string) $plugin->domain, $pluginKey, 'sms.fetch_signs');
        } catch (\Throwable $exception) {
            $this->error('拉取上游签名失败：'.$exception->getMessage());

            return self::FAILURE;
        }

        if (($response['success'] ?? false) !== true) {
            $this->error('上游未返回签名列表：'.(string) ($response['message'] ?? ''));

            return self::FAILURE;
        }

        $signs = is_array($response['data']['signs'] ?? null) ? $response['data']['signs'] : [];

        if ($signs === []) {
            $this->info('上游未返回任何签名，本轮无需同步。');

            return self::SUCCESS;
        }

        $query = SmsSignature::query()
            ->where('status', '!=', SmsSignature::STATUS_OFFLINE)
            ->when($onlyUser > 0, static fn ($builder) => $builder->where('user_id', $onlyUser))
            ->orderBy('id');

        $rows = [];
        $updated = 0;

        foreach ($query->get() as $signature) {
            $match = $upstreamService->matchUpstreamSign($signature, $signs);

            // 上游没有对应签名：保持本地原状，等租户提交后再同步
            if ($match === null) {
                continue;
            }

            $fromStatus = (string) $signature->provider_status;
            $toStatus = (string) ($match['status'] ?? '');
            $fromId = (string) $signature->provider_sign_id;
            $toId = trim((string) ($match['id'] ?? ''));

            if ($fromStatus === $toStatus && $fromId === $toId) {
                continue;
            }

            $rows[] = [
                'signature_id' => (int) $signature->id,
                'user_id' => (int) $signature->user_id,
                'name' => (string) $signature->normalized_name,
                'from' => $fromStatus !== '' ? $fromStatus : '未提交',
                'to' => $toStatus,
                'provider_id' => $toId,
            ];

            if (! $execute) {
                continue;
            }

            if (! $upstreamService->applyUpstreamSign($signature, $match)) {
                continue;
            }

            $updated++;

            $operationLogs->write(
                userId: (int) $signature->user_id,
                userType: 'client',
                action: 'sms.signature.sync',
                module: 'sms_signature',
                targetId: (int) $signature->id,
                detail: [
                    'plugin' => $pluginKey,
                    'provider_status' => $toStatus,
                    'provider_sign_id' => $toId,
                ],
            );
        }

        $payload = [
            'plugin' => $pluginKey,
            'executed' => $execute,
            'upstream_signs' => count($signs),
            'matched' => count($rows),
            'updated' => $updated,
            'changes' => $rows,
        ];

        if ((bool) $this->option('json')) {
            $this->line((string) json_encode($payload, JSON_UNESCAPED_UNICODE | JSON_PRETTY_PRINT));

            return self::SUCCESS;
        }

        if ($rows === []) {
            $this->info(sprintf(
                '上游签名 %d 条，本地无需同步（%s）。',
                count($signs),
                $execute ? '已执行写入' : 'dry-run'
            ));

            return self::SUCCESS;
        }

        $this->table(
            ['签名 ID', '租户', '名称', '原上游状态', '新上游状态', '上游签名 ID'],
            array_map(static fn (array $row): array => [
                $row['signature_id'],
                $row['user_id'],
                $row['name'],
                $row['from'],
                $row['to'],
                $row['provider_id'] !== '' ? $row['provider_id'] : '—',
            ], $rows)
        );

        if (! $execute) {
            $this->warn(sprintf('dry-run：以上 %d 条待同步，加 --execute 才会写入。', count($rows)));
        } else {
            $this->info(sprintf('已同步 %d 条签名的上游状态。', $updated));
        }

        return self::SUCCESS;
    }
}
