/**
 * 官网（www）地址解析。
 *
 * 控制台里所有「跳回官网」的入口统一走这里（购买资源包、产品页兜底重定向），
 * 避免各页面自己拼 host：既容易在本地开发端口上拼错，也会在换域名时漏改。
 *
 * 优先级：构建期配置的 `VITE_PUBLIC_SITE_URL` → 由当前域名/端口推断 → 空串（推断失败）。
 * 推断失败时 `buildPublicSiteUrl` 返回站内相对路径，调用方需自行判断能否继续跳转。
 */
export function resolvePublicSiteOrigin(): string {
  const configuredOrigin = String(import.meta.env.VITE_PUBLIC_SITE_URL || '')
    .trim()
    .replace(/\/+$/, '');
  if (configuredOrigin) {
    return configuredOrigin;
  }

  if (typeof window === 'undefined') {
    return '';
  }

  const { protocol, hostname, port } = window.location;
  if (hostname.startsWith('console.')) {
    return `${protocol}//www.${hostname.slice('console.'.length)}${port ? `:${port}` : ''}`;
  }

  if (hostname === '127.0.0.1' || hostname === 'localhost') {
    const publicSitePort = String(import.meta.env.VITE_WWW_DEV_PORT || '5175').trim();
    return `${protocol}//${hostname}${publicSitePort ? `:${publicSitePort}` : ''}`;
  }

  return '';
}

/** 拼接官网绝对地址；官网源站推断失败时退回站内相对路径（与入参同形态）。 */
export function buildPublicSiteUrl(path = '/'): string {
  const raw = String(path || '/').trim();
  const normalizedPath = raw.startsWith('/') ? raw : `/${raw}`;
  const origin = resolvePublicSiteOrigin();

  return origin ? `${origin}${normalizedPath}` : normalizedPath;
}
