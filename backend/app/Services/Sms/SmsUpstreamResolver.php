<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Services\Integrations\Plugins\Adapters\PluginUpstreamSmsDriver;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginManifest;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Integrations\Plugins\PluginScanner;
use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Upstream\Contracts\ProvidesSmsSending;
use App\Support\SchemaMetadataCache;

/**
 * 售卖链路的短信上游解析：按通道 provider_key 找到能承接发送的上游插件。
 *
 * 与 {@see SmsDriverManager} 的分工是本模块最核心的边界：
 * - `SmsDriverManager` 服务**平台自身通知短信**，全局唯一驱动位，来自 `sms` 域；
 * - 本解析器服务**对外售卖的短信**，按通道取上游，来自 `upstream` 域且声明了
 *   {@see ProvidesSmsSending} 的插件。
 *
 * 因此「启用售卖上游」不再等于「平台通知短信被换掉」，也不再受 sms 域
 * 单启用约束（`sms` 是单启用域，`upstream` 不是）。
 */
final class SmsUpstreamResolver
{
    /**
     * 显式注册的上游，键为 provider_key。
     *
     * 与 `SmsDriverManager::register()` 同一口径：让测试与运维脚本能直接注入
     * 真实的或替身的上游实现，不必伪造插件行、清单文件与包摘要。
     * 生产装配不会注册任何条目——所有上游都从插件注册表解析。
     *
     * @var array<string, SmsUpstreamSender>
     */
    private array $registered = [];

    /**
     * 请求/进程内解析缓存：键为 provider_key，值为适配器或 null（解析失败）。
     *
     * 一个批次只会解析一次，但管理端通道列表会逐条解析；缓存避免同一次请求
     * 反复查插件表与 require 清单。
     *
     * @var array<string, SmsUpstreamSender|null>
     */
    private array $resolved = [];

    public function __construct(
        private readonly PluginRuntimeRegistry $runtime,
        private readonly PluginScanner $scanner,
    ) {}

    public function register(SmsUpstreamSender $sender): void
    {
        $key = trim($sender->key());

        if ($key === '') {
            throw new \InvalidArgumentException('售卖上游 key 不能为空');
        }

        $this->registered[$key] = $sender;
        unset($this->resolved[$key]);
    }

    /**
     * 解析指定上游；不存在或未声明售卖能力时返回 null（调用方决定如何报错）。
     */
    public function resolve(?string $providerKey): ?SmsUpstreamSender
    {
        $key = trim((string) $providerKey);

        if ($key === '') {
            return null;
        }

        if (array_key_exists($key, $this->resolved)) {
            return $this->resolved[$key];
        }

        return $this->resolved[$key] = $this->doResolve($key);
    }

    /**
     * 解析并断言可用；不可用时抛 42207（与通道不可用同一业务码口径）。
     */
    public function require(?string $providerKey): SmsUpstreamSender
    {
        $sender = $this->resolve($providerKey);

        if ($sender !== null) {
            return $sender;
        }

        $key = trim((string) $providerKey);

        throw new BusinessException(
            $key === ''
                ? '未指定短信发送上游'
                : "短信上游 [{$key}] 不可用：插件未安装、未启用或未声明短信发送能力",
            42207,
            422,
        );
    }

    /**
     * 该 provider_key 是否可能成为售卖上游（供通道编辑时校验）。
     *
     * 只要求「已安装且声明了短信发送能力」，不要求已启用：运营常常先建通道、
     * 再逐步启用插件；把「未启用」挡在表单外会让配置顺序变成硬约束。
     */
    public function isKnownProvider(string $providerKey): bool
    {
        $key = trim($providerKey);

        if ($key === '') {
            return false;
        }

        if (isset($this->registered[$key])) {
            return true;
        }

        $plugin = $this->findPlugin($key);

        return $plugin instanceof IntegrationPlugin && $this->declaresSmsSending($plugin);
    }

    /**
     * 该 provider_key 当前是否真的能发：已安装、已启用、且能解析出适配器。
     *
     * 路由匹配与用户可选通道用它——跳过不可用的上游，让其它通道继续工作，
     * 而不是一条停用的通道让整批发不出去。
     */
    public function isAvailable(string $providerKey): bool
    {
        return $this->resolve($providerKey) !== null;
    }

    private function doResolve(string $key): ?SmsUpstreamSender
    {
        // 显式注册的替身/内置发送器优先：测试与运维脚本可直接注入，
        // 不必伪造插件行、清单文件与包摘要。生产环境不会注册任何东西。
        $registered = $this->registered[$key] ?? null;
        if ($registered instanceof SmsUpstreamSender) {
            return $registered;
        }

        $plugin = $this->findPlugin($key);

        if (! $plugin instanceof IntegrationPlugin || ! $plugin->isEnabled()) {
            return null;
        }

        if (! $this->declaresSmsSending($plugin)) {
            return null;
        }

        $manifest = $this->manifestFor($plugin);

        if (! $manifest instanceof PluginManifest) {
            return null;
        }

        // 未声明能力的插件即使落库快照陈旧也拒绝；清单是权威，
        // 但落库快照在清单缺失时兜底（沿用 MessageChannelCapabilityResolver 的口径）。
        if (! in_array(ProvidesSmsSending::class, $manifest->capabilities, true)) {
            return null;
        }

        return new PluginUpstreamSmsDriver($this->runtime, $manifest);
    }

    private function findPlugin(string $providerKey): ?IntegrationPlugin
    {
        if (! SchemaMetadataCache::hasTable('integration_plugins')) {
            return null;
        }

        return IntegrationPlugin::query()
            ->where('domain', PluginDomain::UPSTREAM)
            ->where(static function ($query) use ($providerKey): void {
                $query->where('plugin_key', $providerKey)->orWhere('slug', $providerKey);
            })
            ->orderByDesc('status')
            ->orderBy('id')
            ->first();
    }

    private function declaresSmsSending(IntegrationPlugin $plugin): bool
    {
        $capabilities = is_array($plugin->capabilities_json) ? $plugin->capabilities_json : [];

        return in_array(ProvidesSmsSending::class, $capabilities, true);
    }

    private function manifestFor(IntegrationPlugin $plugin): ?PluginManifest
    {
        try {
            return $this->scanner->find(PluginDomain::UPSTREAM, (string) $plugin->slug);
        } catch (\Throwable) {
            return null;
        }
    }
}
