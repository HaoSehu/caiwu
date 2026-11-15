<?php

namespace App\Support;

class AdminPermissions
{
    public const ALL = '*';

    public const DASHBOARD_VIEW = 'dashboard.view';

    public const USER_LIST = 'user.list';

    public const USER_DETAIL = 'user.detail';

    public const USER_MANAGE = 'user.manage';

    public const USER_LOGIN_AS = 'user.login_as';

    public const USER_RECHARGE = 'user.recharge';

    public const VERIFICATION_LIST = 'verification.list';

    public const VERIFICATION_UNBIND = 'verification.unbind';

    public const ORDER_LIST = 'order.list';

    public const ORDER_DETAIL = 'order.detail';

    // 专用权限码：订单补录属资金写入，默认不下发任何内置角色，避免随 order.manage 静默提权
    public const ORDER_MANUAL_ENTRY = 'order.manual_entry';

    // 订单写操作权限码：管理端订单取消（POST /orders/{order}/cancellations）由它把关，
    // 同时经 impliedPermissions 下发 order.list/order.detail。
    public const ORDER_MANAGE = 'order.manage';

    public const INVOICE_LIST = 'invoice.list';

    public const INVOICE_DETAIL = 'invoice.detail';

    public const INVOICE_MANAGE = 'invoice.manage';

    // 专用权限码：账单补录属资金写入，默认不下发任何内置角色，避免随 invoice.manage 静默提权
    public const INVOICE_MANUAL_ENTRY = 'invoice.manual_entry';

    public const TICKET_LIST = 'ticket.list';

    public const TICKET_REPLY = 'ticket.reply';

    public const TICKET_MANAGE = 'ticket.manage';

    public const PRODUCT_LIST = 'product.list';

    public const PRODUCT_MANAGE = 'product.manage';

    public const PRODUCT_SYNC = 'product.sync';

    // 发布治理：编辑与发布分权。发布/回滚属高风险动作，需与 product.manage 分开授予，
    // 否则任何能改商品的人都能绕过审批直接把配置推到线上。
    public const RELEASE_LIST = 'release.list';

    public const RELEASE_PUBLISH = 'release.publish';

    public const RELEASE_ROLLBACK = 'release.rollback';

    public const RELEASE_APPROVE = 'release.approve';

    // 券生命周期权限与商品目录解耦：运营只读岗可用 coupon.list，
    // 日常运营面 coupon.manage，定向发放与预留的高额发放独立审计。
    // 面额阈值体系后置，coupon.high_value_grant 先注册预留（暂不挂校验入口）。
    public const COUPON_LIST = 'coupon.list';

    public const COUPON_MANAGE = 'coupon.manage';

    public const COUPON_GRANT = 'coupon.grant';

    public const COUPON_HIGH_VALUE_GRANT = 'coupon.high_value_grant';

    public const SUPPLIER_LIST = 'supplier.list';

    public const SUPPLIER_DETAIL = 'supplier.detail';

    public const SUPPLIER_MANAGE = 'supplier.manage';

    public const SUPPLIER_SYNC = 'supplier.sync';

    public const SUPPLIER_SECRET_REVEAL = 'supplier.secret_reveal';

    public const SETTINGS_VIEW = 'settings.view';

    public const SETTINGS_MANAGE = 'settings.manage';

    public const SETTINGS_SECRET_REVEAL = 'settings.secret_reveal';

    public const DATABASE_VIEW = 'database.view';

    public const DATABASE_MANAGE = 'database.manage';

    public const INTEGRATION_PLUGIN_VIEW = 'integration_plugin.view';

    public const INTEGRATION_PLUGIN_MANAGE = 'integration_plugin.manage';

    public const INTEGRATION_PLUGIN_TEST = 'integration_plugin.test';

    public const INTEGRATION_PLUGIN_SECRET_REVEAL = 'integration_plugin.secret_reveal';

    public const SCHEDULE_VIEW = 'schedule.view';

    public const SCHEDULE_TRIGGER = 'schedule.trigger';

    public const SCHEDULE_RETRY = 'schedule.retry';

    // 专用权限码：队列任务删除/清空属破坏性运维操作，默认不下发任何内置角色，仅 super_admin 可授权
    public const SCHEDULE_QUEUE_MANAGE = 'schedule.queue_manage';

    public const SITE_VIEW = 'site.view';

    public const SITE_MANAGE = 'site.manage';

    public const LOG_LIST = 'log.list';

    public const LOG_MANAGE = 'log.manage';

    public const REFERRAL_LIST = 'referral.list';

    public const FINANCE_REPORT = 'finance.report';

    // 专用权限码：补录红字冲抵属资金纠错写入，默认不下发任何内置角色，仅 super_admin 可授权
    public const FINANCE_MANUAL_REVERSAL = 'finance.manual_reversal';

    // 专用权限码：退款标记仅登记线下已退款事实（不动资金），默认不下发任何内置角色，仅 super_admin 可授权
    public const FINANCE_REFUND = 'finance.refund';

    public const FINANCE_WITHDRAW = 'finance.withdraw';

    public const MEMBER_LEVEL_MANAGE = 'member_level.manage';

    public const MEMBER_LEVEL_LIST = 'member_level.list';

    public const PROMOTION_AMBASSADOR_MANAGE = 'promotion_ambassador.manage';

    public const PROMOTION_AMBASSADOR_LIST = 'promotion_ambassador.list';

    public const REFERRAL_WITHDRAWAL_LIST = 'referral_withdrawal.list';

    public const CONTENT_LIST = 'content.list';

    public const CONTENT_MANAGE = 'content.manage';

    public const STAFF_LIST = 'staff.list';

    public const STAFF_MANAGE = 'staff.manage';

    public const ROLE_LIST = 'role.list';

    public const ROLE_MANAGE = 'role.manage';

    public const PERMISSION_LIST = 'permission.list';

    public const PRIVACY_VIEW_RAW = 'privacy.view_raw';

    /**
     * @return array<string, string[]>
     */
    public static function builtInRolePermissions(): array
    {
        return [
            'super_admin' => [self::ALL],
            'admin' => self::adminDefaultPermissions(),
            'visitor' => self::visitorPermissions(),
        ];
    }

    /**
     * @return array<string, string>
     */
    public static function builtInRoleLabels(): array
    {
        return [
            'super_admin' => '超级管理员',
            'admin' => '普通管理员',
            'visitor' => '访客',
        ];
    }

    /**
     * @return string[]
     */
    public static function builtInRoleNames(): array
    {
        return array_keys(self::builtInRoleLabels());
    }

    public static function isBuiltInRoleName(?string $roleName): bool
    {
        return in_array(trim((string) $roleName), self::builtInRoleNames(), true);
    }

    /**
     * @return string[]
     */
    public static function visitorPermissions(): array
    {
        return [
            self::DASHBOARD_VIEW,
            self::USER_LIST,
            self::USER_DETAIL,
            self::VERIFICATION_LIST,
            self::ORDER_LIST,
            self::ORDER_DETAIL,
            self::INVOICE_LIST,
            self::INVOICE_DETAIL,
            self::TICKET_LIST,
            self::PRODUCT_LIST,
            self::SUPPLIER_LIST,
            self::SUPPLIER_DETAIL,
            self::SETTINGS_VIEW,
            self::INTEGRATION_PLUGIN_VIEW,
            self::SCHEDULE_VIEW,
            self::SITE_VIEW,
            self::LOG_LIST,
            self::REFERRAL_LIST,
            self::REFERRAL_WITHDRAWAL_LIST,
            self::FINANCE_REPORT,
            self::MEMBER_LEVEL_LIST,
            self::CONTENT_LIST,
            self::STAFF_LIST,
            self::ROLE_LIST,
            self::PERMISSION_LIST,
            // 短信只读监控：访客可看全局监控，但不含账户调整与签名审核
            self::SMS_MONITOR_VIEW,
        ];
    }

    /**
     * @return string[]
     */
    public static function adminDefaultPermissions(): array
    {
        return array_values(array_unique(array_merge(self::visitorPermissions(), [
            self::USER_MANAGE,
            self::VERIFICATION_UNBIND,
            self::ORDER_MANAGE,
            self::INVOICE_MANAGE,
            self::TICKET_REPLY,
            self::TICKET_MANAGE,
            self::PRODUCT_MANAGE,
            self::PRODUCT_SYNC,
            self::SUPPLIER_MANAGE,
            self::SUPPLIER_SYNC,
            self::SITE_MANAGE,
            self::REFERRAL_LIST,
            self::MEMBER_LEVEL_MANAGE,
            self::CONTENT_MANAGE,
            // 短信运营面：账户管理、签名/模板审核、通道与全局配置。
            // sms_package.adjust（发放/扣减资源包）刻意不在此列，仅 super_admin 可授权。
            self::SMS_ACCOUNT_LIST,
            self::SMS_ACCOUNT_MANAGE,
            self::SMS_SIGNATURE_REVIEW,
            self::SMS_TEMPLATE_REVIEW,
            self::SMS_TEMPLATE_MANAGE,
            self::SMS_CHANNEL_MANAGE,
            self::SMS_SETTINGS_MANAGE,
            self::SMS_SIGNATURE_BLACKLIST_MANAGE,
        ])));
    }

    /**
     * @return string[]
     */
    public static function resolveRolePermissions(?string $roleName, array $storedPermissions = []): array
    {
        $builtInPermissions = self::builtInRolePermissions()[trim((string) $roleName)] ?? null;
        $permissions = $builtInPermissions !== null
            ? $builtInPermissions
            : self::normalize($storedPermissions);

        if (in_array(self::ALL, $permissions, true)) {
            return [self::ALL];
        }

        $expanded = [];
        foreach ($permissions as $permission) {
            $expanded[$permission] = true;

            foreach (self::impliedPermissions($permission) as $implied) {
                $expanded[$implied] = true;
            }
        }

        return array_keys($expanded);
    }

    /**
     * @return string[]
     */
    public static function impliedPermissions(string $permission): array
    {
        return match ($permission) {
            self::USER_MANAGE => [self::USER_LIST, self::USER_DETAIL],
            self::ORDER_MANAGE => [self::ORDER_LIST, self::ORDER_DETAIL],
            self::INVOICE_MANAGE => [self::INVOICE_LIST, self::INVOICE_DETAIL],
            self::TICKET_MANAGE => [self::TICKET_LIST, self::TICKET_REPLY],
            self::PRODUCT_MANAGE => [self::PRODUCT_LIST],
            self::PRODUCT_SYNC => [self::PRODUCT_LIST],
            self::COUPON_MANAGE => [self::COUPON_LIST],
            self::COUPON_GRANT => [self::COUPON_LIST],
            self::COUPON_HIGH_VALUE_GRANT => [self::COUPON_LIST],
            self::SUPPLIER_DETAIL => [self::SUPPLIER_LIST],
            self::SUPPLIER_MANAGE => [self::SUPPLIER_LIST, self::SUPPLIER_DETAIL],
            self::SUPPLIER_SYNC => [self::SUPPLIER_LIST, self::SUPPLIER_DETAIL],
            self::SETTINGS_MANAGE => [self::SETTINGS_VIEW],
            self::DATABASE_MANAGE => [self::DATABASE_VIEW],
            self::INTEGRATION_PLUGIN_MANAGE => [self::INTEGRATION_PLUGIN_VIEW],
            self::INTEGRATION_PLUGIN_TEST => [self::INTEGRATION_PLUGIN_VIEW],
            self::SCHEDULE_TRIGGER => [self::SCHEDULE_VIEW],
            self::SCHEDULE_RETRY => [self::SCHEDULE_VIEW],
            self::SCHEDULE_QUEUE_MANAGE => [self::SCHEDULE_VIEW],
            self::SITE_MANAGE => [self::SITE_VIEW],
            self::LOG_MANAGE => [self::LOG_LIST],
            self::MEMBER_LEVEL_MANAGE => [self::MEMBER_LEVEL_LIST],
            self::PROMOTION_AMBASSADOR_MANAGE => [self::PROMOTION_AMBASSADOR_LIST],
            self::CONTENT_MANAGE => [self::CONTENT_LIST],
            self::STAFF_MANAGE => [self::STAFF_LIST],
            self::ROLE_MANAGE => [self::ROLE_LIST, self::PERMISSION_LIST],
            default => [],
        };
    }

    /**
     * @return string[]
     */
    private static function normalize(array $permissions): array
    {
        return array_values(array_filter(array_map(
            static fn (mixed $permission) => is_string($permission) ? trim($permission) : '',
            $permissions
        )));
    }

    /*
     * 短信服务（商品化短信）运营权限。
     *
     * 发送侧是租户自助能力（/v2/client/sms/*）与开放 API（scope），不占管理端权限码；
     * 这里只覆盖平台运营面：账户、签名审核、全局监控、通道、全局配置与定价。
     */
    public const SMS_ACCOUNT_LIST = 'sms_account.list';

    public const SMS_ACCOUNT_MANAGE = 'sms_account.manage';

    /**
     * 专用权限码：发放/扣减租户资源包属资金/资产写入，默认不下发任何内置角色，
     * 避免随 sms_account.manage 静默提权（对齐 ORDER_MANUAL_ENTRY 口径）。
     */
    public const SMS_PACKAGE_ADJUST = 'sms_package.adjust';

    public const SMS_SIGNATURE_REVIEW = 'sms_signature.review';

    /** 租户模板审核（通过/驳回/下线/同步运营商）。 */
    public const SMS_TEMPLATE_REVIEW = 'sms_template.review';

    /** 平台免审核模板维护（新增/编辑/删除）。 */
    public const SMS_TEMPLATE_MANAGE = 'sms_template.manage';

    public const SMS_MONITOR_VIEW = 'sms_monitor.view';

    public const SMS_CHANNEL_MANAGE = 'sms_channel.manage';

    public const SMS_SETTINGS_MANAGE = 'sms_settings.manage';

    /** 签名黑名单维护：新建/编辑/删除「包含」「精准」拦截关键词。 */
    public const SMS_SIGNATURE_BLACKLIST_MANAGE = 'sms_signature_blacklist.manage';
}
