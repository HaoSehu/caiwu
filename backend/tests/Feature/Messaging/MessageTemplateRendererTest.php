<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Services\Messaging\VerificationMessageSender;
use App\Support\MessageTemplateRenderer;
use ReflectionMethod;
use Tests\TestCase;

/**
 * 短信正文渲染覆盖三种占位语法：{{var}}、{var}、${var}。
 *
 * 新链路用 MessageTemplateRenderer，验证码链路用 VerificationMessageSender::render；
 * ${var} 必须按整体替换，不能走单括号规则留下孤立的 `$`。
 */
class MessageTemplateRendererTest extends TestCase
{
    public function test_message_template_renderer_supports_dollar_brace(): void
    {
        $this->assertSame(
            '账号 2026-04-01 14:30:00 登录',
            MessageTemplateRenderer::render('账号 ${time} 登录', ['time' => '2026-04-01 14:30:00'])
        );
    }

    public function test_message_template_renderer_keeps_double_brace_and_conditional(): void
    {
        $this->assertSame(
            '您好 张三',
            MessageTemplateRenderer::render('{{#name}}您好 {{name}}{{/name}}', ['name' => '张三'])
        );
        $this->assertSame(
            '',
            MessageTemplateRenderer::render('{{#name}}您好 {{name}}{{/name}}', ['name' => ''])
        );
    }

    public function test_verification_sender_supports_dollar_brace(): void
    {
        $sender = app(VerificationMessageSender::class);
        $method = new ReflectionMethod($sender, 'render');
        $method->setAccessible(true);

        $this->assertSame(
            '验证码 123456，5 分钟内有效',
            $method->invoke($sender, '验证码 ${code}，${min} 分钟内有效', ['code' => '123456', 'min' => '5'])
        );
    }
}
