<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Services\Sms\SmsVerifyCodeTemplateSyncService;
use ReflectionClassConstant;
use Tests\TestCase;

/**
 * 「从插件拉取验证码模板」只能覆盖真正的验证码模板，
 * 不能把验证码文案写进 100004/100048 这类安全/绑定通知模板。
 */
class SmsVerifyCodeTemplateSyncMappingTest extends TestCase
{
    public function test_only_verification_code_template_is_overwritten(): void
    {
        $constant = new ReflectionClassConstant(SmsVerifyCodeTemplateSyncService::class, 'PURPOSE_BY_TEMPLATE');
        $map = (array) $constant->getValue();

        $this->assertSame('100001', $map['generic'] ?? null);
        $this->assertSame('100001', $map['reset'] ?? null);
        $this->assertArrayNotHasKey('change_phone', $map);
        $this->assertArrayNotHasKey('bind_phone', $map);
        $this->assertArrayNotHasKey('verify_bound_phone', $map);
        $this->assertNotContains('100004', $map);
        $this->assertNotContains('100048', $map);
    }
}
