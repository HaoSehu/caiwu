/**
 * 首页静态文案。
 *
 * 来源：旧站 `frontend-user-v3-www/src/pages/website/home/components/*` 的
 * `DEFAULT_SLIDES` 与 `src/data/homeSolutions.js` / `homePartners.js`。
 *
 * 为什么放在前端常量里：这些内容在新后端**没有对应接口**（旧站由
 * `/v2/site/home` 下发 hero、站点配置）。先把旧站实际展示的默认文案固化，
 * 保证结构与跳转关系不丢；等后端提供 CMS 接口后，这里收敛为带兜底的 provider。
 *
 * 刻意**不带图片路径**：旧站配图（合作伙伴 Logo 墙、解决方案场景图）尚未迁移到
 * 新站 `public/`，写上只会得到满屏裂图。视觉部分改用文字与边框表达。
 */

export interface HeroSlide {
  key: string
  title: string
  desc: string
  primaryLabel: string
  primaryTo: string
  secondaryLabel: string
  secondaryTo: string
}

/** 轮播兜底：数组索引在 `noUncheckedIndexedAccess` 下可能为 undefined。 */
export const HERO_SLIDES: readonly HeroSlide[] = [
  {
    key: 'refresh',
    title: '官网焕新 · 云上新体验',
    desc: '产品目录、购买支付、自动开通、账单结算与服务支持统一打通；首页即是控制台入口，让资源采购和后续管理始终在同一条链路里完成。',
    primaryLabel: '立即体验',
    primaryTo: '/products',
    secondaryLabel: '查看详情',
    secondaryTo: '/about',
  },
  {
    key: 'global',
    title: '多地节点 · 全球低延迟互联',
    desc: '覆盖香港、美国与国内多地优质节点，三网 CN2 / BGP 线路优化回国；跨区域组网、跨境业务秒级响应，适合建站、代理、跨境电商与出海 SaaS。',
    primaryLabel: '选购节点',
    primaryTo: '/products',
    secondaryLabel: '查看线路',
    secondaryTo: '/help',
  },
  {
    key: 'security',
    title: '企业级安全 · 稳定可靠交付',
    desc: 'T3+ 数据中心 + BGP 多线接入 + 100G 抗 DDoS 防护；实名认证、权限分级与操作留痕保障账户安全，长期业务和合规场景稳定承载。',
    primaryLabel: '查看防护',
    primaryTo: '/products',
    secondaryLabel: '在线咨询',
    secondaryTo: '/help',
  },
  {
    key: 'value',
    title: '低门槛套餐 · 直享实惠价',
    desc: '新客首单 2 核 2G 云服务器 39 元/年起，轻量云电脑按月订阅即开即用；优惠券、折扣券灵活叠加，配置随业务弹性升级，先用后付更省心。',
    primaryLabel: '立即抢购',
    primaryTo: '/products',
    secondaryLabel: '查看优惠',
    secondaryTo: '/products',
  },
  {
    key: 'support',
    title: '企业客服 · 一对一专属服务',
    desc: '7×24 小时工单、官方QQ群与一对一商务对接，覆盖选型、部署、迁移、运维与结算；支持对公结算、批量采购、子账号协作与统一对账。',
    primaryLabel: '联系客服',
    primaryTo: '/help',
    secondaryLabel: '企业采购',
    secondaryTo: '/about',
  },
]

export interface Capability {
  index: string
  title: string
  en: string
}

export const CAPABILITIES: readonly Capability[] = [
  { index: '01', title: '弹性计算', en: 'ELASTIC COMPUTE' },
  { index: '02', title: '全球部署', en: 'GLOBAL DEPLOYMENT' },
  { index: '03', title: '独享资源', en: 'DEDICATED RESOURCES' },
  { index: '04', title: '服务保障', en: 'SERVICE & SECURITY' },
]

export const GROW_POINTS: readonly string[] = [
  '按业务选择 CPU、内存与存储规格',
  '国内节点，承载网站与应用访问',
  '从资源开通到部署，统一服务入口',
]

export const RELATED_TILES: readonly { title: string; desc: string }[] = [
  { title: '国内 · 轻量', desc: '标准业务主机，适合官网与轻量应用' },
  { title: '按需选择', desc: '从轻量应用到企业业务' },
  { title: '灵活部署', desc: '国内、香港及海外资源' },
  { title: '稳定承载', desc: '云服务器与独享硬件' },
]

export interface Region {
  key: string
  label: string
  cta: string
}

export const REGIONS: readonly Region[] = [
  { key: 'cn', label: '中国大陆', cta: '选择国内云服务器' },
  { key: 'us', label: '美国', cta: '选择美国云服务器' },
  { key: 'hk', label: '香港', cta: '选择香港云服务器' },
]

/** 业务接入流程；旧站为图标 + 箭头，这里用文字与层级表达同一顺序。 */
export const ACCESS_FLOW: readonly string[] = ['业务访问', '区域接入', '云上部署']

export interface Solution {
  key: string
  label: string
  title: string
  description: string
  points: readonly string[]
}

export const SOLUTIONS: readonly Solution[] = [
  {
    key: 'ecommerce',
    label: '电商',
    title: '电商解决方案',
    description:
      '我们提供一站式的电商解决方案，将业务运营、数据分析、安全防护等多方面服务融为一体，确保您的电商业务顺畅无阻。',
    points: ['业务运营优化', '数据分析与挖掘', '支付链路协同', '安全防护'],
  },
  {
    key: 'game',
    label: '游戏',
    title: '游戏云解决方案',
    description:
      '针对高并发、低时延和稳定交付场景，整合弹性计算、流量调度、告警巡检和节点容灾能力，支撑游戏业务稳定运行。',
    points: ['弹性资源调度', '低时延接入优化', '活动峰值承载', '节点容灾与监控'],
  },
  {
    key: 'security',
    label: '安全',
    title: '安全行业解决方案',
    description:
      '围绕身份认证、权限管理、日志留痕和风险告警构建防护体系，帮助企业把安全能力前置到采购、交付和运维全链路。',
    points: ['身份认证与权限隔离', '日志审计与追踪', '安全策略编排', '异常访问防护'],
  },
  {
    key: 'website',
    label: '网站',
    title: '网站托管解决方案',
    description:
      '从建站部署、性能优化到备案支撑和日常巡检，为展示站、业务站和内容站提供一站式上云托管方案。',
    points: ['建站资源快速开通', '性能与稳定性优化', '多站点托管协同', '备案与运维支撑'],
  },
  {
    key: 'finance',
    label: '金融',
    title: '金融业务解决方案',
    description:
      '围绕资金处理、敏感操作留痕、故障兜底与高可用资源编排，帮助金融场景建立更稳妥的基础设施与运维体系。',
    points: ['账单与计费链路清晰', '核心资源高可用部署', '关键操作审计留痕', '合规场景支撑'],
  },
  {
    key: 'go-global',
    label: '出海',
    title: '出海业务解决方案',
    description:
      '面向跨境业务提供全球节点部署、区域路由优化、多地资源调度与统一交付支持，帮助业务更快覆盖海外用户。',
    points: ['全球节点接入', '跨区域链路优化', '多地资源统一调度', '海外业务稳定交付'],
  },
  {
    key: 'government',
    label: '政府',
    title: '政企上云解决方案',
    description:
      '针对政企项目周期长、流程严谨和运维要求高的特点，提供从资源规划、权限管理到持续服务支撑的整套方案。',
    points: ['资源统一规划与交付', '权限分级与流程控制', '文档化交付管理', '长期运维与服务保障'],
  },
]

/**
 * 商品类型码 → 中文名。
 *
 * 新后端 `groupNodeResponse` 只给 `product_type` 码，没有旧站的
 * `first_product_group_name`，因此用后端稳定的枚举码映射；
 * 未知码原样展示，不猜成「其他」，避免新类型上线后被错误归类。
 */
export const PRODUCT_TYPE_LABEL: Record<string, string> = {
  cloud_server: '云服务器',
  physical_machine: '独立服务器',
  bare_metal: '裸金属',
  game_cloud: '游戏云',
  cloud_desktop: '云电脑',
  web_hosting: '虚拟主机',
  cdn: 'CDN',
  other_services: '其他服务',
}
