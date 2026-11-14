import { expect, test } from './fixtures';

// 概览页已统一使用 TDesign 线性图标，只保登录/概览的装饰插画素材。
// 直接按 HTTP 断言，确保打包时 public 素材随包下发，且旧 hezi 路径不会悄悄复活。
// 注意 preview 对未知路径会回退到 index.html（200 + text/html），所以「已下线」按内容类型判定。
const ILLUSTRATIONS = ['/img/illustrations/decor/cloud-hero.webp', '/img/illustrations/decor/cloud-network.webp'];

test('装饰插画统一放在 illustrations 目录，旧 hezi 路径已下线', async ({ request }) => {
  for (const path of ILLUSTRATIONS) {
    const response = await request.get(path);

    expect(response.status(), path).toBe(200);
    expect(response.headers()['content-type'], path).toContain('image/webp');
  }

  const legacy = await request.get('/img/hezi/decor/cloud-hero.webp');

  expect(legacy.headers()['content-type'] ?? '').not.toContain('image/');
});
