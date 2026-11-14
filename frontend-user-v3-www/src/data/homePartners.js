/**
 * 首页合作伙伴跑马灯条幅图数据
 *
 * 条幅图已由外站 CDN（qny.9yidc.cn）下载并本地化，并重新切图为去底单体 Logo、按平面规范重排为 transparent 条幅：
 * 1. 不再受对方域名/DNS/证书变更影响，避免首页合作伙伴区整块裂图；
 * 2. 图片请求不再把访客 IP、UA、Referer 暴露给外部域名；
 * 3. 本地 WebP 已按展示高度压缩，体积可控。
 */
export const partnerStrips = Object.freeze([
  // 原第 1 组与第 5 组为同一张图（CDN 源图即重复），已去重，只保留一份
  // 第1行 — 反向滚动
  { id: 'row1', src: '/img/website/partners/flat-2.webp', alt: '合作伙伴标识墙第 1 组（共 5 组，创欧云计算生态伙伴）', width: 1860, direction: 'reverse', speed: '21s' },
  // 第2行 — 正向滚动
  { id: 'row2', src: '/img/website/partners/flat-3.webp', alt: '合作伙伴标识墙第 2 组（共 5 组，创欧云计算生态伙伴）', width: 1765, direction: 'forward', speed: '24s' },
  // 第3行 — 反向滚动
  { id: 'row3', src: '/img/website/partners/flat-4.webp', alt: '合作伙伴标识墙第 3 组（共 5 组，创欧云计算生态伙伴）', width: 1638, direction: 'reverse', speed: '27s' },
  // 第4行 — 正向滚动
  { id: 'row4', src: '/img/website/partners/flat-5.webp', alt: '合作伙伴标识墙第 4 组（共 5 组，创欧云计算生态伙伴）', width: 1783, direction: 'forward', speed: '30s' },
  // 第5行 — 反向滚动
  { id: 'row5', src: '/img/website/partners/flat-6.webp', alt: '合作伙伴标识墙第 5 组（共 5 组，创欧云计算生态伙伴）', width: 2065, direction: 'reverse', speed: '33s' },
])
