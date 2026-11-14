import request from '@/app/http/request'

/**
 * 短信资源包公开货架。
 *
 * 未登录也要能看到价格与条数，所以走站点公开端点
 * `/api/v2/site/sms-packages`；下单仍在登录后的客户端链路。
 */
export function fetchSmsPackages() {
  return request.get('/v2/site/sms-packages')
}

/**
 * 创建短信资源包账单（需登录）。
 *
 * 官网虽然不持有收银台，但可以直接建单：返回 invoice_id 后跳控制台账单支付页即可，
 * 优惠券、混合支付、退款全部复用既有账单链路，不需要短信模块自带收银台。
 */
export function createSmsPackageOrder(payload) {
  return request.post('/v2/client/sms/packages/orders', payload)
}
