/**
 * 管理端真实后端逐页巡检 + 截图（用于「精打细磨」这类视觉打磨轮次的地面真相）。
 *
 * 与 scripts/page-audit.cjs 的区别：
 * - 复用已签发的审计令牌（写 `admin_token` Cookie），不需要账号口令；
 * - 每页记录 console 错误、未捕获异常、**横向溢出元素**、正文长度与关键骨架存在性；
 * - 每页出 1440 / 768 / 375 三档全页截图，供逐页视觉比对。
 *
 * 用法（需先起 `npm run dev` 与本地后端）：
 *   1) 签发临时令牌：
 *      cd backend && php artisan tinker --execute="$t=\App\Models\AdminUser::find(1)->createToken('audit',['*']); echo $t->plainTextToken;"
 *   2) 运行：
 *      AUDIT_TOKEN='<token>' AUDIT_IDS='{"userId":1,"serviceId":351,"invoiceId":3307,"orderId":3346,"ticketId":89,"productId":385}' \
 *        node scripts/page-audit-visual.cjs [--only=slugA,slugB]
 *   3) 用完删除令牌：PersonalAccessToken::where('name','audit')->delete()
 *
 * 产物（已 gitignore）：page-audit-visual/*.png + report.json。
 * 注意 `blank` 判据是「正文 <40 字符」，空数据页的空态可能误报，需看截图确认。
 */
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('@playwright/test');

const ORIGIN = process.env.AUDIT_ORIGIN || 'http://localhost:5199';
const TOKEN = process.env.AUDIT_TOKEN || '';
const ONLY = (process.argv.find((a) => a.startsWith('--only=')) || '').split('=')[1] || '';
const WIDTHS = (process.env.AUDIT_WIDTHS || '1440,768,375').split(',').map(Number);
const OUT = process.env.AUDIT_OUT || 'page-audit-visual';

// 采样 id 仅用于详情页；库里取一批真实记录 id
const IDS = JSON.parse(process.env.AUDIT_IDS || '{}');

const ROUTES = [
  ['dashboard', '/admin/dashboard'],
  ['users', '/admin/users'],
  ['user-detail', () => `/admin/users/${IDS.userId || 1}`],
  ['user-service-console', () => `/admin/users/${IDS.userId || 1}/services/${IDS.serviceId || 1}`],
  ['user-verification', '/admin/users/verification'],
  ['user-verification-manage', '/admin/users/verification/manage'],
  ['finance-orders', '/admin/finance/orders'],
  ['finance-orders-normal', '/admin/finance/orders/normal'],
  ['finance-orders-renewals', '/admin/finance/orders/renewals'],
  ['finance-orders-upgrades', '/admin/finance/orders/upgrades'],
  ['finance-order-detail', () => `/admin/finance/orders/${IDS.orderId || 1}`],
  ['finance-invoices', '/admin/finance/invoices'],
  ['finance-invoice-detail', () => `/admin/finance/invoices/${IDS.invoiceId || 1}`],
  ['finance-recharges', '/admin/finance/recharges'],
  ['finance-new-customers', '/admin/finance/new-customers'],
  ['finance-product-income', '/admin/finance/product-income'],
  ['finance-renewals', '/admin/finance/renewals'],
  ['finance-upgrades', '/admin/finance/upgrades'],
  ['services', '/admin/services'],
  ['tickets', '/admin/tickets'],
  ['ticket-detail', () => `/admin/ticket-conversations/${IDS.ticketId || 1}`],
  ['products', '/admin/products'],
  ['product-create', '/admin/products/create'],
  ['product-edit', () => `/admin/products/${IDS.productId || 1}/edit`],
  ['traffic-packages', '/admin/products/traffic-packages'],
  ['suppliers', '/admin/products/suppliers'],
  ['specs', '/admin/specs'],
  ['cpu-models', '/admin/cpu-models'],
  ['marketing-groups', '/admin/marketing-groups'],
  ['member-levels', '/admin/member-levels'],
  ['promotion-ambassadors', '/admin/promotion-ambassadors'],
  ['coupons', '/admin/coupons'],
  ['coupon-campaigns', '/admin/coupon-campaigns'],
  ['referral', '/admin/referral'],
  ['referral-rewards', '/admin/referral/rewards'],
  ['referral-withdrawals', '/admin/referral/withdrawals'],
  ['referral-settings', '/admin/referral-settings'],
  ['content-notices', '/admin/content/notices'],
  ['content-notice-create', '/admin/content/notices/create'],
  ['content-help', '/admin/content/help'],
  ['content-help-create', '/admin/content/help/create'],
  ['media-library', '/admin/content/media-library'],
  ['notifications', '/admin/notifications'],
  ['site-info', '/admin/site-info'],
  ['site-hero', '/admin/site-hero'],
  ['account-policy', '/admin/account-policy'],
  ['automation', '/admin/automation'],
  ['log-archive', '/admin/log-archive'],
  ['logs', '/admin/logs'],
  ['logs-activity', '/admin/logs/activity'],
  ['logs-runtime', '/admin/logs/runtime'],
  ['logs-admin-logins', '/admin/logs/admin-logins'],
  ['logs-api', '/admin/logs/api'],
  ['logs-sms', '/admin/logs/sms'],
  ['logs-email', '/admin/logs/email'],
  ['logs-tasks', '/admin/logs/tasks'],
  ['logs-gateway', '/admin/logs/gateway'],
  ['logs-schedules', '/admin/logs/schedules'],
  ['logs-cleanup', '/admin/logs/cleanup'],
  ['system-staff', '/admin/system/staff'],
  ['system-roles', '/admin/system/roles'],
  ['system-database', '/admin/system/database'],
  ['integration-plugins', '/admin/integration-plugins'],
  ['integration-captcha', '/admin/integration-plugins/captcha'],
  ['integration-verification', '/admin/integration-plugins/verification'],
  ['integration-payment', '/admin/integration-plugins/payment'],
  ['integration-mail', '/admin/integration-plugins/mail'],
  ['integration-sms', '/admin/integration-plugins/sms'],
  ['integration-upstream', '/admin/integration-plugins/upstream'],
  ['integration-addons', '/admin/integration-plugins/addons'],
];

function urlOf(entry) {
  const [, target] = entry;
  return typeof target === 'function' ? target() : target;
}

async function main() {
  if (!TOKEN) {
    console.error('缺少 AUDIT_TOKEN');
    process.exit(2);
  }
  fs.mkdirSync(OUT, { recursive: true });
  const browser = await chromium.launch();
  const report = [];

  for (const entry of ROUTES) {
    const [slug] = entry;
    if (ONLY && !ONLY.split(',').some((k) => slug.includes(k))) continue;
    const url = urlOf(entry);
    const pageResult = { slug, url, widths: {} };

    for (const width of WIDTHS) {
      const ctx = await browser.newContext({
        locale: 'zh-CN',
        viewport: { width, height: width < 768 ? 812 : 900 },
        deviceScaleFactor: 1,
      });
      await ctx.addCookies([
        { name: 'admin_token', value: TOKEN, url: ORIGIN, sameSite: 'Lax' },
      ]);
      const page = await ctx.newPage();
      const errors = [];
      page.on('pageerror', (e) => errors.push('PAGEERROR: ' + String(e.message).slice(0, 300)));
      page.on('console', (m) => {
        if (m.type() !== 'error') return;
        const t = m.text();
        if (t.includes('favicon')) return;
        errors.push('CONSOLE: ' + t.slice(0, 300));
      });

      const info = {
        status: 'ok',
        errors,
        overflowX: 0,
        overflowing: [],
        appText: 0,
        height: 0,
        shot: '',
      };
      try {
        await page.goto(`${ORIGIN}${url}`, { waitUntil: 'networkidle', timeout: 30000 });
        await page.waitForTimeout(900);
        const measured = await page.evaluate(() => {
          const docW = document.documentElement.clientWidth;
          const els = [...document.querySelectorAll('#app *')]
            .filter((el) => {
              const r = el.getBoundingClientRect();
              if (r.width <= 0 || r.height <= 0) return false;
              return r.right > docW + 1;
            })
            .slice(0, 8)
            .map((el) => {
              const r = el.getBoundingClientRect();
              return {
                tag: el.tagName.toLowerCase(),
                cls: String(el.className || '').slice(0, 90),
                right: Math.round(r.right),
                width: Math.round(r.width),
              };
            });
          const app = document.querySelector('#app');
          return {
            scrollW: document.documentElement.scrollWidth,
            clientW: docW,
            overflowing: els,
            text: (app?.innerText || '').replace(/\s+/g, ' ').trim().length,
            height: Math.round(document.body.scrollHeight),
            hasContainer: Boolean(document.querySelector('.page-container')),
            hasCard: Boolean(document.querySelector('.arco-card')),
            hasTable: Boolean(document.querySelector('.arco-table')),
            hasEmpty: Boolean(document.querySelector('.arco-empty')),
            hasErrorState: (app?.innerText || '').includes('重试'),
            url: location.pathname + location.search,
          };
        });
        Object.assign(info, {
          overflowX: Math.max(0, measured.scrollW - measured.clientW),
          overflowing: measured.overflowing,
          appText: measured.text,
          height: measured.height,
          hasContainer: measured.hasContainer,
          hasCard: measured.hasCard,
          hasTable: measured.hasTable,
          hasEmpty: measured.hasEmpty,
          hasErrorState: measured.hasErrorState,
          finalUrl: measured.url,
        });
        if (measured.text < 40) info.status = 'blank';
        else if (errors.length) info.status = 'errors';
        if (info.overflowX > 1) info.status = info.status === 'ok' ? 'overflow' : info.status;
      } catch (e) {
        info.status = 'load-failed';
        info.error = String(e).slice(0, 240);
      }

      const shot = path.join(OUT, `${slug}@${width}.png`);
      try {
        await page.screenshot({ path: shot, fullPage: true });
        info.shot = shot;
      } catch {
        /* 截图失败不影响报告 */
      }
      pageResult.widths[width] = info;
      await ctx.close();
    }

    const worst = [1440, 768, 375]
      .map((w) => pageResult.widths[w])
      .filter(Boolean)
      .find((i) => i.status !== 'ok');
    pageResult.status = worst ? worst.status : 'ok';
    report.push(pageResult);
    console.log(
      `${pageResult.status === 'ok' ? 'OK  ' : 'FAIL'} ${slug.padEnd(28)} ${WIDTHS.map(
        (w) => `${w}:${pageResult.widths[w]?.status || '-'}${pageResult.widths[w]?.overflowX ? `/ov${pageResult.widths[w].overflowX}` : ''}`,
      ).join(' ')}`,
    );
  }

  fs.writeFileSync(path.join(OUT, 'report.json'), JSON.stringify(report, null, 2));
  const bad = report.filter((r) => r.status !== 'ok');
  console.log(`\n=== ${report.length} 页，${bad.length} 页有问题 ===`);
  for (const r of bad) {
    const detail = [1440, 768, 375]
      .map((w) => {
        const i = r.widths[w];
        if (!i || i.status === 'ok') return null;
        return `${w}:${i.status}${i.overflowX ? `(ov ${i.overflowX}px, ${i.overflowing.map((o) => o.tag + '.' + o.cls.split(' ')[0]).slice(0, 2).join(', ')})` : ''}${i.errors?.[0] ? ' ' + i.errors[0].slice(0, 120) : ''}`;
      })
      .filter(Boolean);
    console.log(`  [${r.status}] ${r.slug}: ${detail.join(' | ')}`);
  }
  await browser.close();
}

main().catch((e) => {
  console.error(e);
  process.exit(1);
});
