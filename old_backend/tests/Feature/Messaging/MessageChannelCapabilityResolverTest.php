<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Models\IntegrationPlugin;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Messaging\MessageChannelCapabilityResolver;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\DB;
use Tests\TestCase;

/**
 * 短信插件能力解析：以磁盘清单为准，数据库快照只做回退。
 *
 * 存量环境的 integration_plugins.capabilities_json 可能落后于插件代码，
 * 例如早期安装的 MC云短信只记了 verify_code，导致业务通知渠道被错误锁定。
 */
class MessageChannelCapabilityResolverTest extends TestCase
{
    use DatabaseTransactions;

    protected function setUp(): void
    {
        parent::setUp();

        DB::table('integration_plugin_bindings')->where('domain', PluginDomain::SMS)->delete();
        IntegrationPlugin::query()->where('domain', PluginDomain::SMS)->delete();
    }

    public function test_stale_db_capabilities_are_reconciled_from_manifest(): void
    {
        // 数据库只记了 verify_code（旧快照），磁盘清单声明 verify_code + message
        $plugin = $this->smsPlugin('stay33', 'MC云短信', ['verify_code']);
        $this->bindSmsDriver($plugin, 'stay33');

        $resolver = app(MessageChannelCapabilityResolver::class);

        $this->assertTrue($resolver->smsSupportsScene('order_paid'), '磁盘清单含 message，业务通知应可用');
        $this->assertSame('', $resolver->smsLockReason('order_paid'));
        $this->assertTrue($resolver->smsSupportsScene('register_verification'), '验证码能力也应保留');
    }

    public function test_manifest_without_message_keeps_business_scene_locked(): void
    {
        // 阿里云号码认证清单只有 verify_code，即使数据库快照为空也不能放开业务通知
        $plugin = $this->smsPlugin('aliyun', '阿里云短信', []);
        $this->bindSmsDriver($plugin, 'aliyun');

        $resolver = app(MessageChannelCapabilityResolver::class);

        $this->assertFalse($resolver->smsSupportsScene('order_paid'));
        $this->assertStringContainsString('阿里云短信', $resolver->smsLockReason('order_paid'));
        $this->assertTrue($resolver->smsSupportsScene('register_verification'));
    }

    public function test_missing_manifest_falls_back_to_db_capabilities(): void
    {
        $plugin = $this->smsPlugin('missing-sms-plugin', '已移除插件', ['message']);
        $this->bindSmsDriver($plugin, 'missing-sms-plugin');

        $resolver = app(MessageChannelCapabilityResolver::class);

        $this->assertTrue($resolver->smsSupportsScene('order_paid'));
    }

    /**
     * @param  list<string>  $capabilities
     */
    private function smsPlugin(string $pluginKey, string $name, array $capabilities): IntegrationPlugin
    {
        return IntegrationPlugin::query()->create([
            'domain' => PluginDomain::SMS,
            'slug' => $pluginKey,
            'plugin_key' => $pluginKey,
            'name' => $name,
            'version' => '1.0.0',
            'entry_class' => 'Test\\Plugin',
            'capabilities_json' => $capabilities,
            'status' => IntegrationPlugin::STATUS_ENABLED,
        ]);
    }

    private function bindSmsDriver(IntegrationPlugin $plugin, string $providerKey): void
    {
        DB::table('integration_plugin_bindings')->insert([
            'domain' => PluginDomain::SMS,
            'plugin_id' => (int) $plugin->id,
            'binding_type' => 'notification',
            'bindable_type' => 'setting',
            'bindable_id' => 0,
            'binding_key' => 'sms_driver',
            'provider_key' => $providerKey,
            'priority' => 0,
            'status' => 1,
            'created_at' => now(),
            'updated_at' => now(),
        ]);
    }
}
