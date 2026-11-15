<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Models\ActivityLog;
use App\Support\AuditParamRedactor;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 审计落库前的凭据剔除（B-07 修复回归）：
 * 网关/插件配置里的私钥、公钥、密钥必须与密码同等级剔除，
 * 业务字段（app_id / notify_url / nickname）原样保留——与「日志不脱敏」不冲突。
 */
class AuditParamRedactorTest extends TestCase
{
    use DatabaseTransactions;

    public function test_gateway_credentials_are_redacted_at_any_depth(): void
    {
        $input = [
            'merchant_private_key' => 'MIIEvPLAINTEXT',
            'platform_public_key' => 'PUBKEY',
            'config' => [
                'app_id' => '2021000000',
                'secret_key' => 'SK',
                'wx_secret_v3' => 'V3',
                'sign_pem' => 'PEM',
                'notify_url' => 'https://example.test/notify',
            ],
            'nickname' => '正常业务字段',
        ];

        $out = AuditParamRedactor::redact($input, 'integration_plugin');

        $this->assertSame('[REDACTED]', $out['merchant_private_key']);
        $this->assertSame('[REDACTED]', $out['platform_public_key']);
        $this->assertSame('[REDACTED]', $out['config']['secret_key']);
        $this->assertSame('[REDACTED]', $out['config']['wx_secret_v3']);
        $this->assertSame('[REDACTED]', $out['config']['sign_pem']);

        // 业务字段不得误伤。
        $this->assertSame('2021000000', $out['config']['app_id']);
        $this->assertSame('https://example.test/notify', $out['config']['notify_url']);
        $this->assertSame('正常业务字段', $out['nickname']);
    }

    public function test_login_and_register_modules_also_redact_captcha_payload(): void
    {
        // resolveModule() 取路径首段：/api/v2/client/login 的模块是 login，
        // 只认 auth 会让验证码与行为验证码载荷（可回放的 pass_token）原样落库。
        $payload = [
            'account' => 'tester',
            'captcha' => ['pass_token' => 'PASS-TOKEN', 'captcha_output' => 'OUTPUT'],
            'code' => '123456',
        ];

        foreach (['login', 'register'] as $module) {
            $out = AuditParamRedactor::redact($payload, $module);

            $this->assertSame('[REDACTED]', $out['captcha'], $module);
            $this->assertSame('[REDACTED]', $out['code'], $module);
            $this->assertSame('tester', $out['account'], $module);
        }

        // 业务模块的 code 是编码类业务标识，不得误伤。
        $business = AuditParamRedactor::redact(['code' => 'SKU-001'], 'products');
        $this->assertSame('SKU-001', $business['code']);
    }

    public function test_business_fields_containing_key_or_secret_are_not_redacted(): void
    {
        // 词根按「下划线段」判定，不做任意子串包含：secretary / keyword / monkey 不得误伤。
        $out = AuditParamRedactor::redact([
            'keyword' => '搜索关键词',
            'monkey' => 'abc',
            'key_metric' => 'x',
            'secretary' => 'name',
            'hotkey' => 'F5',
        ], 'product');

        $this->assertSame('搜索关键词', $out['keyword']);
        $this->assertSame('abc', $out['monkey']);
        $this->assertSame('x', $out['key_metric']);
        $this->assertSame('name', $out['secretary']);
        $this->assertSame('F5', $out['hotkey']);
    }

    public function test_scrub_command_redacts_legacy_rows_without_deleting_them(): void
    {
        $context = [
            'params' => [
                'config' => [
                    'merchant_private_key' => 'LEGACYPRIVATE',
                    'app_id' => '2021000000',
                ],
            ],
        ];

        $log = ActivityLog::query()->create([
            'actor_type' => 'admin',
            'actor_id' => 1,
            'actor_name' => 'admin',
            'module' => 'integration_plugin',
            'action' => 'integration_plugin.config.update',
            'description' => '[integration_plugin] integration_plugin.config.update',
            'context' => $context,
        ]);

        $this->artisan('activity-log:scrub-secrets', ['--execute' => true])->assertExitCode(0);

        $log->refresh();
        $this->assertSame('2021000000', (string) data_get((array) $log->context, 'params.config.app_id'));
        $this->assertSame('[REDACTED]', (string) data_get((array) $log->context, 'params.config.merchant_private_key'));
        // 不删行、不改其它字段。
        $this->assertSame('[integration_plugin] integration_plugin.config.update', (string) $log->description);
    }
}
