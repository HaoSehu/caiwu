<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Services\Integrations\Plugins\IntegrationDriverBindingResolver;
use App\Services\Integrations\Plugins\IntegrationPluginService;
use App\Services\Integrations\Plugins\PluginConfigRepository;
use App\Services\Integrations\Plugins\PluginInstaller;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Integrations\Plugins\PluginScanner;
use App\Services\Upstream\Contracts\ProvidesProvisioning;
use App\Support\CacheKey;
use Caiwu\Plugins\Certification\BaiduFace\Logic\BaiduFaceClient;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\Cache;
use Illuminate\Support\Facades\DB;
use Tests\TestCase;

class PluginLifecycleCorePathTest extends TestCase
{
    use DatabaseTransactions;

    public function test_config_secret_roundtrip_and_empty_submit_preserves_old_secret(): void
    {
        $installer = app(PluginInstaller::class);
        $scanner = app(PluginScanner::class);
        $repository = app(PluginConfigRepository::class);

        $plugin = $installer->install('payment', 'demo_pay', allowDemo: true);
        $manifest = $scanner->requireManifest('payment', 'demo_pay');

        $repository->save($plugin, $manifest, ['merchant_id' => 'm-001', 'secret_key' => 's3cret']);

        // 解密口径能拿到密钥，展示口径只回 presence 不回明文。
        $resolved = $repository->resolvedConfig($plugin->fresh() ?? $plugin);
        $this->assertSame('m-001', $resolved['merchant_id']);
        $this->assertSame('s3cret', $resolved['secret_key']);

        $display = $repository->displayConfig($plugin->fresh() ?? $plugin);
        $this->assertArrayNotHasKey('secret_key', $display['config']);
        $this->assertTrue((bool) ($display['has_secret_values']['secret_key'] ?? false));

        // 空提交表示保留旧密钥（平台统一语义，secret_input 前端靠它实现不回显编辑）。
        $repository->save($plugin->fresh() ?? $plugin, $manifest, ['merchant_id' => 'm-002', 'secret_key' => '']);

        $resolvedAgain = $repository->resolvedConfig($plugin->fresh() ?? $plugin);
        $this->assertSame('m-002', $resolvedAgain['merchant_id']);
        $this->assertSame('s3cret', $resolvedAgain['secret_key']);
    }

    public function test_single_enabled_domain_blocks_second_enable(): void
    {
        $installer = app(PluginInstaller::class);
        $scanner = app(PluginScanner::class);
        $repository = app(PluginConfigRepository::class);

        $smtp = $installer->install('mail', 'smtp');
        $installer->enable($smtp);

        $demo = $installer->install('mail', 'demo_mail', allowDemo: true);
        $demoManifest = $scanner->requireManifest('mail', 'demo_mail');
        $repository->save($demo, $demoManifest, ['from_address' => 'demo@example.test', 'from_name' => 'Demo']);

        try {
            $installer->enable($demo, allowDemo: true);
            $this->fail('单启用域的第二个插件应被拒绝启用');
        } catch (BusinessException $exception) {
            $this->assertStringContainsString('请先停用', $exception->getMessage());
        }

        $this->assertTrue(($smtp->fresh() ?? $smtp)->isEnabled());
        $this->assertFalse(($demo->fresh() ?? $demo)->isEnabled());
    }

    public function test_uninstall_blocked_by_references_then_force_deletes(): void
    {
        $installer = app(PluginInstaller::class);
        $service = app(IntegrationPluginService::class);

        $plugin = $installer->install('payment', 'demo_pay', allowDemo: true);
        $pluginId = (int) $plugin->id;

        DB::table('integration_plugin_bindings')->insert([
            'domain' => 'payment',
            'plugin_id' => $pluginId,
            'binding_type' => 'global',
            'bindable_type' => 'setting',
            'bindable_id' => 0,
            'binding_key' => 'lifecycle-test-binding',
            'provider_key' => 'demo_pay',
            'priority' => 0,
            'status' => 1,
            'created_at' => now(),
            'updated_at' => now(),
        ]);

        try {
            $service->uninstall($plugin);
            $this->fail('存在业务引用时应拒绝卸载');
        } catch (BusinessException $exception) {
            $this->assertStringContainsString('仍被业务数据引用', $exception->getMessage());
        }

        $this->assertTrue(IntegrationPlugin::query()->whereKey($pluginId)->exists());

        $result = $service->uninstall($plugin->fresh() ?? $plugin, true);

        $this->assertTrue((bool) ($result['deleted'] ?? false));
        $this->assertSame(0, DB::table('integration_plugin_bindings')->where('plugin_id', $pluginId)->count());
        $this->assertFalse(IntegrationPlugin::query()->whereKey($pluginId)->exists());
    }

    public function test_driver_binding_resolver_prefers_active_binding(): void
    {
        $installer = app(PluginInstaller::class);
        $resolver = app(IntegrationDriverBindingResolver::class);
        $plugin = $installer->install('mail', 'smtp');

        // 孤儿绑定防御：绑定解析 join 插件表强制启用状态，未启用的插件绑定不参与解析。
        $installer->enable($plugin->fresh() ?? $plugin);

        // enable 时 syncDriverBinding 已按 driver_binding 写入 mail_driver 绑定行；
        // 改 provider_key 模拟管理端改绑，绑定行应压过 config 的 'smtp' 兜底。
        $updated = DB::table('integration_plugin_bindings')
            ->where('plugin_id', (int) $plugin->id)
            ->where('binding_key', 'mail_driver')
            ->update(['provider_key' => 'lifecycle-mail-test', 'updated_at' => now()]);
        $this->assertSame(1, $updated);

        $this->assertSame('lifecycle-mail-test', $resolver->mailDriverKey());
        $this->assertSame(
            ['plugin_id' => (int) $plugin->id, 'driver_key' => 'lifecycle-mail-test'],
            $resolver->mailContext(),
        );
    }

    public function test_config_save_invokes_manifest_cache_clear_hook_for_previous_and_current_config(): void
    {
        $installer = app(PluginInstaller::class);
        $scanner = app(PluginScanner::class);
        $repository = app(PluginConfigRepository::class);

        $plugin = $installer->install('verification', 'baidu_face');
        $manifest = $scanner->requireManifest('verification', 'baidu_face');

        // 清单 info.extra.config_saved_cache_clear 声明了百度人脸的 access_token 清理钩子。
        $this->assertSame(
            ['class' => BaiduFaceClient::class, 'method' => 'forgetAccessTokenCacheForConfig'],
            $manifest->extra['config_saved_cache_clear'] ?? null,
        );

        $previousConfig = ['api_key' => 'key-old', 'secret_key' => 'secret-old', 'h5_plan_id' => 25921];
        $currentConfig = ['api_key' => 'key-new', 'secret_key' => 'secret-new', 'h5_plan_id' => 25921];
        $repository->save($plugin, $manifest, $previousConfig);

        // 预先塞入「改动前」「改动后」以及无关 API Key 的令牌缓存：
        // 钩子应分别用两份配置各清一次，且不能一刀切清空其他凭据的缓存。
        $previousKey = BaiduFaceClient::accessTokenCacheKeyForConfig($previousConfig);
        $currentKey = BaiduFaceClient::accessTokenCacheKeyForConfig($currentConfig);
        $unrelatedKey = BaiduFaceClient::accessTokenCacheKeyForConfig(['api_key' => 'key-other', 'secret_key' => 'secret-other']);
        $this->assertNotNull($previousKey);
        $this->assertNotNull($currentKey);
        $this->assertNotNull($unrelatedKey);

        Cache::put($previousKey, 'token-old', 600);
        Cache::put($currentKey, 'token-new', 600);
        Cache::put($unrelatedKey, 'token-other', 600);

        $repository->save($plugin, $manifest, $currentConfig);

        // 保存前配置触发的清理。
        $this->assertFalse(Cache::has($previousKey));
        // 保存后配置触发的清理。
        $this->assertFalse(Cache::has($currentKey));
        // 精准失效：无关凭据的令牌不受影响。
        $this->assertTrue(Cache::has($unrelatedKey));
        $this->assertSame('key-new', $repository->resolvedConfig($plugin->fresh() ?? $plugin)['api_key'] ?? null);
    }

    public function test_probe_actions_skip_success_runtime_log(): void
    {
        $installer = app(PluginInstaller::class);
        $scanner = app(PluginScanner::class);
        $repository = app(PluginConfigRepository::class);

        $plugin = $installer->install('payment', 'demo_pay', allowDemo: true);
        $manifest = $scanner->requireManifest('payment', 'demo_pay');
        $repository->save($plugin, $manifest, ['merchant_id' => 'm-001']);
        $installer->enable($plugin->fresh() ?? $plugin, allowDemo: true);

        $registry = app(PluginRuntimeRegistry::class);
        $pluginId = (int) $plugin->id;

        $first = $registry->execute('payment', 'demo_pay', 'payment.is_enabled');
        $this->assertTrue((bool) ($first['success'] ?? false));

        // 同请求第二次调用命中 memo，仍成功。
        $second = $registry->execute('payment', 'demo_pay', 'payment.is_enabled');
        $this->assertTrue((bool) ($second['success'] ?? false));

        // 探测动作成功结果不落运行日志（纯噪音），失败才落库。
        $this->assertSame(
            0,
            DB::table('integration_plugin_runtime_logs')
                ->where('plugin_id', $pluginId)
                ->where('action', 'payment.is_enabled')
                ->count(),
        );
    }

    /**
     * 上游能力解析同样是探测动作：供应商列表与表单渲染逐行调用一次，
     * 返回本地插件的静态能力声明，成功结果落库只产生纯噪音。
     * 2026-10-31 实库复核：这两个动作近 14 天写入 15703 行 / 7.94MB。
     *
     * 2026-11-03：hosting_panel 插件移除后，本用例改用 kanghostx；
     * 2026-11-12：kanghostx 插件下线，上游域只剩 zjmf_finance 与 mcloud。
     * 两者都继承 AbstractUpstreamServerPlugin，探测动作语义一致，
     * 这里改用 zjmf_finance（它声明了 ProvidesProvisioning）。
     */
    public function test_upstream_probe_actions_skip_success_runtime_log(): void
    {
        $installer = app(PluginInstaller::class);
        $scanner = app(PluginScanner::class);

        $plugin = $installer->install('upstream', 'zjmf_finance');
        $scanner->requireManifest('upstream', 'zjmf_finance');
        $installer->enable($plugin->fresh() ?? $plugin);

        $registry = app(PluginRuntimeRegistry::class);
        $pluginId = (int) $plugin->id;

        foreach (['server.resolve_capability', 'server.supplier_form_schema'] as $action) {
            $first = $registry->execute('upstream', 'zjmf_finance', $action, ['capability' => ProvidesProvisioning::class]);
            $this->assertTrue((bool) ($first['success'] ?? false), $action.' 首次调用应成功');

            // 同请求第二次命中 memo，仍成功。
            $second = $registry->execute('upstream', 'zjmf_finance', $action, ['capability' => ProvidesProvisioning::class]);
            $this->assertTrue((bool) ($second['success'] ?? false), $action.' 第二次调用应成功');

            $this->assertSame(
                0,
                DB::table('integration_plugin_runtime_logs')
                    ->where('plugin_id', $pluginId)
                    ->where('action', $action)
                    ->count(),
                $action.' 成功结果不应落运行日志',
            );
        }
    }

    /**
     * 验证码渲染（2P1-B）：captcha.config / captcha.script 登录页每次渲染各执行一次，
     * 返回静态配置派生结构与固定脚本内容，成功结果跨请求完全重复。
     * 实库复核（2026-11-01）：近 30 天两动作合计写入 1141 行 / 约 2.76MB。
     */
    public function test_captcha_probe_actions_skip_success_runtime_log(): void
    {
        $installer = app(PluginInstaller::class);
        $scanner = app(PluginScanner::class);
        $repository = app(PluginConfigRepository::class);

        $plugin = $installer->install('captcha', 'geetest');
        $manifest = $scanner->requireManifest('captcha', 'geetest');
        $repository->save($plugin, $manifest, [
            'captcha_id' => 'probe-id',
            'captcha_key' => 'probe-key',
        ]);
        $installer->enable($plugin->fresh() ?? $plugin);

        // 预置脚本缓存，避免测试环境外呼 GeeTest CDN。
        Cache::put(CacheKey::geeTestScript(), '/* probe 脚本内容 */', 600);

        $registry = app(PluginRuntimeRegistry::class);
        $pluginId = (int) $plugin->id;

        foreach (['captcha.config', 'captcha.script'] as $action) {
            $first = $registry->execute('captcha', 'geetest', $action);
            $this->assertTrue((bool) ($first['success'] ?? false), $action.' 首次调用应成功');

            // 同请求第二次命中 memo，仍成功。
            $second = $registry->execute('captcha', 'geetest', $action);
            $this->assertTrue((bool) ($second['success'] ?? false), $action.' 第二次调用应成功');

            $this->assertSame(
                0,
                DB::table('integration_plugin_runtime_logs')
                    ->where('plugin_id', $pluginId)
                    ->where('action', $action)
                    ->count(),
                $action.' 成功结果不应落运行日志',
            );
        }
    }
}
