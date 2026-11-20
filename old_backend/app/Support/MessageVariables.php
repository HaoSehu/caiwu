<?php

declare(strict_types=1);

namespace App\Support;

/**
 * 场景变量解析：白名单过滤 + 通用兜底（站点名称、站点 Logo、收件人名称）。
 *
 * 同步发送（MessageDispatcher::sendNow）与异步发布（MessagePublisher::publish）
 * 必须产出完全一致的渲染值，否则同一条业务事件在两条路径下会出现空称呼、
 * 空站点名等差异。此处是唯一实现。
 */
final class MessageVariables
{
    /**
     * 短信模板沿用旧变量名，场景/邮件使用新变量名；同义变量在不改变模板文案的
     * 前提下做别名补齐，避免短信渲染出空字段。
     *
     * @var array<string, list<string>>
     */
    private const ALIASES = [
        'bill_no' => ['invoice_no'],
        'invoiceid' => ['invoice_no'],
        'total' => ['amount', 'paid_amount'],
        'order_total_fee' => ['paid_amount', 'amount'],
        'order_id' => ['order_no', 'invoice_no'],
        'product_end_time' => ['expires_at'],
        'product_first_time' => ['activated_at'],
        'product_terminate_time' => ['terminated_at'],
        'product_binlly_cycle' => ['billing_cycle_label'],
        'description' => ['reason'],
        'subject' => ['ticket_subject'],
        'time' => ['login_at', 'attempt_at'],
        'ticket_createtime' => ['ticket_created_at'],
    ];

    /**
     * @param  array<string, scalar|null>  $variables  调用方传入的业务变量
     * @param  list<string>  $allowed  场景声明的变量白名单
     * @param  string  $recipientName  收件人名称，用作 display_name / recipient_name / customer_name 兜底
     * @return array<string, string>
     */
    public static function resolve(array $variables, array $allowed, string $recipientName = ''): array
    {
        $recipientName = trim($recipientName);

        $values = [];
        foreach ($allowed as $key) {
            $values[$key] = (string) ($variables[$key] ?? '');
        }

        foreach ($allowed as $key) {
            if (($values[$key] ?? '') !== '') {
                continue;
            }

            foreach (self::ALIASES[$key] ?? [] as $source) {
                if (($values[$source] ?? '') !== '') {
                    $values[$key] = $values[$source];

                    break;
                }
            }
        }

        if (($values['ticketnumber_tickettitle'] ?? '') === ''
            && ($values['ticket_id'] ?? '') !== ''
            && ($values['ticket_subject'] ?? '') !== '') {
            $values['ticketnumber_tickettitle'] = '#'.$values['ticket_id'].' '.$values['ticket_subject'];
        }

        if ($values['site_name'] === '') {
            $values['site_name'] = (string) (SiteConfigPayload::payload()['site_name'] ?? SiteConfigPayload::DEFAULT_SITE_NAME);
        }

        // site_logo 不是场景变量（不进 VARIABLES 白名单），只用于模板的 {{#site_logo}} 区段
        $values['site_logo'] = trim((string) ($variables['site_logo'] ?? ''));
        if ($values['site_logo'] === '') {
            $values['site_logo'] = (string) (SiteConfigPayload::payload()['site_logo'] ?? '');
        }

        $values['customer_name'] = $values['customer_name'] !== ''
            ? $values['customer_name']
            : ($recipientName !== '' ? $recipientName : '客户');

        foreach (MessageTypeCatalog::RECIPIENT_NAME_ALIASES as $alias) {
            if (($values[$alias] ?? '') === '' && $recipientName !== '') {
                $values[$alias] = $recipientName;
            }
        }

        return $values;
    }
}
