<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Services\System\NotificationTemplateTestSendService;
use ReflectionMethod;
use Tests\TestCase;

/**
 * 测试发送的变量样例必须覆盖短信模板实际变量，并满足服务商约束：
 * 部分模板变量（如 ${time}）只允许数字/符号，中文兜底会被 MC云短信直接拒绝。
 */
class NotificationTemplateTestSendSampleValuesTest extends TestCase
{
    public function test_sms_template_variables_have_provider_safe_sample_values(): void
    {
        $service = app(NotificationTemplateTestSendService::class);
        $method = new ReflectionMethod($service, 'buildSampleParams');
        $method->setAccessible(true);

        $variables = [
            'account', 'amount', 'bill_no', 'client_name', 'close_reason', 'code',
            'counterparty_email', 'description', 'direction_label', 'expires_at',
            'hostname', 'invoiceid', 'ip', 'login_at', 'min', 'order_create_time',
            'order_id', 'order_total_fee', 'product_binlly_cycle', 'product_end_time',
            'product_first_time', 'product_name', 'product_price', 'product_terminate_time',
            'service_name', 'subject', 'ticket_createtime', 'ticket_id', 'ticket_subject',
            'ticketnumber_tickettitle', 'time', 'total', 'user_name', 'username',
        ];

        /** @var array<string, string> $params */
        $params = $method->invoke($service, [
            'variables' => $variables,
            'content' => '',
            'subject' => '',
        ]);

        foreach ($variables as $variable) {
            $this->assertArrayHasKey($variable, $params);
            $this->assertNotSame('', $params[$variable], '变量 '.$variable.' 缺少样例值');
        }

        // ${time} 是服务商明确要求「数字、符号」的变量
        $this->assertMatchesRegularExpression('/^[0-9:\-\s]+$/u', $params['time']);
        foreach (['account', 'bill_no', 'invoiceid', 'order_id', 'ticket_id'] as $numeric) {
            $this->assertMatchesRegularExpression('/^[0-9]+$/u', $params[$numeric], $numeric.' 应为纯数字');
        }
        $this->assertMatchesRegularExpression('/^[0-9.]+$/u', $params['amount']);
    }

    public function test_unknown_variable_falls_back_to_digits_and_symbols(): void
    {
        $service = app(NotificationTemplateTestSendService::class);
        $method = new ReflectionMethod($service, 'buildSampleParams');
        $method->setAccessible(true);

        /** @var array<string, string> $params */
        $params = $method->invoke($service, [
            'variables' => ['unknown_variable'],
            'content' => '',
            'subject' => '',
        ]);

        $this->assertMatchesRegularExpression('/^[0-9\W]+$/u', $params['unknown_variable']);
        $this->assertDoesNotMatchRegularExpression('/[a-zA-Z\x{4e00}-\x{9fa5}]/u', $params['unknown_variable']);
    }
}
