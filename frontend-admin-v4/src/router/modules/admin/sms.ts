import type { RouteRecordRaw } from 'vue-router';

import { AdminPermissions } from '@/constants/permissions';

/**
 * 短信运营面路由（管理端）。
 *
 * 租户自助发送在 console，不在这里；管理端只做平台侧：
 * 账户与资源包调整、签名审核、全局监控、通道、全局设置。
 */
export const smsRoutes: RouteRecordRaw[] = [
  {
    path: 'sms/accounts',
    name: 'AdminSmsAccounts',
    component: () => import('@/pages/sms/accounts/index.vue'),
    meta: {
      title: { zh_CN: '短信账户', en_US: 'SMS Accounts' },
      permission: AdminPermissions.SMS_ACCOUNT_LIST,
      keepAliveName: 'AdminSmsAccounts',
    },
  },
  {
    path: 'sms/signatures',
    name: 'AdminSmsSignatures',
    component: () => import('@/pages/sms/signatures/index.vue'),
    meta: {
      title: { zh_CN: '签名审核', en_US: 'SMS Signatures' },
      permission: AdminPermissions.SMS_SIGNATURE_REVIEW,
    },
  },
  {
    path: 'sms/templates',
    name: 'AdminSmsTemplates',
    component: () => import('@/pages/sms/templates/index.vue'),
    meta: {
      title: { zh_CN: '模板管理', en_US: 'SMS Templates' },
      permission: AdminPermissions.SMS_TEMPLATE_REVIEW,
    },
  },
  {
    path: 'sms/signature-blacklists',
    name: 'AdminSmsSignatureBlacklists',
    component: () => import('@/pages/sms/signature-blacklists/index.vue'),
    meta: {
      title: { zh_CN: '签名黑名单', en_US: 'SMS Signature Blacklist' },
      permission: AdminPermissions.SMS_SIGNATURE_BLACKLIST_MANAGE,
    },
  },
  {
    path: 'sms/monitor',
    name: 'AdminSmsMonitor',
    component: () => import('@/pages/sms/monitor/index.vue'),
    meta: {
      title: { zh_CN: '短信监控', en_US: 'SMS Monitor' },
      permission: AdminPermissions.SMS_MONITOR_VIEW,
    },
  },
  {
    path: 'sms/channels',
    name: 'AdminSmsChannels',
    component: () => import('@/pages/sms/channels/index.vue'),
    meta: {
      title: { zh_CN: '短信通道', en_US: 'SMS Channels' },
      permission: AdminPermissions.SMS_CHANNEL_MANAGE,
    },
  },
  {
    path: 'sms/settings',
    name: 'AdminSmsSettings',
    component: () => import('@/pages/sms/settings/index.vue'),
    meta: {
      title: { zh_CN: '短信设置', en_US: 'SMS Settings' },
      permission: AdminPermissions.SMS_SETTINGS_MANAGE,
    },
  },
];
