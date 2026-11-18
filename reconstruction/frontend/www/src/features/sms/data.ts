/**
 * 短信资源包货架（官网展示数据）。
 *
 * **后端接口未实现，暂用静态数据，接口就绪后替换。**
 * 新 Go 后端目前没有 sms 域实现：`GET /api/v1/site/sms-packages` 只在
 * `internal/gen/api.gen.go` 里生成了接口存根（未实现的 default handler），
 * `internal/catalog`、`internal/content` 的 site 路由合计 6 条，没有 sms。
 * 因此本页**不发起任何请求**，也不写假的 `getJSON('/api/v1/site/sms-packages')`；
 * 等 handler 落地后，把 `SMS_PACKAGE_SKUS` 换成该端点的返回值即可，
 * 展示层字段不需要改。
 *
 * 字段口径：对照 `reconstruction/db/gen/models.go` 的 `SmsPackageSku`
 * （code / name / count / valid_days / price_cents / status / sort_order /
 * description）。注意 `api/openapi.yaml` 的 `SmsPackageSku` 写的是
 * `messages` / `enabled`，与 Go 结构体不一致（与 `features/site/api.ts`
 * 记录的商品契约差异同源）；这里以 Go 侧为准，接口落地时按实际响应再核一次。
 *
 * 价格一律**整数分**，展示交给 `formatCents`，不做任何浮点运算。
 * 下列数值抄自旧站接口测试的典型样例
 * （`backend/tests/Feature/Sms/SiteSmsCatalogTest.php`：1000 条 ¥19.00、
 * 2000 条 ¥35.50），**不是运营配置的真值**；接口接通前不要据此对外投放。
 */

/** 货架项（对外展示所需字段）。ID 用字符串，避免 uint64 超出 2^53 后静默丢精度。 */
export interface SmsPackageSku {
  /** 后端 uint64 主键，序列化为字符串 */
  id: string
  /** 货架编码（旧站 `/products/sms/{code}` 的段值来源） */
  code: string
  /** 展示名称 */
  name: string
  /** 包含发送条数 */
  count: number
  /** 有效期天数（自发放起算） */
  valid_days: number
  /** 售价，整数分 */
  price_cents: number
  /** 货架说明 */
  description: string
}

/**
 * 静态货架。
 *
 * 顺序与后端的 `sort_order, id` 口径一致（此处直接按展示顺序排列）。
 * `id` 用非数字占位串：这类数据不是真实主键，避免被误当成可请求的 ID。
 */
export const SMS_PACKAGE_SKUS: readonly SmsPackageSku[] = [
  {
    id: 'static-sms-1000-30d',
    code: 'sms-1000-30d',
    name: '1000 条 / 30 天',
    count: 1000,
    valid_days: 30,
    price_cents: 1900,
    description: '适合验证码与通知类小流量业务，到期未用完的条数失效。',
  },
  {
    id: 'static-sms-2000-30d',
    code: 'sms-2000-30d',
    name: '2000 条 / 30 天',
    count: 2000,
    valid_days: 30,
    price_cents: 3550,
    description: '适合中等发送量的业务，单价低于基础包。',
  },
]
