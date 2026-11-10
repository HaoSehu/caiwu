<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Services\Integrations\Plugins\IntegrationPluginService;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use Tests\TestCase;

/**
 * 短信预置模板只读任务：只读取插件 sms.templates.defaults，
 * 不再提供提交运营商审核的入口。
 */
class IntegrationPluginSmsPresetsTest extends TestCase
{
    public function test_sms_template_presets_reads_plugin_defaults(): void
    {
        $plugin = $this->smsPlugin();

        $this->mock(PluginRuntimeRegistry::class, function ($mock): void {
            $mock->shouldReceive('execute')
                ->once()
                ->with(PluginDomain::SMS, 'stay33', 'sms.templates.defaults')
                ->andReturn([
                    'success' => true,
                    'data' => ['defaults' => [['code' => 'code', 'title' => '验证码']]],
                ]);
        });

        $result = app(IntegrationPluginService::class)->smsTemplatePresets($plugin);

        $this->assertSame([['code' => 'code', 'title' => '验证码']], $result['data']['defaults']);
    }

    public function test_sms_template_presets_rejects_disabled_plugin(): void
    {
        $plugin = $this->smsPlugin();
        $plugin->status = IntegrationPlugin::STATUS_DISABLED;

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('插件未启用');

        app(IntegrationPluginService::class)->smsTemplatePresets($plugin);
    }

    private function smsPlugin(): IntegrationPlugin
    {
        $plugin = new IntegrationPlugin([
            'domain' => PluginDomain::SMS,
            'slug' => 'stay33',
            'plugin_key' => 'stay33',
            'name' => 'MC云短信',
            'status' => IntegrationPlugin::STATUS_ENABLED,
        ]);
        $plugin->id = 7;

        return $plugin;
    }
}
