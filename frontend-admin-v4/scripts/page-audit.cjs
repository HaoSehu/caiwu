/**
 * v4 全量页面巡检：真实后端、真实会话，逐页打开并记录问题。
 *
 * 用法：
 *   node scripts/page-audit.cjs <account> <password> [--only=xxx]
 *
 * 产物：page-audit-report.json + 失败页截图（page-audit-shots/）
 */
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('@playwright/test');

const ORIGIN = process.env.AUDIT_ORIGIN || 'http://localhost:5200';
const ACCOUNT = process.argv[2] || '';
const PASSWORD = process.argv[3] || '';
const ONLY = (process.argv.find((a) => a.startsWith('--only=')) || '').split('=')[1] || '';

const ROUTES = [
  ['dashboard', '/admin/dashboard'],
  ['finance-orders', '/admin/finance/orders'],
  ['finance-orders-normal', '/admin/finance/orders/normal'],
  ['finance-orders-renewals', '/admin/finance/orders/renewals'],
  ['finance-orders-upgrades', '/admin/finance/orders/upgrades'],
  ['finance-invoices', '/admin/finance/invoices'],
  ['finance-recharges', '/admin/finance/recharges'],
  ['finance-new-customers', '/admin/finance/new-customers'],
  ['finance-product-income', '/admin/finance/product-income'],
  ['finance-renewals', '/admin/finance/renewals'],
  ['finance-upgrades', '/admin/finance/upgrades'],
  ['services', '/admin/services'],
  ['users', '/admin/users'],
  ['user-detail', '/admin/users/1'],
  ['user-verification', '/admin/users/verification'],
  ['tickets', '/admin/tickets'],
  ['products', '/admin/products'],
  ['product-create', '/admin/products/create'],
  ['product-edit', '/admin/products/1/edit'],
  ['traffic-packages', '/admin/products/traffic-packages'],
  ['specs', '/admin/specs'],
  ['cpu-models', '/admin/cpu-models'],
  ['coupons', '/admin/coupons'],
  ['coupon-campaigns', '/admin/coupon-campaigns'],
  ['member-levels', '/admin/member-levels'],
  ['marketing-groups', '/admin/marketing-groups'],
  ['promotion-ambassadors', '/admin/promotion-ambassadors'],
  ['referral', '/admin/referral'],
  ['referral-rewards', '/admin/referral/rewards'],
  ['referral-withdrawals', '/admin/referral/withdrawals'],
  ['content-notices', '/admin/content/notices'],
  ['content-notices-create', '/admin/content/notices/create'],
  ['content-help', '/admin/content/help'],
  ['content-help-create', '/admin/content/help/create'],
  ['media-library', '/admin/content/media-library'],
  ['site-info', '/admin/site-info'],
  ['site-hero', '/admin/site-hero'],
  ['notifications', '/admin/notifications'],
];

async function main() {
  if (!ACCOUNT || !PASSWORD) {
    console.error('用法: node scripts/page-audit.cjs <account> <password>');
    process.exit(2);
  }
  const targets = ROUTES.filter(([s]) => !ONLY || s.includes(ONLY));
  const browser = await chromium.launch();
  const ctx = await browser.newContext({ locale: 'zh-CN', viewport: { width: 1440, height: 900 } });
  const page = await ctx.newPage();

  await page.goto(`${ORIGIN}/admin/login`, { waitUntil: 'networkidle' });
  await page.getByPlaceholder('请输入管理员账号').fill(ACCOUNT);
  await page.getByPlaceholder('请输入密码').fill(PASSWORD);
  await page.getByRole('button', { name: '登录' }).first().click();
  await page.waitForTimeout(3500);
  if (page.url().includes('/login')) {
    console.error('登录失败，停在', page.url());
    await browser.close();
    process.exit(1);
  }

  const report = [];
  for (const [slug, url] of targets) {
    const errors = [];
    const onErr = (e) => errors.push('PAGEERROR: ' + e.message.slice(0, 200));
    const onConsole = (m) => {
      if (m.type() !== 'error') return;
      const t = m.text();
      if (t.includes('favicon')) return;
      errors.push('CONSOLE: ' + t.slice(0, 200));
    };
    page.on('pageerror', onErr);
    page.on('console', onConsole);

    let status = 'ok';
    try {
      await page.goto(`${ORIGIN}${url}`, { waitUntil: 'networkidle', timeout: 25000 });
      await page.waitForTimeout(700);
      const info = await page.evaluate(() => ({
        len: document.querySelector('#app')?.innerHTML.length ?? 0,
        overflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
      }));
      if (info.len < 500) status = 'blank';
      if (errors.length && status === 'ok') status = 'errors';
      report.push({ slug, url, status, appLen: info.len, overflow: info.overflow, errors: errors.slice(0, 4) });
      if (status !== 'ok') {
        fs.mkdirSync('page-audit-shots', { recursive: true });
        await page.screenshot({ path: path.join('page-audit-shots', `${slug}.png`) });
      }
    } catch (e) {
      report.push({ slug, url, status: 'load-failed', error: String(e).slice(0, 160) });
    } finally {
      page.off('pageerror', onErr);
      page.off('console', onConsole);
    }
    const r = report[report.length - 1];
    console.log(`${r.status === 'ok' ? 'OK  ' : 'FAIL'} ${slug}${r.errors?.length ? ' (' + r.errors.length + ' err)' : ''}`);
  }

  fs.writeFileSync('page-audit-report.json', JSON.stringify(report, null, 2));
  const bad = report.filter((r) => r.status !== 'ok');
  console.log(`\n=== ${report.length} 页，${bad.length} 页有问题 ===`);
  bad.forEach((r) => console.log(`  [${r.status}] ${r.slug} ${r.errors?.[0] || r.error || ''}`));
  await browser.close();
  process.exit(bad.length ? 1 : 0);
}

main().catch((e) => {
  console.error(e);
  process.exit(1);
});
