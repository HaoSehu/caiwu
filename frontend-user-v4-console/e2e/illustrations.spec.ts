import { expect, test } from './fixtures';

// 插画素材统一收在 /img/illustrations：直接按 HTTP 断言，确保打包时 public 素材随包下发，
// 并且旧 hezi 目录不会因为有人改回旧路径而悄悄复活。
// 注意 preview 对未知路径会回退到 index.html（200 + text/html），所以「已下线」按内容类型判定。
const ILLUSTRATIONS = [
  '/img/illustrations/metrics/balance.webp',
  '/img/illustrations/metrics/recharge.webp',
  '/img/illustrations/metrics/consumption.webp',
  '/img/illustrations/metrics/coupon.webp',
  '/img/illustrations/products/cloud-server.webp',
  '/img/illustrations/decor/cloud-hero.webp',
];

test('插画素材统一放在 illustrations 目录，旧 hezi 路径已下线', async ({ request }) => {
  for (const path of ILLUSTRATIONS) {
    const response = await request.get(path);

    expect(response.status(), path).toBe(200);
    expect(response.headers()['content-type'], path).toContain('image/webp');
  }

  const legacy = await request.get('/img/hezi/metrics/balance.webp');

  expect(legacy.headers()['content-type'] ?? '').not.toContain('image/');
});
