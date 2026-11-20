<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 预置平台免审核短信模板（2026-11-15）。
 *
 * 这 28 条是运营侧要「预留」的通用文案：租户不用提交审核，直接在发送时选模板 ID 即可。
 * 只有平台模板会以「内置」形式预置；租户模板仍走「提交 → 平台审核 → 运营商审核」。
 *
 * 幂等口径：以**名称**判重（编码已下线，名称是运营识别模板的唯一标签）。
 * 已存在同名平台模板时跳过，不覆盖运营改过的正文。
 *
 * 变量语法沿用系统旧的单花括号 `{invoiceid}`：`SmsTemplate::extractVariables()` 同时识别
 * `{var}` 与 `${var}`，发送时按 `variables` 渲染，不需要在这里改写。
 */
return new class extends Migration
{
    /**
     * 内置模板：type 作为模板名称，var 作为正文。
     *
     * @var list<array{type: string, var: string, name: string}>
     */
    private const TEMPLATES = [
        ['type' => '账单支付', 'name' => 'invoice_pay', 'var' => '您好，您已成功支付账单号{invoiceid}，账单金额{total}，谢谢支持！'],
        ['type' => '账单支付逾期', 'name' => 'invoice_overdue_pay', 'var' => '您有一笔账单已过期，账单号{invoiceid}，金额{total}，请及时关注！'],
        ['type' => '提交工单', 'name' => 'submit_ticket', 'var' => '您好，我们已经收到您提交的工单：{subject}。团队将火速处理您的问题，请耐心等待！'],
        ['type' => '工单回复', 'name' => 'ticket_reply', 'var' => '您提交的工单{subject}有新的回复，请注意查收！'],
        ['type' => '产品暂停', 'name' => 'host_suspend', 'var' => '您好，您购买的产品{product_name}由于{description}的缘故，现已被暂停所有功能，如需恢复使用，请尽快处理！'],
        ['type' => '未支付账单', 'name' => 'unpay_invoice', 'var' => '您好，您已成功支付账单号{invoiceid}，账单金额{total}没有支付。'],
        ['type' => '发送验证码', 'name' => 'send_code', 'var' => '您的验证码{code}，该验证码5分钟内有效,请勿泄漏于他人。'],
        ['type' => '登录短信提醒', 'name' => 'login_sms_remind', 'var' => '您好，您的账号在{time}时间登录。如您未曾尝试登录，请立即更改登录密码，以防账号被盗。'],
        ['type' => '订单退款', 'name' => 'order_refund', 'var' => '您好，您的订单{order_id}，金额{order_total_fee}已退款，请及时关注！'],
        ['type' => '订单支付提醒(客户)', 'name' => 'invoice_payment_confirmation', 'var' => '您的订单（编号{order_id}）已经完成付款，付款金额为：{order_total_fee}。'],
        ['type' => '账单未付款提醒', 'name' => 'second_renew_product_reminder', 'var' => '您购买的产品{product_name}（主机名{hostname}）将于{product_end_time}到期。为了保证届时可以正常使用，请在产品到期之前先行续费。'],
        ['type' => '自动生成续费账单提醒', 'name' => 'renew_product_reminder', 'var' => '您购买的产品{product_name}（主机名{hostname}）将于{product_end_time}到期。为了保证届时可以正常使用，请在产品到期之前先行续费。'],
        ['type' => '第3次逾期提醒', 'name' => 'third_invoice_payment_reminder', 'var' => '您在{product_first_time}订购的{product_name}产品（主机名：{hostname}）支付尚未完成，暂时无法开通。为了避免订单过期，请您及时付款！'],
        ['type' => '第2次逾期提醒', 'name' => 'second_invoice_payment_reminder', 'var' => '您在{product_first_time}订购的{product_name}产品（主机名：{hostname}）支付尚未完成，暂时无法开通。为了避免订单过期，请您及时付款！'],
        ['type' => '第1次逾期提醒', 'name' => 'first_invoice_payment_reminder', 'var' => '您在{product_first_time}订购的{product_name}产品（主机名：{hostname}）支付尚未完成，暂时无法开通。为了避免订单过期，请您及时付款！'],
        ['type' => '下单提醒(客户)', 'name' => 'new_order_notice', 'var' => '您已成功下单，请及时付款，以免订单失效。以下为账单信息产品名称：{product_name}产品单价：{product_price}付款周期：{product_binlly_cycle}订单创建时间：{order_create_time}。'],
        ['type' => '产品开通提醒(用户)', 'name' => 'default_product_welcome', 'var' => '您好，您购买的产品 {product_name} 现已开通，购买时间：{product_first_time}，到期时间：{product_end_time}，付款周期：{product_binlly_cycle}，感谢使用！'],
        ['type' => '未续期产品删除提醒(用户)', 'name' => 'service_termination_notification', 'var' => '您购买的产品{product_name}（主机名：{hostname}）由于未能在指定时间内续费，已于{product_terminate_time}自动删除。对此造成的不便我们深表歉意，希望您能选择我们的其他产品。'],
        ['type' => '续费成功提醒(用户)', 'name' => 'service_unsuspension_notification', 'var' => '您购买的产品（{product_name}）现已续费成功，服务将持续至{product_end_time}，感谢您对我们的信赖！'],
        ['type' => '未实名暂停产品', 'name' => 'uncertify_reminder', 'var' => '您购买的产品：{product_name}，主机名（{hostname}）由于为实名认证的缘故，现已被暂停所有功能。如需恢复使用，请尽快进行实名认证，否则产品将会在{product_end_time}日自动删除。'],
        ['type' => '工单已开通提醒(客户)', 'name' => 'support_ticket_opened', 'var' => '我们已经收到您在{ticket_createtime}（时间）提交的工单：（{ticketnumber_tickettitle}）。团队将火速处理您的问题，请耐心等待！'],
        ['type' => '成功绑定提醒(客户)', 'name' => 'email_bond_notice', 'var' => '您好，您的账号已成功绑定！如有疑问，请联系客服。'],
        ['type' => '注册成功', 'name' => 'registration_success', 'var' => '您已成功注册账号，感谢您的使用。请完善账号个人信息并妥善保管，切勿向他人透漏登录密码！'],
        ['type' => '信用额账单提醒', 'name' => 'credit_limit_invoice_notice', 'var' => '您有一笔账单产生：账单号{invoiceid}，金额{total}元，请及时付款！以免相关产品被暂停。'],
        ['type' => '信用额账单逾期提醒', 'name' => 'credit_limit_invoice_payment_reminder', 'var' => '您好，您有一笔账单{invoiceid}，金额{total}未支付。'],
        ['type' => '信用额账单未支付暂停产品', 'name' => 'credit_limit_invoice_payment_reminder_host_suspend', 'var' => '您购买的产品：{product_name}，主机名（{hostname}）由于未在有效期内支付账单，请尽快支付！否则产品将会在{product_end_time}日自动删除。'],
        ['type' => '解除暂停提醒(用户)', 'name' => 'resume_use', 'var' => '您拥有的产品{product_name}现已解除暂停恢复使用，感谢您的支持！'],
        ['type' => '实名认证通过提醒（用户）', 'name' => 'realname_pass_remind', 'var' => '{username}，您提交的实名认证审核已通过！您可以登录平台查看审核结果。'],
        ['type' => '账号绑定提示（用户）', 'name' => 'binding_remind', 'var' => '尊敬的{username}，您好，您的账号已成功绑定，如非您本人操作，请立即更改登录密码，以防账号被盗。'],
    ];

    public function up(): void
    {
        if (! Schema::hasTable('sms_templates')) {
            return;
        }

        $now = now();

        foreach (self::TEMPLATES as $template) {
            $exists = DB::table('sms_templates')
                ->where('is_platform', true)
                ->where('name', $template['type'])
                ->exists();

            if ($exists) {
                continue;
            }

            DB::table('sms_templates')->insert([
                'user_id' => 0,
                'is_platform' => true,
                'name' => $template['type'],
                'scene' => $template['name'] === 'send_code' ? 'verify' : 'notify',
                'content' => $template['var'],
                'variables_json' => json_encode(self::extractVariables($template['var']), JSON_UNESCAPED_UNICODE),
                'remark' => '内置模板：'.$template['name'],
                'status' => 'approved',
                'reject_reason' => '',
                'provider_key' => '',
                'provider_template_id' => '',
                'provider_status' => '',
                'provider_status_text' => '',
                'provider_reason' => '',
                'reviewed_by' => null,
                'reviewed_at' => $now,
                'usage_count' => 0,
                'created_at' => $now,
                'updated_at' => $now,
            ]);
        }
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_templates')) {
            return;
        }

        // 只删本迁移预置的（按备注前缀），运营自建的同名模板不动
        DB::table('sms_templates')
            ->where('is_platform', true)
            ->where('remark', 'like', '内置模板：%')
            ->delete();
    }

    /**
     * 与 `SmsTemplate::extractVariables()` 同口径（迁移里不依赖模型，避免模型后续演进影响历史数据）。
     *
     * @return list<string>
     */
    private static function extractVariables(string $content): array
    {
        preg_match_all('/\$?\{([A-Za-z_][A-Za-z0-9_]*)\}/', $content, $matches);

        $names = array_values(array_unique($matches[1]));
        sort($names);

        return $names;
    }
};
