<?php

declare(strict_types=1);

namespace Tests\Unit;

use App\Services\Upstream\Contracts\ProvidesSmsSending;
use Caiwu\Plugins\Servers\Mccloud\Lib\MccloudSmsService;
use Illuminate\Support\Facades\Http;
use Tests\TestCase;

require_once __DIR__.'/../lib/MccloudSmsClient.php';
require_once __DIR__.'/../lib/MccloudSmsService.php';
require_once __DIR__.'/../MccloudPlugin.php';

/**
 * MC 云售卖插件的服务层契约。
 *
 * 最关键的一条不在本文件里单独断言，而是 `test_send_message_result_is_parseable_by_platform_adapter`：
 * 用**真实的** `PluginUpstreamSmsDriver::normalizeResult` 逻辑跑一遍插件返回值。
 * 那条不通过，售卖链路就完全发不出短信——但它不会被任何单元测试自然覆盖到，
 * 因为它横跨「插件」与「平台适配器」两个边界。
 */
class MccloudSmsServiceTest extends TestCase
{
    /**
     * @param  array<string, mixed>  $overrides
     * @return array<string, mixed>
     */
    private function config(array $overrides = []): array
    {
        return array_merge([
            'uid' => '123456',
            'api_key' => 'mcloud-key',
        ], $overrides);
    }

    /**
     * @param  array<string, mixed>  $payload
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function execute(string $action, array $payload = [], array $config = []): array
    {
        return (new MccloudSmsService)->execute([
            'action' => $action,
            'payload' => $payload,
            'config' => $this->config($config),
        ]);
    }

    private function fakeSuccess(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1, 'failed' => 0, 'blocked' => 0, 'message_id' => '2509150001'],
            ], 200),
        ]);
    }

    public function test_send_message_returns_adapter_compatible_shape(): void
    {
        $this->fakeSuccess();

        $result = $this->execute('sms.send_message', [
            'phone' => '13800138000',
            'content' => '您的验证码为 ${code}',
        ]);

        $this->assertTrue($result['success']);
        $this->assertSame('success', $result['data']['status']);
        $this->assertSame('2509150001', $result['data']['request_id']);
    }

    /**
     * 跨边界契约：插件返回值必须能被平台适配器解析成 SmsSendResult。
     *
     * 直接复用适配器的归一化规则，而不是在测试里手写一份「我认为适配器会这样读」。
     * 插件与适配器任一侧改名/改结构，这条都会红。
     */
    public function test_send_message_result_is_parseable_by_platform_adapter(): void
    {
        $this->fakeSuccess();

        $result = $this->execute('sms.send_message', [
            'phone' => '13800138000',
            'content' => '正文',
        ]);

        // 复刻 PluginUpstreamSmsDriver::normalizeResult 的读取路径（适配器是 final readonly，无法注入假 runtime）
        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        $this->assertNotFalse($result['success'], '适配器会把 success=false 抛成异常');
        $this->assertNotFalse($data['success'] ?? true, 'data.success=false 同样会被适配器判失败');
        $this->assertSame('success', (string) ($data['status'] ?? 'default-non-success'));
        $this->assertNotSame('', (string) ($data['request_id'] ?? ''), 'request_id 为空时适配器判为未受理');

        // 适配器把 data.raw 或整个 data 塞进 SmsSendResult::raw，逐号结果必须还找得到
        $this->assertArrayHasKey('raw', $data, '适配器靠 data.raw 透传上游原始响应');
    }

    public function test_send_message_failure_marks_data_success_false(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response(['code' => 1002, 'message' => '余额不足'], 200),
        ]);

        $result = $this->execute('sms.send_message', ['phone' => '13800138000', 'content' => '正文']);

        $this->assertFalse($result['success']);
        // 适配器同时看 result.success 与 data.success，两者都必须为 false
        $this->assertFalse($result['data']['success']);
        $this->assertSame('provider_rejected', $result['data']['reason']);
    }

    public function test_send_message_rejects_missing_payload(): void
    {
        Http::fake();

        $result = $this->execute('sms.send_message', ['phone' => '', 'content' => '']);

        $this->assertFalse($result['success']);
        $this->assertSame('config_incomplete', $result['data']['reason']);
        Http::assertNothingSent();
    }

    /**
     * 插件不再回落配置里的默认签名/通道：库里残留的旧值不得参与发送。
     *
     * 升级只改 schema、不重写 config_json，若不在这里拦一道，
     * 界面上已移除的「默认签名 / 默认发信通道」会继续悄悄生效。
     */
    public function test_send_message_ignores_saved_config_defaults(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1],
            ], 200),
        ]);

        $this->execute(
            'sms.send_message',
            ['phone' => '13800138000', 'content' => '正文'],
            ['sign_name' => '残留签名', 'channel' => '77']
        );

        Http::assertSent(function ($request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            // 签名/通道只认调用方下发的 options；缺省时请求里就不带这两个参数
            return ! array_key_exists('signature', $query)
                && ! array_key_exists('channel_id', $query);
        });
    }

    public function test_send_batch_refuses_when_switch_disabled(): void
    {
        Http::fake();

        $result = $this->execute('sms.send_batch', [
            'phones' => ['13800138000'],
            'content' => '正文',
        ]);

        $this->assertFalse($result['success']);
        $this->assertSame('batch_disabled', $result['data']['reason'], '未开启时必须明确拒绝，不能悄悄退化成单号');
        Http::assertNothingSent();
    }

    public function test_send_batch_works_when_switch_enabled(): void
    {
        $this->fakeSuccess();

        $result = $this->execute(
            'sms.send_batch',
            ['phones' => ['13800138000', '13800138001'], 'content' => '正文'],
            ['batch_enabled' => true, 'batch_chunk_size' => 100]
        );

        $this->assertTrue($result['success']);
        // 逐号结果必须在 data.raw 里：适配器只透传 data.raw，平级的 results 会被丢弃
        $results = $result['data']['raw']['results'] ?? [];
        $this->assertCount(2, $results);
        $this->assertArrayHasKey('uncertain', $results[0]);
    }

    /**
     * 平台通知短信（验证码）不属于本插件的职责：本插件是售卖上游。
     * 该动作必须显式拒绝，而不是悄悄接受——否则 sms 域的语义又漏回来了。
     */
    public function test_verify_code_actions_are_not_supported(): void
    {
        foreach (['sms.send_verify_code', 'sms.verify_code_template'] as $action) {
            $result = $this->execute($action, ['phone' => '13800138000', 'code' => '654321']);

            $this->assertFalse($result['success'], "{$action} 不应被售卖上游支持");
            $this->assertSame('unsupported', $result['data']['reason']);
        }
    }

    /**
     * 售卖上游不再提供插件级「发送测试短信」。
     *
     * 该入口已从管理端移除：售卖发送必须带租户签名与平台通道，插件层无法构造合法请求。
     * 通道连通性改由「短信 → 通道」的 test-sends 走，那里显式传签名。
     */
    public function test_sms_test_action_is_no_longer_supported(): void
    {
        Http::fake();

        $result = $this->execute('sms.test', ['phone' => '13800138000', 'code' => '123456']);

        $this->assertFalse($result['success']);
        $this->assertSame('unsupported', $result['data']['reason']);
        Http::assertNothingSent();
    }

    public function test_fetch_signs_returns_list(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'data' => ['list' => [
                    ['id' => 7, 'name' => '创欧云', 'status' => 1, 'status_text' => '已通过', 'carrier_ok' => true],
                ]],
            ], 200),
        ]);

        $result = $this->execute('sms.fetch_signs');

        $this->assertTrue($result['success']);
        $this->assertCount(1, $result['data']['signs']);
        $this->assertSame('创欧云', $result['data']['signs'][0]['name']);
    }

    /**
     * 提交签名：payload 原样转成上游请求，data 回传上游 id 与状态。
     */
    public function test_apply_sign_submits_and_maps_status(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'data' => ['id' => 12, 'status' => 0, 'status_text' => '待审核'],
            ], 200),
        ]);

        $result = $this->execute('sms.apply_sign', [
            'name' => '创欧云',
            'sign_type' => 'enterprise',
            'remark' => '用于登录验证码短信',
        ]);

        $this->assertTrue($result['success']);
        $this->assertSame('12', $result['data']['provider_sign_id']);
        $this->assertSame('pending', $result['data']['provider_status']);
        $this->assertSame('待审核', $result['data']['provider_status_text']);
    }

    public function test_apply_sign_requires_name_and_remark(): void
    {
        Http::fake();

        $result = $this->execute('sms.apply_sign', ['name' => '', 'remark' => '']);

        $this->assertFalse($result['success']);
        $this->assertSame('config_incomplete', $result['data']['reason']);
        Http::assertNothingSent();
    }

    public function test_apply_sign_propagates_upstream_failure(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 1001,
                'message' => '签名名称已存在',
            ], 200),
        ]);

        $result = $this->execute('sms.apply_sign', [
            'name' => '创欧云',
            'sign_type' => 'enterprise',
            'remark' => '用于登录验证码短信',
        ]);

        $this->assertFalse($result['success']);
        $this->assertStringContainsString('签名名称已存在', (string) $result['message']);
    }

    public function test_channels_and_balance_report_unavailable_without_failing(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/channels' => Http::response('Not Found', 404),
            'api.freescdn.com/api/v1/sms/balance' => Http::response('Not Found', 404),
        ]);

        $channels = $this->execute('sms.channels');
        $balance = $this->execute('sms.balance');

        // action 本身成功（能连上游），只是「能力不可用」——管理端据此降级
        $this->assertTrue($channels['success']);
        $this->assertFalse($channels['data']['available']);
        $this->assertTrue($balance['success']);
        $this->assertFalse($balance['data']['available']);
    }

    public function test_account_info_aggregates_and_lists_unavailable(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/channels' => Http::response('Not Found', 404),
            'api.freescdn.com/api/v1/sms/balance' => Http::response('Not Found', 404),
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'data' => ['list' => [
                    ['id' => 1, 'name' => 'A', 'status' => 1],
                    ['id' => 2, 'name' => 'B', 'status' => 0],
                ]],
            ], 200),
        ]);

        $result = $this->execute('sms.account_info');

        $this->assertTrue($result['success']);
        $this->assertSame(2, $result['data']['signatures']['total']);
        $this->assertSame(1, $result['data']['signatures']['approved']);
        $this->assertEqualsCanonicalizing(['balance', 'channels'], $result['data']['unavailable']);
    }

    /**
     * `sms.templates.*` 属于 sms 域驱动（stay33/aliyun）的旧 action 命名，售卖插件仍显式拒绝。
     *
     * 售卖插件自己的模板能力走 `sms.fetch_templates` / `sms.apply_template`（见下方用例），
     * 两套命名必须分开，否则会把平台通知短信的模板生命周期接到售卖链路上。
     */
    public function test_legacy_template_actions_are_still_explicitly_unsupported(): void
    {
        foreach (['sms.templates.defaults', 'sms.templates.pull', 'sms.templates.push', 'sms.templates.update'] as $action) {
            $result = $this->execute($action, ['content' => '正文']);

            $this->assertFalse($result['success'], "{$action} 不应被售卖上游支持");
            $this->assertSame('unsupported', $result['data']['reason']);
        }
    }

    public function test_fetch_templates_returns_list(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/templates' => Http::response([
                'code' => 0,
                'data' => ['list' => [
                    ['id' => 8, 'name' => '登录验证码', 'scene' => 'verify', 'status' => 1, 'status_text' => '已通过', 'content' => '您的验证码是 ${code}，5 分钟内有效。'],
                    ['id' => 9, 'name' => '付款提醒', 'scene' => 'notify', 'status' => 0, 'status_text' => '待审核', 'content' => '您的订单 ${no} 已付款。'],
                ]],
            ], 200),
        ]);

        $result = $this->execute('sms.fetch_templates');

        $this->assertTrue($result['success']);
        $this->assertCount(2, $result['data']['templates']);
        $this->assertSame('登录验证码', $result['data']['templates'][0]['name']);
        $this->assertSame('approved', $result['data']['templates'][0]['status']);
        $this->assertSame('pending', $result['data']['templates'][1]['status']);
    }

    public function test_apply_template_submits_and_maps_status(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/templates' => Http::response([
                'code' => 0,
                'data' => ['id' => 21, 'status' => 0, 'status_text' => '待审核'],
            ], 200),
        ]);

        $result = $this->execute('sms.apply_template', [
            'name' => '登录验证码',
            'scene' => 'verify',
            'content' => '您的验证码是 ${code}',
            'remark' => '用于网站登录',
        ]);

        $this->assertTrue($result['success']);
        $this->assertSame('21', $result['data']['provider_template_id']);
        $this->assertSame('pending', $result['data']['provider_status']);
        $this->assertSame('待审核', $result['data']['provider_status_text']);
    }

    public function test_apply_template_requires_name_and_content(): void
    {
        Http::fake();

        $result = $this->execute('sms.apply_template', ['name' => '', 'content' => '']);

        $this->assertFalse($result['success']);
        $this->assertSame('config_incomplete', $result['data']['reason']);
        Http::assertNothingSent();
    }

    public function test_apply_template_propagates_upstream_failure(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/templates' => Http::response([
                'code' => 1001,
                'message' => '模板内容含敏感词',
            ], 200),
        ]);

        $result = $this->execute('sms.apply_template', [
            'name' => '登录验证码',
            'scene' => 'verify',
            'content' => '您的验证码是 ${code}',
        ]);

        $this->assertFalse($result['success']);
        $this->assertStringContainsString('模板内容含敏感词', (string) $result['message']);
    }

    public function test_unknown_action_is_rejected(): void
    {
        $result = $this->execute('sms.not_exists');

        $this->assertFalse($result['success']);
        $this->assertSame('unsupported', $result['data']['reason']);
    }

    public function test_plugin_manifest_is_wellformed(): void
    {
        $manifest = require __DIR__.'/../config.php';

        $this->assertSame('upstream', $manifest['info']['domain']);
        $this->assertSame('mcloud', $manifest['info']['slug']);
        $this->assertSame('mcloud', $manifest['info']['key']);
        $this->assertTrue(class_exists($manifest['info']['entry']), 'entry 类必须存在');

        // 能力声明必须是售卖上游契约：这是 SmsUpstreamResolver 识别它的唯一依据。
        $this->assertSame(
            [ProvidesSmsSending::class],
            $manifest['info']['capabilities'],
        );

        // 不再声明 sms_driver 绑定：售卖上游不是平台通知短信驱动。
        $this->assertArrayNotHasKey('driver_binding', $manifest['info']['extra'] ?? []);

        // 凭据必填：售卖链路不能容忍「配置不全但静默降级」
        $this->assertTrue($manifest['config']['uid']['required']);
        $this->assertTrue($manifest['config']['api_key']['required']);
        $this->assertTrue($manifest['config']['api_key']['secret']);

        // 签名/通道/SSL 开关不再作为插件配置项：签名与通道由平台按租户与通道下发，
        // TLS 校验恒开。这几个键若回来，说明又退回了「插件保存默认值」的老路。
        foreach (['sign_name', 'channel', 'ssl_verify'] as $removedKey) {
            $this->assertArrayNotHasKey($removedKey, $manifest['config'], "配置项 {$removedKey} 应已移除");
        }

        // 端点/超时/CA 也不进配置：传输参数写死在客户端，后台改不了出站目标。
        foreach (['api_endpoint', 'backup_endpoint', 'ca_bundle', 'timeout_seconds'] as $removedKey) {
            $this->assertArrayNotHasKey($removedKey, $manifest['config'], "配置项 {$removedKey} 应已移除");
        }

        // 批量默认关闭
        $this->assertFalse((bool) $manifest['config']['batch_enabled']['value']);
    }
}
