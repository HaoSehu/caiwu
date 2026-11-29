import { Buffer } from 'node:buffer';

import type { Page, Route } from '@playwright/test';

import { collectConsoleErrors, envelope, expect, mockAuthenticatedSession, test } from './fixtures';

/**
 * 服务控制台独立页回归。
 *
 * 背景：服务控制台原先是用户详情页里的抽屉，现已重构为独立路由页
 * `/admin/users/:id/services/:serviceId`，页内用 tab 承载概览、相关账单、操作日志与
 * 历史跟踪四个板块。本用例锁定四件事：
 * 1. 用户详情页服务列表的「管理」跳转到独立页，URL 与页面标题正确；
 * 2. 首屏只等本地快照（sync_remote=0）就渲染，远程状态补丁放行后异步补齐运行状态；
 * 3. 概览页签的实例操作区恰好是需求约定的六项（电源能力为空时不出现开关机/重启）；
 * 4. 四个页签齐全，历史跟踪页签能新增带留言的记录并回显操作人；
 * 5. 历史跟踪上传图片必须把 t-upload 包装对象里的原始 File（raw）交给 FormData，
 *    否则后端收到 "[object Object]" 会回「文件必须是图片」；
 * 6. 全程无 console 报错。
 */

const USER_DETAIL_RESPONSE = {
  user: {
    id: 1,
    nickname: '测试用户',
    email: 'user@example.com',
    phone: '13800000000',
    status: 1,
    cash_balance: '100.00',
    member_level_id: null as number | null,
    promotion_ambassador_id: null as number | null,
  },
  stats: { ticket_open: 0, total_expense: '0' },
  referral: {},
};

const SERVICE_LIST_RESPONSE = {
  list: [
    {
      id: 9,
      name: 'E2E 云服务器',
      product_full_path: '云服务器/美国/三网精品/gscs-2vcpu-2gib',
      domain: 'e2e.example.com',
      status: 1,
      amount: '20.00',
      billing_cycle_label: '月付',
      created_at: '2026-08-25 09:28:30',
      // 到期时间取远期：仅为展示稳定的到期日，转移入口与到期时间无关
      expires_at: '2099-12-31 23:59:59',
      product: { type_label: '云服务器' },
      upstream: { dedicated_ip: '45.205.31.247' },
    },
  ],
  total: 1,
  page: 1,
  page_size: 20,
};

const SERVICE_DETAIL_RESPONSE = {
  id: 9,
  name: 'E2E 云服务器',
  product_full_path: '云服务器/美国/三网精品/gscs-2vcpu-2gib',
  domain: 'e2e.example.com',
  status: 1,
  billing_cycle_label: '月付',
  amount: '20.00',
  created_at: '2026-08-25 09:28:30',
  // 到期时间取远期：仅为展示稳定的到期日，转移入口与到期时间无关
  expires_at: '2099-12-31 23:59:59',
  product: { display_name: '云服务器/美国/三网精品/gscs-2vcpu-2gib' },
  upstream: { provider_key: 'e2e-upstream', host_id: 89841 },
  // 本地快照没有上游运行状态：首屏应显示「运行状态未知」，等远程补丁到达后才变成运行中
  runtime: {} as Record<string, unknown>,
  // 电源能力留空：上游未提供电源操作时，实例操作区只应出现业务入口本身
  actions: { refresh: true, password_reset: true, available: [] as string[] },
  specs: [] as Record<string, unknown>[],
};

/**
 * 三个响应刻意用不同名称，让 e2e 能区分页面到底用了哪一份数据：
 * - TRANSFER_RESPONSE_NAME：转移接口临时返回的名称，页面不应展示它（它是「动作结果」，不是详情）；
 * - RECEIVER_DETAIL_NAME：接收方（用户 2）详情接口的名称，跳转后标题必须是它。
 * 若三者同名，用例只能证明 URL 变对了，证明不了数据换人、也证明不了没沿用旧快照。
 */
const TRANSFER_RESPONSE_NAME = '转移响应占位名称';

const RECEIVER_DETAIL_NAME = 'E2E 云服务器（接收方）';

/** 远程状态补丁只带上游才能提供的字段（运行状态、操作系统）。 */
const SERVICE_REMOTE_STATUS_RESPONSE = {
  id: 9,
  name: 'E2E 云服务器',
  upstream: { provider_key: 'e2e-upstream', host_id: 89841, os: 'Debian 12' },
  runtime: { power_state: 'running', power_label: '运行中' },
  actions: { refresh: true, password_reset: true, available: [] as string[] },
};

const SERVICE_CONNECTION_RESPONSE = {
  connection: {
    hostname: '45.205.31.247',
    username: 'root',
    port: 22,
    dedicated_ip: '45.205.31.247',
    internal_ip: '',
  },
};

/** 历史跟踪列表初始为空，新增后返回本次提交的内容。 */
let trackingRecords: Array<Record<string, unknown>> = [];

/** 图片上传接口实际收到的 multipart 原文（latin1 解码），用于断言提交的是真实文件字节。 */
let uploadImageBody = '';

/** 与 t-upload 展示、提交都相关的假图片地址：命中 /media 路由，避免 404 污染 console 断言。 */
const UPLOADED_IMAGE = {
  id: 7,
  url: '/media/2026/10/e2e-tracking.png',
  filename: 'e2e-tracking.png',
  width: 2,
  height: 2,
};

/** 最小合法 PNG（2x2 RGBA），用内存文件喂给上传组件，避免依赖仓库内的二进制夹具。 */
const TRACKING_PNG_BASE64 =
  'iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGPQz7/xH4QZYAwAUtQJ1dMQoaYAAAAASUVORK5CYII=';

const TRACKING_PNG = Buffer.from(TRACKING_PNG_BASE64, 'base64');

/** PNG 文件头：接口收到的字节必须以它开头，才能证明提交的是文件而不是 "[object Object]"。 */
const PNG_SIGNATURE = '\x89PNG\r\n\x1A\n';

/** 缩略图地址统一回这张 PNG，避免图片 404 打进 console 断言。 */
function serveTrackingImage(route: Route) {
  return route.fulfill({ status: 200, contentType: 'image/png', body: TRACKING_PNG });
}

const EMPTY_OPTIONS = envelope({ list: [] as Record<string, unknown>[] });

/** 详情接口请求地址，用于断言首屏用的是本地快照（sync_remote=0）。 */
let detailRequestUrls: string[] = [];

/**
 * 接收方（用户 2）控制台的详情请求地址。
 * 转移成功后页面必须跳到接收方的控制台并按接收方重新拉详情，否则会拿着旧用户 ID 请求而 404。
 */
let receiverDetailRequestUrls: string[] = [];

/** 转移弹窗用户搜索的请求地址，用于断言搜索走 keyword 模糊匹配而不是 user_id 精确匹配。 */
let userSearchRequestUrls: string[] = [];

/** 转移接口实际收到的请求体，用于断言提交的是接收方用户 ID 与备注。 */
let transferRequestBodies: Array<Record<string, unknown>> = [];

/**
 * 转移弹窗的用户搜索结果：
 * user 2 是合法接收方，user 1 是当前归属用户（用于校验拦截），user 3 已禁用（用于验证列表过滤）。
 */
const USER_SEARCH_RESPONSE = {
  list: [
    { id: 2, email: 'receiver@example.com', phone: '13900000002', nickname: '接收方用户', status: 1 },
    { id: 1, email: 'user@example.com', phone: '13800000000', nickname: '测试用户', status: 1 },
    { id: 3, email: 'disabled@example.com', phone: '13900000003', nickname: '禁用用户', status: 0 },
  ],
  total: 3,
  page: 1,
  page_size: 20,
};

/**
 * 用户维度与服务维度的接口共用 /api/v1/admin/users/1 前缀，统一按 pathname 分发。
 *
 * remoteStatusGate 用于把远程状态补丁拦在 pending 状态，让用例先断言首屏已经渲染、
 * 再放行补丁验证运行状态被补齐，从而锁定「先本地快照、后远程补丁」的两段式时序。
 */
async function mockServiceConsolePage(
  page: Page,
  options: {
    remoteStatusGate?: Promise<void>;
    remoteStatusFailure?: boolean;
    /** 覆盖实例状态与到期时间，用于验证「任何状态/任何到期时间都不影响转移入口」 */
    serviceStatus?: number;
    serviceExpiresAt?: string;
    /** 让转移接口返回 409：验证后端拒绝时页面保留弹窗、只提示错误文案、不做跳转 */
    transferConflict?: boolean;
  } = {},
) {
  const detailResponse = {
    ...SERVICE_DETAIL_RESPONSE,
    status: options.serviceStatus ?? SERVICE_DETAIL_RESPONSE.status,
    expires_at: options.serviceExpiresAt ?? SERVICE_DETAIL_RESPONSE.expires_at,
  };
  // 接收方详情刻意用另一个名称：转移后标题若仍是原持有者快照，用例就能断出来。
  const receiverDetailResponse = { ...detailResponse, name: RECEIVER_DETAIL_NAME };
  trackingRecords = [];
  detailRequestUrls = [];
  receiverDetailRequestUrls = [];
  userSearchRequestUrls = [];
  transferRequestBodies = [];
  uploadImageBody = '';
  await mockAuthenticatedSession(page);
  // 转移弹窗的用户搜索走用户列表接口（GET /api/v1/admin/users?keyword=…），与详情接口前缀不冲突。
  // 按后端真实语义分流：带 keyword 走模糊匹配（User::scopeSearch 对纯数字也是 id OR 多字段 LIKE），
  // 只有传 user_id 才命中精确过滤。前端若把纯数字短路成 user_id 精确查，这里只会回 0 条，用例立刻变红。
  await page.route('**/api/v1/admin/users?**', (route) => {
    const url = new URL(route.request().url());
    userSearchRequestUrls.push(url.toString());
    const keyword = (url.searchParams.get('keyword') || '').trim();
    const userIdFilter = (url.searchParams.get('user_id') || '').trim();
    if (!keyword || userIdFilter) {
      return route.fulfill(jsonResponse(envelope({ list: [], total: 0, page: 1, page_size: 20 })));
    }
    const list = USER_SEARCH_RESPONSE.list.filter((item) =>
      [String(item.id), item.email, item.phone, item.nickname].some((field) => field.includes(keyword)),
    );
    return route.fulfill(jsonResponse(envelope({ list, total: list.length, page: 1, page_size: 20 })));
  });
  // 转移成功后页面会跳到接收方（用户 2）的控制台，接收方详情复用同一份实例数据
  // 账单 tab 走的是「管理端账单列表」GET /api/v1/admin/invoices?user_id=...，
  // 不在 /users/2 前缀下，必须单独 mock；否则请求穿透到 preview 返回 401，
  // 触发全局登出，页面被踢回登录页（表现为表格为空）。
  await page.route('**/api/v1/admin/invoices**', (route) =>
    route.fulfill(
      jsonResponse(
        envelope({
          list: [
            {
              id: 31,
              invoice_no: 'INV-E2E-0001',
              amount: '20.00',
              status: 1,
              type: 'new',
              type_label: '新购',
              due_date: '2026-08-25 10:00:00',
              paid_at: '2026-08-25 09:30:00',
              created_at: '2026-08-25 09:28:30',
              payment_summary: { gateway: '支付宝' },
            },
          ],
          total: 1,
          page: 1,
          page_size: 10,
        }),
      ),
    ),
  );
  await page.route('**/api/v1/admin/users/2**', async (route) => {
    const { pathname } = new URL(route.request().url());
    if (pathname.endsWith('/services/9/remote-status')) {
      // 远程补丁会合并进详情，名称必须与接收方详情一致；否则补丁回来后标题被改回原持有者名称，
      // 用「标题是否变成接收方名称」来验证数据换人的断言就会失效。
      return route.fulfill(
        jsonResponse(envelope({ service: { ...SERVICE_REMOTE_STATUS_RESPONSE, name: RECEIVER_DETAIL_NAME } })),
      );
    }
    if (pathname.endsWith('/services/9')) {
      // 记录接收方的详情请求：跳转后若命中 keep-alive 旧实例、或仍用旧用户 ID 请求，这里就断不到新请求
      receiverDetailRequestUrls.push(route.request().url());
      return route.fulfill(jsonResponse(envelope({ service: receiverDetailResponse })));
    }
    return route.fulfill(jsonResponse(envelope(USER_DETAIL_RESPONSE)));
  });
  await page.route('**/media/**', serveTrackingImage);
  await page.route('**/api/v1/admin/member-levels*', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route('**/api/v1/admin/promotion-ambassadors*', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route('**/api/v1/admin/coupon-product-groups**', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route('**/api/v1/admin/suppliers*', (route) => route.fulfill(jsonResponse(EMPTY_OPTIONS)));
  await page.route('**/api/v1/admin/users/1**', async (route) => {
    const { pathname } = new URL(route.request().url());
    const method = route.request().method();
    if (pathname.endsWith('/services/9/connection')) {
      return route.fulfill(jsonResponse(envelope(SERVICE_CONNECTION_RESPONSE)));
    }
    if (pathname.endsWith('/services/9/remote-status')) {
      if (options.remoteStatusGate) {
        await options.remoteStatusGate;
      }
      if (options.remoteStatusFailure) {
        return route.fulfill(jsonResponse({ code: 50000, message: '上游暂不可用', data: null }, 500));
      }
      return route.fulfill(jsonResponse(envelope({ service: SERVICE_REMOTE_STATUS_RESPONSE })));
    }
    if (pathname.endsWith('/services/9/tracking-images')) {
      if (method !== 'POST') {
        return route.fulfill(jsonResponse({ code: 40500, message: '方法不允许', data: null }, 405));
      }
      const raw = route.request().postDataBuffer();
      uploadImageBody = raw ? raw.toString('latin1') : '';
      // 真实后端走 image 规则校验上传内容；这里同样只认 PNG 文件头，
      // 一旦前端又把普通对象塞进 FormData（" [object Object]"），用例立刻失败在「文件必须是图片」。
      if (!uploadImageBody.includes(PNG_SIGNATURE)) {
        return route.fulfill(jsonResponse({ code: 42200, message: '文件必须是图片。', data: null }, 422));
      }
      return route.fulfill(jsonResponse(envelope({ image: UPLOADED_IMAGE }, 0, '图片上传成功')));
    }
    if (pathname.endsWith('/services/9/tracking-records')) {
      if (method === 'POST') {
        const payload = route.request().postDataJSON() as Record<string, unknown>;
        const record = {
          id: trackingRecords.length + 1,
          service_id: 9,
          tracked_at: payload.tracked_at,
          content: payload.content,
          images: payload.images || [],
          operator_id: 1,
          operator_name: '测试管理员',
          created_at: payload.tracked_at,
        };
        trackingRecords = [record, ...trackingRecords];
        return route.fulfill(jsonResponse(envelope({ record })));
      }
      return route.fulfill(
        jsonResponse(
          envelope({
            list: trackingRecords,
            total: trackingRecords.length,
            page: 1,
            page_size: 10,
          }),
        ),
      );
    }
    if (pathname.endsWith('/services/9/operation-logs')) {
      return route.fulfill(
        jsonResponse(
          envelope({
            list: [
              {
                id: 1,
                created_at: '2026-08-25 09:30:00',
                action: 'service.console.name.update',
                action_label: '设置实例名称',
                category: 'service',
                category_label: '实例变更',
                summary: '管理员修改实例名称',
                actor_type: 'admin',
                actor_label: '管理员',
                actor_name: '测试管理员',
                ip_address: '127.0.0.1',
                detail_items: [{ label: '实例名称', value: 'E2E 云服务器' }],
              },
            ],
            total: 1,
            page: 1,
            page_size: 10,
            summary: {},
          }),
        ),
      );
    }
    if (pathname.endsWith('/services/9/transfers')) {
      if (method !== 'POST') {
        return route.fulfill(jsonResponse({ code: 40500, message: '方法不允许', data: null }, 405));
      }
      transferRequestBodies.push(route.request().postDataJSON() as Record<string, unknown>);
      if (options.transferConflict) {
        return route.fulfill(
          jsonResponse({ code: 40900, message: '实例归属已被其他操作变更，请刷新后重试', data: null }, 409),
        );
      }
      // 转移响应必须与「原持有者详情」可区分，否则下面的用例证明不了页面真的用了接收方身份：
      // 只改名称（名称来自 service.name，会直接渲染在标题区），id 保持不变。
      return route.fulfill(
        jsonResponse(
          envelope({ service: { ...SERVICE_DETAIL_RESPONSE, name: TRANSFER_RESPONSE_NAME } }, 0, '实例归属已转移'),
        ),
      );
    }
    if (pathname.endsWith('/services/9')) {
      detailRequestUrls.push(route.request().url());
      return route.fulfill(jsonResponse(envelope({ service: detailResponse })));
    }
    if (pathname.endsWith('/services')) {
      return route.fulfill(jsonResponse(envelope(SERVICE_LIST_RESPONSE)));
    }
    // 账单 tab 复用管理端账单列表接口：GET /api/v1/admin/invoices?user_id=...（不是 /services/:id/invoices）
    if (pathname.endsWith('/invoices')) {
      return route.fulfill(
        jsonResponse(
          envelope({
            list: [
              {
                id: 31,
                invoice_no: 'INV-E2E-0001',
                amount: '20.00',
                status: 1,
                type: 'new',
                type_label: '新购',
                due_date: '2026-08-25 10:00:00',
                paid_at: '2026-08-25 09:30:00',
                created_at: '2026-08-25 09:28:30',
                payment_summary: { gateway: '支付宝' },
              },
            ],
            total: 1,
            page: 1,
            page_size: 10,
          }),
        ),
      );
    }
    return route.fulfill(jsonResponse(envelope(USER_DETAIL_RESPONSE)));
  });
}

test('服务控制台独立页：首屏先渲染本地快照，远程状态后补丁', async ({ page }) => {
  const errors = collectConsoleErrors(page);
  // 远程状态补丁先挂起，确保断言首屏时上游数据尚未到达
  let releaseRemoteStatus = () => {};
  const remoteStatusGate = new Promise<void>((resolve) => {
    releaseRemoteStatus = resolve;
  });
  await mockServiceConsolePage(page, { remoteStatusGate });

  // 从用户详情页的服务列表进入，验证「管理」已改为路由跳转而非抽屉
  await page.goto('/admin/users/1?tab=services', { waitUntil: 'domcontentloaded' });
  const manageButton = page.locator('.record-actions').getByRole('button', { name: '管理', exact: true });
  await expect(manageButton).toHaveCount(1);
  await manageButton.click();

  await expect(page).toHaveURL(/\/admin\/users\/1\/services\/9$/);
  await expect(page.locator('.identity-title')).toHaveText('E2E 云服务器');
  // 必须限定在页面自己的页签容器内：管理端已开启多标签页，全局标签栏也是 .arco-tabs-tab
  await expect(page.locator('.service-console-page .arco-tabs-tab-title')).toHaveText([
    '概览',
    '相关账单',
    '操作日志',
    '历史跟踪',
  ]);

  // 首屏用的是本地快照：详情请求带 sync_remote=0，且远程补丁还没回来时页面已完整渲染
  await expect.poll(() => detailRequestUrls.length).toBe(1);
  expect(detailRequestUrls[0]).toContain('sync_remote=0');
  await expect(page.locator('.console-actions')).toBeVisible();
  await expect(page.locator('.identity-headline')).toContainText('电源状态未知');

  // 放行远程补丁：运行状态与上游操作系统补齐，首屏不重挂
  releaseRemoteStatus();
  await expect(page.locator('.identity-headline')).toContainText('运行中');
  await expect(page.locator('.identity-headline')).not.toContainText('电源状态未知');

  // 显式「刷新远程」保留完整路径：带 loading 与成功提示
  await page.locator('.console-actions').getByRole('button', { name: '刷新远程' }).click();
  await expect(page.locator('.arco-message')).toContainText('远程状态已刷新');

  // 实例操作区：没有电源能力时只应有需求约定的六个入口
  const actions = page.locator('.console-actions');
  await expect(actions.getByRole('button')).toHaveText(['刷新远程', '重置密码', '上游绑定', '调价', '改名称', '转移']);
  await expect(page.locator('.service-console-page')).not.toContainText('绑定服务');
  await expect(page.locator('.service-console-page')).not.toContainText('重新提交上游开通');

  // 相关账单复用既有列表接口，按实例维度过滤
  await page.locator('.arco-tabs-tab', { hasText: '相关账单' }).click();
  await expect(page.locator('.console-table-scroll .arco-table')).toContainText('INV-E2E-0001');

  // 操作日志展示管理员操作
  await page.locator('.arco-tabs-tab', { hasText: '操作日志' }).click();
  await expect(page.locator('.console-table-scroll .arco-table')).toContainText('设置实例名称');
  await expect(page.locator('.console-table-scroll .arco-table')).toContainText('管理员');

  // 历史跟踪：新增一条带留言的记录，操作人取当前登录管理员
  await page.locator('.arco-tabs-tab', { hasText: '历史跟踪' }).click();
  await expect(page.locator('.tracking-list')).toHaveCount(0);
  await page.getByRole('button', { name: '新增记录' }).click();
  const createDialog = page.locator('.arco-modal').filter({ hasText: '新增跟踪记录' }).first();
  await expect(createDialog).toBeVisible();
  await createDialog.locator('textarea').fill('e2e 跟进：已联系上游确认续费');

  // 上传一张真实 PNG：t-upload 的 input 是隐藏的，直接对它 setInputFiles 走完整上传链路
  await createDialog.locator('input[type=file]').setInputFiles({
    name: 'e2e-tracking.png',
    mimeType: 'image/png',
    buffer: TRACKING_PNG,
  });

  // 成功上传后卡片进入 success 态：显示缩略图与文件名，不再出现失败文案。
  // 注意：Arco 的 list-type="picture" 用 background-image 渲染缩略图，不是 <img>，
  // 因此断言 style 里的 url(...) 而不是 img[src]。
  const uploadCard = createDialog.locator('.arco-upload-list-item').filter({ hasText: 'e2e-tracking.png' });
  await expect(uploadCard).toHaveCount(1);
  await expect(uploadCard).toHaveClass(/arco-upload-list-item-done/);
  const thumbStyle = await uploadCard.evaluate((el) => {
    const target = el.querySelector<HTMLElement>('[style*="background-image"], .arco-upload-list-item-picture');
    return {
      bg: target ? getComputedStyle(target).backgroundImage : '',
      src: el.querySelector('img')?.getAttribute('src') || '',
    };
  });
  // Arco 的 picture 列表用 background-image 渲染缩略图（不是 <img>），指向返回的图片地址
  expect(thumbStyle.bg || thumbStyle.src).toBeTruthy();
  await expect(createDialog).not.toContainText('文件必须是图片');
  await expect(createDialog).not.toContainText('图片读取失败');
  // 接口收到的必须是文件字节（multipart 里带 PNG 文件头），而不是 "[object Object]"
  expect(uploadImageBody).toContain(PNG_SIGNATURE);
  expect(uploadImageBody).not.toContain('[object Object]');

  await createDialog.getByRole('button', { name: '确定' }).click();

  await expect(page.locator('.tracking-item__content')).toHaveText('e2e 跟进：已联系上游确认续费');
  await expect(page.locator('.tracking-item__operator')).toContainText('测试管理员');
  // 记录以 { url, name } 结构提交，缩略图按后端返回的地址渲染
  await expect(page.locator('.tracking-thumb img')).toHaveAttribute('src', UPLOADED_IMAGE.url);

  expect(errors).toEqual([]);
});

test('服务控制台独立页：把实例转移给接收方用户并跳转到接收方控制台', async ({ page }) => {
  const errors = collectConsoleErrors(page);
  await mockServiceConsolePage(page);

  await page.goto('/admin/users/1/services/9', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.console-actions')).toBeVisible();

  await page.locator('.console-actions').getByRole('button', { name: '转移' }).click();
  const dialog = page.locator('.arco-modal').filter({ hasText: '转移实例归属' }).first();
  await expect(dialog).toBeVisible();

  // 未选接收方直接提交要被拦下，不能产生任何转移请求
  await dialog.getByRole('button', { name: '确定转移' }).click();
  await expect(page.locator('.arco-message').last()).toContainText('请先选择接收方用户');
  expect(transferRequestBodies).toHaveLength(0);

  // 搜索接收方：一律走 keyword 模糊匹配。mock 只按 keyword 过滤（传 user_id 就回空列表），
  // 前端若把关键字短路成 user_id 精确查，下面的 toHaveCount(2) 立刻失败，因此这条断言锁住了搜索行为本身。
  await dialog.locator('.transfer-picker__search input').fill('example.com');
  await dialog.getByRole('button', { name: '搜索' }).click();
  // 三条命中都含该关键字，其中 status=0 的禁用账号不可承接资产被前端过滤，只剩两个可选用户
  await expect(dialog.locator('.transfer-picker__list button')).toHaveCount(2);
  await expect(dialog.locator('.transfer-picker__list')).not.toContainText('禁用用户');
  // 请求只带 keyword，没有任何 user_id 精确过滤参数（后端 scopeSearch 已把 id 与多字段 LIKE 组合在一起）
  expect(userSearchRequestUrls.length).toBeGreaterThan(0);
  for (const url of userSearchRequestUrls) {
    const decoded = decodeURIComponent(url.replace(/\+/g, ' '));
    expect(decoded).toContain('keyword=example.com');
    expect(decoded).not.toContain('user_id=');
  }

  // 当前归属用户不能被选成接收方
  await dialog.locator('.transfer-picker__list button').filter({ hasText: '#1' }).click();
  await expect(page.locator('.arco-message').last()).toContainText('接收方不能是当前归属用户');
  await expect(dialog.locator('.transfer-picker__target')).toContainText('未选择');

  const receiver = dialog.locator('.transfer-picker__list button').filter({ hasText: '#2' });
  await receiver.click();
  // 接收方回显与结果列表同源：标题是「#ID / 邮箱」，联系信息在 meta
  await expect(dialog.locator('.transfer-picker__target')).toContainText('#2 / receiver@example.com');

  await dialog.locator('.transfer-picker__remark input').fill('客户要求把实例转到自己名下');
  await dialog.getByRole('button', { name: '确定转移' }).click();

  // 提交体只带接收方 ID 与备注，归属变更由后端裁决
  await expect.poll(() => transferRequestBodies.length).toBe(1);
  expect(transferRequestBodies[0]).toEqual({
    target_user_id: 2,
    remark: '客户要求把实例转到自己名下',
  });

  // 归属已变，页面必须落到接收方的控制台，否则按原用户拉详情会 404
  await expect(page).toHaveURL(/\/admin\/users\/2\/services\/9$/);
  await expect(page.locator('.arco-message').last()).toContainText('实例归属已转移');

  // 跳转后必须按接收方重新拉详情：命中 keep-alive 旧实例时这条记录不会出现
  await expect.poll(() => receiverDetailRequestUrls.length).toBeGreaterThan(0);
  expect(receiverDetailRequestUrls[0]).toContain('/api/v1/admin/users/2/services/9');
  // 标题必须变成接收方详情返回的名称：转移响应与接收方详情刻意返回不同名称，
  // 页面若沿用转移响应或 keep-alive 的旧快照，这里会停在原标题上。
  await expect(page.locator('.identity-title')).toHaveText(RECEIVER_DETAIL_NAME);

  expect(errors).toEqual([]);
});

test('服务控制台独立页：转移被后端拒绝时保留弹窗并提示错误文案', async ({ page }) => {
  // 409 会在浏览器控制台留下一条资源加载错误（网络层日志，不是 JS 异常），下面只断言没有页面异常
  const errors = collectConsoleErrors(page);
  await mockServiceConsolePage(page, { transferConflict: true });

  await page.goto('/admin/users/1/services/9', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.console-actions')).toBeVisible();

  await page.locator('.console-actions').getByRole('button', { name: '转移' }).click();
  const dialog = page.locator('.arco-modal').filter({ hasText: '转移实例归属' }).first();
  await expect(dialog).toBeVisible();

  await dialog.locator('.transfer-picker__search input').fill('receiver');
  await dialog.getByRole('button', { name: '搜索' }).click();
  await dialog.locator('.transfer-picker__list button').filter({ hasText: '#2' }).click();
  await dialog.getByRole('button', { name: '确定转移' }).click();

  // 409 冲突：只展示后端文案，弹窗保留让运营刷新后重试，且绝不跳转到接收方控制台
  await expect(page.locator('.arco-message').last()).toContainText('实例归属已被其他操作变更');
  await expect(page).toHaveURL(/\/admin\/users\/1\/services\/9$/);
  await expect(page.locator('.arco-message').last()).not.toContainText('实例归属已转移');

  // 只放行浏览器对 409 的资源加载日志，其余控制台错误与未捕获异常仍必须为零
  expect(errors.filter((item) => !item.includes('Failed to load resource'))).toEqual([]);
});

test('服务控制台独立页：暂停与已删除的实例仍可点开转移入口', async ({ page }) => {
  // 与后端 assertServiceTransferable 同口径：状态不参与转移资格判定，入口不得置灰或隐藏。
  // 逐个状态独立构建页面：状态来自详情接口，同一页面内改状态无法证明首屏渲染用了新状态。
  for (const status of [2, 3]) {
    await mockServiceConsolePage(page, { serviceStatus: status, serviceExpiresAt: '2020-01-01 00:00:00' });

    await page.goto('/admin/users/1/services/9', { waitUntil: 'domcontentloaded' });
    await expect(page.locator('.console-actions')).toBeVisible();

    // 到期时间刻意设成过去：状态与到期都不再是拦截条件
    const transferButton = page.locator('.console-actions').getByRole('button', { name: '转移' });
    await expect(transferButton).toBeEnabled();

    // 可点：弹窗必须真的打开（按钮存在但被禁用时这里永远等不到弹窗）
    await transferButton.click();
    await expect(page.locator('.arco-modal').filter({ hasText: '转移实例归属' }).first()).toBeVisible();
  }
});

test('服务控制台独立页：远程补丁失败时保留本地快照且不报错', async ({ page }) => {
  // 补丁 500 会在浏览器控制台留下资源加载错误，这里不断言 errors 为空，只断言页面行为
  await mockServiceConsolePage(page, { remoteStatusFailure: true });

  await page.goto('/admin/users/1/services/9', { waitUntil: 'domcontentloaded' });

  await expect(page.locator('.identity-title')).toHaveText('E2E 云服务器');
  await expect(page.locator('.console-actions')).toBeVisible();
  // 补丁失败：首屏快照照常可用，运行状态停留在未知，不弹全局错误
  await expect(page.locator('.identity-headline')).toContainText('电源状态未知');
  await expect(page.locator('.arco-message')).toHaveCount(0);
});

test('服务控制台独立页：工具栏刷新失败时给出提示', async ({ page }) => {
  await mockServiceConsolePage(page, { remoteStatusFailure: true });

  await page.goto('/admin/users/1/services/9', { waitUntil: 'domcontentloaded' });
  await expect(page.locator('.identity-title')).toHaveText('E2E 云服务器');

  await page.getByRole('button', { name: '刷新', exact: true }).click();
  // 后端返回了可读错误时优先展示后端文案
  await expect(page.locator('.arco-message')).toContainText('上游暂不可用');
});

function jsonResponse(body: unknown, status = 200) {
  return { status, contentType: 'application/json', body: JSON.stringify(body) };
}
