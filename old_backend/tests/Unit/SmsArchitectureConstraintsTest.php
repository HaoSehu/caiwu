<?php

declare(strict_types=1);

namespace Tests\Unit;

use Tests\TestCase;

/**
 * 短信模块的架构硬约束（静态扫描，不依赖数据库）。
 *
 * 设计文档承诺了两件**不能靠约定、只能靠检查**的事：
 *
 * 1. 智能检查（告警型）**绝不能**出现在发送链路里。一旦有人为了「顺手」
 *    在 SmsSendService 里调用 SmsAnomalyService，发送就会因为告警判定而被拖慢、
 *    甚至在极端情况下被阻断——这正是需求明令禁止的。
 * 2. 发送服务不得直接写 sms_anomaly_* 表。
 *
 * 用源码扫描而不是运行时断言：运行时测试只覆盖执行到的路径，
 * 而这里要防的是「将来某次改动引入的引用」，静态扫描才拦得住。
 */
class SmsArchitectureConstraintsTest extends TestCase
{
    private function readSource(string $relativePath): string
    {
        $path = base_path($relativePath);
        $this->assertFileExists($path, "缺少源文件：{$relativePath}");

        return (string) file_get_contents($path);
    }

    /**
     * 剥离注释与字符串字面量后的代码。
     *
     * 为什么要剥离：本模块大量注释在解释「不得引用 X」，直接对全文做
     * assertStringNotContainsString 会把说明文字本身判成违规。
     * 用 PHP 自带的 tokenizer 比正则可靠（能正确处理 heredoc 与转义）。
     */
    private function readCode(string $relativePath): string
    {
        $tokens = \PhpToken::tokenize($this->readSource($relativePath));
        $code = '';

        foreach ($tokens as $token) {
            if ($token->is([T_COMMENT, T_DOC_COMMENT, T_CONSTANT_ENCAPSED_STRING, T_ENCAPSED_AND_WHITESPACE])) {
                continue;
            }

            $code .= $token->text;
        }

        return $code;
    }

    public function test_send_service_never_references_anomaly_service(): void
    {
        $source = $this->readCode('app/Services/Sms/SmsSendService.php');

        $this->assertStringNotContainsString(
            'SmsAnomalyService',
            $source,
            '发送服务引用了智能检查服务：智能检查是告警型，绝不能进入发送链路'
        );
        $this->assertStringNotContainsString(
            'SmsAnomalyEvent',
            $source,
            '发送服务直接操作 sms_anomaly_events：智能检查只能由 SmsAnomalyService 写'
        );
    }

    /**
     * 防刷服务与发送链路是「前置拦截」关系，允许被发送服务调用；
     * 但反过来不行——防刷不能反过来依赖发送（会形成环）。
     */
    public function test_guard_service_does_not_depend_on_send_service(): void
    {
        $source = $this->readCode('app/Services/Sms/SmsGuardService.php');

        $this->assertStringNotContainsString(
            'SmsSendService',
            $source,
            '防刷服务依赖了发送服务：两者应保持前置判定 → 发送的单向依赖'
        );
    }

    /**
     * 智能检查只能读已落库的数据，不能反向改发送结果。
     */
    public function test_anomaly_service_never_mutates_send_records(): void
    {
        $source = $this->readCode('app/Services/Sms/SmsAnomalyService.php');

        foreach (['SmsMessage::query()->update', 'SmsMessage::query()->create', 'SmsMessageRecipient::query()->update'] as $forbidden) {
            $this->assertStringNotContainsString(
                $forbidden,
                $source,
                "智能检查服务出现了写发送数据的调用（{$forbidden}）：它只允许写 sms_anomaly_events 与通知"
            );
        }
    }

    /**
     * 计费必须走财务内核，不得直接改余额列。
     */
    public function test_send_service_uses_finance_core_for_cash(): void
    {
        $source = $this->readCode('app/Services/Sms/SmsSendService.php');

        $this->assertStringContainsString('FinanceAccountService', $source, '按量扣款必须经财务内核');
        $this->assertStringContainsString('FinanceLedgerEventType::SMS_FEE', $source, '扣款必须落 sms_fee 台账事件');

        foreach (['available_amount', 'finance_accounts'] as $forbidden) {
            $this->assertStringNotContainsString(
                $forbidden,
                $source,
                "发送服务直接操作了账户余额列（{$forbidden}）：必须走 FinanceAccountService"
            );
        }
    }

    /**
     * 号码明文只允许在「加密列写入」与「导出」路径出现，业务查询一律用掩码/哈希。
     */
    public function test_query_service_never_selects_plain_recipient_for_listing(): void
    {
        $source = $this->readCode('app/Services/Sms/SmsQueryService.php');

        $this->assertStringNotContainsString(
            'selectRaw(\'recipient',
            $source,
            '查询服务直接选择了明文号码列：列表/聚合必须只用掩码或哈希'
        );
    }
}
