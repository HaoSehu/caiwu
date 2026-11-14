function toPositiveInt(value) {
  const number = Number(value)
  return Number.isInteger(number) && number > 0 ? number : 0
}

function normalizeTypeId(value) {
  const text = String(value ?? '').trim()
  return text === '' ? '' : text
}

export function readWebsiteProductRouteParams(route) {
  // 只认路径参数：旧版 ?type=&group= 查询串不再解析
  const typeId = normalizeTypeId(route?.params?.typeId)
  const groupId = toPositiveInt(route?.params?.groupId)
  return {
    typeId,
    groupId,
    childGroupId: toPositiveInt(route?.params?.childGroupId),
    productId: toPositiveInt(route?.params?.productId),
  }
}

export function hasWebsiteProductRouteParams(payload = {}) {
  return toPositiveInt(payload.productId) > 0
    || (payload.typeId !== '' && toPositiveInt(payload.groupId) > 0)
}

export function buildWebsiteProductPath(payload = {}) {
  const typeId = String(payload.typeId ?? '').trim()
  const groupId = toPositiveInt(payload.groupId)
  const childGroupId = toPositiveInt(payload.childGroupId)
  const productId = toPositiveInt(payload.productId)

  if (!typeId || !groupId || !productId) {
    return '/products'
  }

  if (childGroupId > 0) {
    return `/products/${typeId}/${groupId}/${childGroupId}/${productId}`
  }

  return `/products/${typeId}/${groupId}/${productId}`
}

// 目录级深链（只定位到地区、尚未选出商品）：导航与页面改写共用同一拼法，
// 避免各处继续手拼出 ?type=&group= 的旧查询串格式。
export function buildWebsiteProductGroupPath(payload = {}) {
  const typeId = String(payload.typeId ?? '').trim()
  const groupId = toPositiveInt(payload.groupId)

  if (!typeId || !groupId) {
    return '/products'
  }

  return `/products/${encodeURIComponent(typeId)}/${groupId}`
}

// 短信资源包货架项的官网路径：统一挂在 /products 下，与机器类产品共用一套路径形态，
// 便于分享、统计与后续扩展；code 缺失（数据异常）时回落到短信服务总览页
// `/products/sms`，不拼出 /products/sms/ 这种必然 404 的半截链接。
export function buildWebsiteSmsPackagePath(code) {
  const value = String(code ?? '').trim()
  return value === '' ? '/products/sms' : `/products/sms/${encodeURIComponent(value)}`
}

export function resolveWebsiteProductRoutePayloadByDetail(product) {
  const group = product?.group || {}
  const productId = toPositiveInt(product?.id)
  const currentGroupId = toPositiveInt(group.id)
  const parentGroupId = toPositiveInt(group.parent_id)
  const hasChildGroup = parentGroupId > 0

  return {
    // 商品链接的类型段只接受业务英文代号（cloud_server 等），不再输出旧代号
    typeId: String(group.product_type || ''),
    groupId: hasChildGroup ? parentGroupId : currentGroupId,
    childGroupId: hasChildGroup ? currentGroupId : 0,
    productId,
  }
}
