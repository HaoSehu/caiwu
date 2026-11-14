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
