#!/usr/bin/env node
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'

const MAPPINGS = [
  // 官网（先具体后通用）
  ['/api/v2/site/product-groups', '/api/v1/site/product_groups'],
  ['/api/v2/site/product-types', '/api/v1/site/product_types'],
  ['/api/v2/site/product-purchase-context', '/api/v1/site/purchase_context'],
  ['/api/v2/site/products/', '/api/v1/site/products/'],
  ['/api/v2/site/products', '/api/v1/site/products'],
  ['/api/v2/site/notices', '/api/v1/site/articles'],
  ['/api/v2/site/help-articles', '/api/v1/site/articles'],
  ['/api/v2/site/content', '/api/v1/site/content'],
  ['/api/v2/site/home', '/api/v1/site/home'],
  ['/api/v2/site/config', '/api/v1/site/config'],
  ['/api/v2/site', '/api/v1/site'],
  // 管理端（先具体后通用）
  ['/api/v2/admin/invoices', '/api/v1/admin/billing/invoices'],
  ['/api/v2/admin/orders', '/api/v1/admin/billing/orders'],
  ['/api/v2/admin/users', '/api/v1/admin/identity/users'],
  ['/api/v2/admin/verifications', '/api/v1/admin/identity/verifications'],
  ['/api/v2/admin/member-levels', '/api/v1/admin/member_levels'],
  ['/api/v2/admin/marketing-product-groups', '/api/v1/admin/marketing_groups'],
  ['/api/v2/admin/coupon-campaigns', '/api/v1/admin/coupon_campaigns'],
  ['/api/v2/admin/notification-templates', '/api/v1/admin/notification/templates'],
  ['/api/v2/admin/message-scenes', '/api/v1/admin/message_scenes'],
  ['/api/v2/admin/schedule-queue-jobs', '/api/v1/admin/schedule_queue_jobs'],
  ['/api/v2/admin/schedule-triggers', '/api/v1/admin/schedules'],
  ['/api/v2/admin/schedules', '/api/v1/admin/schedules'],
  ['/api/v2/admin/suppliers', '/api/v1/admin/upstream/suppliers'],
  ['/api/v2/admin/integration-plugins', '/api/v1/admin/integration_plugins'],
  ['/api/v2/admin/plugins', '/api/v1/admin/integration_plugins'],
  ['/api/v2/admin/sms', '/api/v1/admin/sms'],
  ['/api/v2/admin/coupons', '/api/v1/admin/coupons'],
  ['/api/v2/admin/content', '/api/v1/admin/content'],
  ['/api/v2/admin/database', '/api/v1/admin/database'],
  ['/api/v2/admin/settings', '/api/v1/admin/settings'],
  ['/api/v2/admin/staff', '/api/v1/admin/staff'],
  ['/api/v2/admin/roles', '/api/v1/admin/roles'],
  ['/api/v2/admin/audit', '/api/v1/admin/audit'],
  ['/api/v2/admin/', '/api/v1/admin/'],
  ['/api/v2/admin', '/api/v1/admin'],
  // 控制台
  ['/api/v2/client/auth/info', '/api/v1/client/auth/me'],
  ['/api/v2/client/invoices', '/api/v1/client/billing/invoices'],
  ['/api/v2/client/orders', '/api/v1/client/billing/orders'],
  ['/api/v2/client/recharge', '/api/v1/client/recharges'],
  ['/api/v2/client/payments', '/api/v1/client/payments'],
  ['/api/v2/client/notices/unread-count', '/api/v1/client/notifications/unread_count'],
  ['/api/v2/client/notifications/unread-count', '/api/v1/client/notifications/unread_count'],
  ['/api/v2/client/notices', '/api/v1/client/notices'],
  ['/api/v2/client/api-keys', '/api/v1/client/api_keys'],
  ['/api/v2/client/referral/account-logs', '/api/v1/client/referral/ledger_entries'],
  ['/api/v2/client/referral/direct-referrals', '/api/v1/client/referral/direct_referrals'],
  ['/api/v2/client/referral', '/api/v1/client/referral'],
  ['/api/v2/client/auth/alipay-account', '/api/v1/client/auth/alipay_account'],
  ['/api/v2/client/verification', '/api/v1/client/verification'],
  ['/api/v2/client/', '/api/v1/client/'],
  ['/api/v2/client', '/api/v1/client'],
  // 通用兜底
  ['**/v2/', '**/api/v1/'],
  ['/v2/', '/api/v1/'],
  ['\\/api\\/v2\\/', '\\/api\\/v1\\/'],
]

const roots = process.argv.slice(2)
if (roots.length === 0) {
  console.error('用法: migrate-e2e-paths.mjs <e2e-dir...>')
  process.exit(2)
}

const files = []
function walk(dir) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) walk(full)
    else if (/\.(ts|js|mjs)$/.test(entry.name)) files.push(full)
  }
}
for (const root of roots) walk(path.resolve(root))

let changed = 0
for (const file of files) {
  let text = fs.readFileSync(file, 'utf8')
  const original = text
  for (const [from, to] of MAPPINGS) {
    text = text.split(from).join(to)
  }
  if (text !== original) {
    fs.writeFileSync(file, text, 'utf8')
    changed += 1
  }
}
console.log(`迁移 ${changed} 个 e2e 文件（共 ${files.length} 个）`)