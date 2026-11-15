export const AdminPermissions = {
  ALL: '*',
  DASHBOARD_VIEW: 'dashboard.view',
  USER_LIST: 'user.list',
  USER_DETAIL: 'user.detail',
  USER_MANAGE: 'user.manage',
  USER_LOGIN_AS: 'user.login_as',
  USER_RECHARGE: 'user.recharge',
  VERIFICATION_LIST: 'verification.list',
  VERIFICATION_UNBIND: 'verification.unbind',
  ORDER_LIST: 'order.list',
  ORDER_DETAIL: 'order.detail',
  ORDER_MANAGE: 'order.manage',
  // 专用权限码：订单/账单补录属资金写入，默认不下发任何内置角色（与后端 AdminPermissions 保持一致）
  ORDER_MANUAL_ENTRY: 'order.manual_entry',
  INVOICE_LIST: 'invoice.list',
  INVOICE_DETAIL: 'invoice.detail',
  INVOICE_MANAGE: 'invoice.manage',
  INVOICE_MANUAL_ENTRY: 'invoice.manual_entry',
  TICKET_LIST: 'ticket.list',
  TICKET_REPLY: 'ticket.reply',
  TICKET_MANAGE: 'ticket.manage',
  PRODUCT_LIST: 'product.list',
  PRODUCT_MANAGE: 'product.manage',
  PRODUCT_SYNC: 'product.sync',
  // 券生命周期权限与商品目录解耦（与后端 AdminPermissions 保持一致）；coupon.grant /
  // coupon.high_value_grant 为预置权限码，高额阈值体系后置暂不启用校验入口
  COUPON_LIST: 'coupon.list',
  COUPON_MANAGE: 'coupon.manage',
  COUPON_GRANT: 'coupon.grant',
  COUPON_HIGH_VALUE_GRANT: 'coupon.high_value_grant',
  SUPPLIER_LIST: 'supplier.list',
  SUPPLIER_DETAIL: 'supplier.detail',
  SUPPLIER_MANAGE: 'supplier.manage',
  SUPPLIER_SYNC: 'supplier.sync',
  SUPPLIER_SECRET_REVEAL: 'supplier.secret_reveal',
  // 短信运营面（与 backend/app/Support/AdminPermissions.php 对齐）。
  // sms_package.adjust 是资产写入，后端只下发给 super_admin，前端也不进默认角色。
  SMS_ACCOUNT_LIST: 'sms_account.list',
  SMS_ACCOUNT_MANAGE: 'sms_account.manage',
  SMS_PACKAGE_ADJUST: 'sms_package.adjust',
  SMS_SIGNATURE_REVIEW: 'sms_signature.review',
  SMS_TEMPLATE_REVIEW: 'sms_template.review',
  SMS_TEMPLATE_MANAGE: 'sms_template.manage',
  SMS_MONITOR_VIEW: 'sms_monitor.view',
  SMS_CHANNEL_MANAGE: 'sms_channel.manage',
  SMS_SETTINGS_MANAGE: 'sms_settings.manage',
  // 签名黑名单：平台级风控词，租户新建/改名时拦截
  SMS_SIGNATURE_BLACKLIST_MANAGE: 'sms_signature_blacklist.manage',
  SETTINGS_VIEW: 'settings.view',
  SETTINGS_MANAGE: 'settings.manage',
  SETTINGS_SECRET_REVEAL: 'settings.secret_reveal',
  DATABASE_VIEW: 'database.view',
  DATABASE_MANAGE: 'database.manage',
  INTEGRATION_PLUGIN_VIEW: 'integration_plugin.view',
  INTEGRATION_PLUGIN_MANAGE: 'integration_plugin.manage',
  INTEGRATION_PLUGIN_TEST: 'integration_plugin.test',
  INTEGRATION_PLUGIN_SECRET_REVEAL: 'integration_plugin.secret_reveal',
  SCHEDULE_VIEW: 'schedule.view',
  SCHEDULE_TRIGGER: 'schedule.trigger',
  // 专用权限码：队列任务删除/清空属破坏性运维操作，默认不下发任何内置角色（与后端 AdminPermissions 保持一致）
  SCHEDULE_QUEUE_MANAGE: 'schedule.queue_manage',
  SITE_VIEW: 'site.view',
  SITE_MANAGE: 'site.manage',
  LOG_LIST: 'log.list',
  LOG_MANAGE: 'log.manage',
  REFERRAL_LIST: 'referral.list',
  FINANCE_REPORT: 'finance.report',
  FINANCE_WITHDRAW: 'finance.withdraw',
  // 专用权限码：补录红字冲抵属资金纠错写入，默认不下发任何内置角色（与后端 AdminPermissions 保持一致）
  FINANCE_MANUAL_REVERSAL: 'finance.manual_reversal',
  // 专用权限码：退款标记仅登记线下已退款事实（不动资金），默认不下发任何内置角色（与后端 AdminPermissions 保持一致）
  FINANCE_REFUND: 'finance.refund',
  REFERRAL_WITHDRAWAL_LIST: 'referral_withdrawal.list',
  MEMBER_LEVEL_LIST: 'member_level.list',
  MEMBER_LEVEL_MANAGE: 'member_level.manage',
  // 推广大使档位：默认不下发任何内置角色，与后端 AdminPermissions 保持一致
  PROMOTION_AMBASSADOR_LIST: 'promotion_ambassador.list',
  PROMOTION_AMBASSADOR_MANAGE: 'promotion_ambassador.manage',
  CONTENT_LIST: 'content.list',
  CONTENT_MANAGE: 'content.manage',
  STAFF_LIST: 'staff.list',
  STAFF_MANAGE: 'staff.manage',
  ROLE_LIST: 'role.list',
  ROLE_MANAGE: 'role.manage',
  PERMISSION_LIST: 'permission.list',
  PRIVACY_VIEW_RAW: 'privacy.view_raw',
} as const;

export type AdminPermissionCode = (typeof AdminPermissions)[keyof typeof AdminPermissions];

export const BUILTIN_ROLE_CODES = ['super_admin', 'admin', 'visitor'] as const;

export type BuiltinRoleCode = (typeof BUILTIN_ROLE_CODES)[number];

export const BUILTIN_ROLE_LABELS: Record<BuiltinRoleCode, string> = {
  super_admin: '超级管理员',
  admin: '普通管理员',
  visitor: '访客',
};

export const VISITOR_PERMISSION_CODES = [
  AdminPermissions.DASHBOARD_VIEW,
  AdminPermissions.USER_LIST,
  AdminPermissions.USER_DETAIL,
  AdminPermissions.VERIFICATION_LIST,
  AdminPermissions.ORDER_LIST,
  AdminPermissions.ORDER_DETAIL,
  AdminPermissions.INVOICE_LIST,
  AdminPermissions.INVOICE_DETAIL,
  AdminPermissions.TICKET_LIST,
  AdminPermissions.PRODUCT_LIST,
  AdminPermissions.SUPPLIER_LIST,
  AdminPermissions.SUPPLIER_DETAIL,
  AdminPermissions.SETTINGS_VIEW,
  AdminPermissions.INTEGRATION_PLUGIN_VIEW,
  AdminPermissions.SCHEDULE_VIEW,
  AdminPermissions.SITE_VIEW,
  AdminPermissions.LOG_LIST,
  AdminPermissions.REFERRAL_LIST,
  AdminPermissions.REFERRAL_WITHDRAWAL_LIST,
  AdminPermissions.FINANCE_REPORT,
  AdminPermissions.MEMBER_LEVEL_LIST,
  AdminPermissions.CONTENT_LIST,
  AdminPermissions.STAFF_LIST,
  AdminPermissions.ROLE_LIST,
  AdminPermissions.PERMISSION_LIST,
] as const;

export const ADMIN_DEFAULT_PERMISSION_CODES = [
  ...VISITOR_PERMISSION_CODES,
  AdminPermissions.USER_MANAGE,
  AdminPermissions.VERIFICATION_UNBIND,
  AdminPermissions.ORDER_MANAGE,
  AdminPermissions.INVOICE_MANAGE,
  AdminPermissions.TICKET_REPLY,
  AdminPermissions.TICKET_MANAGE,
  AdminPermissions.PRODUCT_MANAGE,
  AdminPermissions.PRODUCT_SYNC,
  AdminPermissions.SUPPLIER_MANAGE,
  AdminPermissions.SUPPLIER_SYNC,
  AdminPermissions.SITE_MANAGE,
  AdminPermissions.REFERRAL_LIST,
  AdminPermissions.MEMBER_LEVEL_MANAGE,
  AdminPermissions.CONTENT_MANAGE,
] as const;

export function isBuiltinRoleCode(value?: string | null): value is BuiltinRoleCode {
  return BUILTIN_ROLE_CODES.includes(String(value || '') as BuiltinRoleCode);
}

export function impliedPermissions(permission: string): string[] {
  switch (permission) {
    case AdminPermissions.USER_MANAGE:
      return [AdminPermissions.USER_LIST, AdminPermissions.USER_DETAIL];
    case AdminPermissions.ORDER_MANAGE:
      return [AdminPermissions.ORDER_LIST, AdminPermissions.ORDER_DETAIL];
    case AdminPermissions.INVOICE_MANAGE:
      return [AdminPermissions.INVOICE_LIST, AdminPermissions.INVOICE_DETAIL];
    case AdminPermissions.TICKET_MANAGE:
      return [AdminPermissions.TICKET_LIST, AdminPermissions.TICKET_REPLY];
    case AdminPermissions.PRODUCT_MANAGE:
    case AdminPermissions.PRODUCT_SYNC:
      return [AdminPermissions.PRODUCT_LIST];
    case AdminPermissions.COUPON_MANAGE:
    case AdminPermissions.COUPON_GRANT:
    case AdminPermissions.COUPON_HIGH_VALUE_GRANT:
      return [AdminPermissions.COUPON_LIST];
    case AdminPermissions.SUPPLIER_DETAIL:
      return [AdminPermissions.SUPPLIER_LIST];
    case AdminPermissions.SUPPLIER_MANAGE:
    case AdminPermissions.SUPPLIER_SYNC:
      return [AdminPermissions.SUPPLIER_LIST, AdminPermissions.SUPPLIER_DETAIL];
    case AdminPermissions.SETTINGS_MANAGE:
      return [AdminPermissions.SETTINGS_VIEW];
    case AdminPermissions.DATABASE_MANAGE:
      return [AdminPermissions.DATABASE_VIEW];
    case AdminPermissions.INTEGRATION_PLUGIN_MANAGE:
    case AdminPermissions.INTEGRATION_PLUGIN_TEST:
      return [AdminPermissions.INTEGRATION_PLUGIN_VIEW];
    case AdminPermissions.SCHEDULE_TRIGGER:
      return [AdminPermissions.SCHEDULE_VIEW];
    case AdminPermissions.SCHEDULE_QUEUE_MANAGE:
      return [AdminPermissions.SCHEDULE_VIEW];
    case AdminPermissions.SITE_MANAGE:
      return [AdminPermissions.SITE_VIEW];
    case AdminPermissions.LOG_MANAGE:
      return [AdminPermissions.LOG_LIST];
    case AdminPermissions.MEMBER_LEVEL_MANAGE:
      return [AdminPermissions.MEMBER_LEVEL_LIST];
    case AdminPermissions.PROMOTION_AMBASSADOR_MANAGE:
      return [AdminPermissions.PROMOTION_AMBASSADOR_LIST];
    case AdminPermissions.CONTENT_MANAGE:
      return [AdminPermissions.CONTENT_LIST];
    case AdminPermissions.STAFF_MANAGE:
      return [AdminPermissions.STAFF_LIST];
    case AdminPermissions.ROLE_MANAGE:
      return [AdminPermissions.ROLE_LIST, AdminPermissions.PERMISSION_LIST];
    case AdminPermissions.SMS_ACCOUNT_MANAGE:
      return [AdminPermissions.SMS_ACCOUNT_LIST];
    case AdminPermissions.SMS_CHANNEL_MANAGE:
    case AdminPermissions.SMS_SETTINGS_MANAGE:
    case AdminPermissions.SMS_SIGNATURE_REVIEW:
    case AdminPermissions.SMS_TEMPLATE_REVIEW:
    case AdminPermissions.SMS_TEMPLATE_MANAGE:
    case AdminPermissions.SMS_PACKAGE_ADJUST:
    case AdminPermissions.SMS_SIGNATURE_BLACKLIST_MANAGE:
      return [AdminPermissions.SMS_ACCOUNT_LIST];
    default:
      return [];
  }
}

export function permissionImplies(granted: string, required: string): boolean {
  return granted === AdminPermissions.ALL || granted === required || impliedPermissions(granted).includes(required);
}

export function hasPermissionInList(permissions: string[] | undefined | null, required: string): boolean {
  return (permissions || []).some((permission) => permissionImplies(permission, required));
}
