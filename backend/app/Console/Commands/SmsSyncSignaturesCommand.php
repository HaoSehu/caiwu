<?php

declare(strict_types=1);

namespace App\Console\Commands;

use App\Models\IntegrationPlugin;
use App\Models\SmsSignature;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\System\OperationLogService;
use Illuminate\Console\Command;

/**
 * 从短信插件同步签名 ID（售卖链路的前置缺口）。
 *
 * 背景：`SmsSignature::isSendable()` 要求 `provider_sign_id` 非空——上游只提供
 * 签名查询、没有创建/提审 API，所以平台审核通过的签名必须回填上游 ID 才能发送。
 * 在这之前，三个短信插件都实现了 `sms.fetch_signs`，但**平台侧没有任何调用方**，
 * 运营只能手工抄 ID，这是上线当天就会卡住售卖的缺口。
 *
 * 生产者可能是 sms 域驱动（stay33/aliyun），也可能是 upstream 域的售卖上游
 * （mcloud），所以插件按 (sms|upstream) 两域查找，再按它真实所属域执行动作。
 *
 * 匹配规则：按归一化名称（去【】〖〗与空白）在租户已存在的签名里找。
 * 只回填**已有签名**的上游 ID，不凭空创建本地签名——签名主体由租户提交、
 * 平台审核，这条链路不能被同步命令绕过。
 *
 * 默认 dry-run，显式 --execute 才写库，与 `plugins:backfill-source-hash` 同口径。
 */
class SmsSyncSignaturesCommand extends Command
{
    protected $signature = 'sms:sync-signatures
        {--plugin=mcloud : 从哪个短信插件拉取签名（slug 或 key）}
        {--user= : 只同步指定租户（user id），留空表示全部}
        {--execute : 实际写入 provider_sign_id（默认仅比对）}
        {--json : 以 JSON 输出结果}';

    protected $description = '从短信插件同步签名 ID 到本地签名（默认 dry-run）';

    public function handle(
        PluginRuntimeRegistry $runtime,
        OperationLogService $operationLogs,
    ): int {
        $pluginKey = trim((string) $this->option('plugin'));
        $execute = (bool) $this->option('execute');
        $onlyUser = (int) ($this->option('user') ?? 0);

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

        $upstream = is_array($response['data']['signs'] ?? null) ? $response['data']['signs'] : [];

        // 归一化名称 => 上游签名（只取已通过的：未通过的 ID 回填了也发不出去）
        $approved = [];
        foreach ($upstream as $sign) {
            if (! is_array($sign)) {
                continue;
            }

            if ((string) ($sign['status'] ?? '') !== 'approved') {
                continue;
            }

            $name = SmsSignature::normalizeName((string) ($sign['name'] ?? ''));
            $id = trim((string) ($sign['id'] ?? ''));

            if ($name === '' || $id === '') {
                continue;
            }

            $approved[$name] = $id;
        }

        $query = SmsSignature::query()
            ->when($onlyUser > 0, static fn ($builder) => $builder->where('user_id', $onlyUser))
            ->orderBy('id');

        $rows = [];

        foreach ($query->get() as $signature) {
            $name = (string) $signature->normalized_name;
            $upstreamId = $approved[$name] ?? '';

            // 只处理「本地可用但缺上游 ID」的签名；其余状态交由人工审核流程
            if ($upstreamId === '') {
                continue;
            }

            if ((string) $signature->provider_sign_id === $upstreamId) {
                $this->line(sprintf('  跳过 #%d %s（已是 %s）', (int) $signature->id, $name, $upstreamId));

                continue;
            }

            $rows[] = [
                'signature_id' => (int) $signature->id,
                'user_id' => (int) $signature->user_id,
                'name' => $name,
                'from' => (string) $signature->provider_sign_id,
                'to' => $upstreamId,
            ];

            if (! $execute) {
                continue;
            }

            $signature->forceFill([
                'provider_sign_id' => mb_substr($upstreamId, 0, 120),
                'provider_sign_name' => mb_substr((string) ($signature->name ?: $name), 0, 64),
            ])->save();

            $operationLogs->write(
                userId: (int) $signature->user_id,
                userType: 'client',
                action: 'sms.signature.sync',
                module: 'sms_signature',
                targetId: (int) $signature->id,
                detail: [
                    'plugin' => $pluginKey,
                    'from' => (string) $signature->getOriginal('provider_sign_id'),
                    'to' => $upstreamId,
                ],
            );
        }

        $payload = [
            'plugin' => $pluginKey,
            'executed' => $execute,
            'upstream_approved' => count($approved),
            'matched' => count($rows),
            'changes' => $rows,
        ];

        if ((bool) $this->option('json')) {
            $this->line((string) json_encode($payload, JSON_UNESCAPED_UNICODE | JSON_PRETTY_PRINT));

            return self::SUCCESS;
        }

        if ($rows === []) {
            $this->info(sprintf(
                '上游已通过签名 %d 个，本地无需回填（%s）。',
                count($approved),
                $execute ? '已执行写入' : 'dry-run'
            ));

            return self::SUCCESS;
        }

        $this->table(
            ['签名 ID', '租户', '名称', '原上游 ID', '新上游 ID'],
            array_map(static fn (array $row): array => [
                $row['signature_id'],
                $row['user_id'],
                $row['name'],
                $row['from'] !== '' ? $row['from'] : '—',
                $row['to'],
            ], $rows)
        );

        if (! $execute) {
            $this->warn(sprintf('dry-run：以上 %d 条待回填，加 --execute 才会写入。', count($rows)));
        } else {
            $this->info(sprintf('已回填 %d 条签名的上游 ID。', count($rows)));
        }

        return self::SUCCESS;
    }
}
