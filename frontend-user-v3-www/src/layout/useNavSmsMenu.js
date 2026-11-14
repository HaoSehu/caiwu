import { ref } from 'vue'
import { fetchSmsPackages } from '@/api/sms'

// 与 useNavProductMenu 一致的缓存口径：导航下拉不重复打公开货架接口
const CACHE_TTL = 5 * 60 * 1000
let cachedItems = null
let cachedTimestamp = 0
let pendingRequest = null

function normalizeItem(item) {
  return {
    id: Number(item.id || 0),
    // code 是官网路径 /products/sms/{code} 的唯一来源，缺失就无法生成可分享链接
    code: String(item.code || ''),
    name: String(item.name || ''),
    count: Number(item.count || 0),
    valid_days: Number(item.valid_days || 0),
    price: String(item.price ?? ''),
  }
}

/**
 * 「产品」下拉里「短信服务」tab 的货架数据。
 *
 * 与产品类型同样懒加载：用户真的切到该 tab 时才请求公开货架接口
 * `/api/v2/site/sms-packages`（未登录可见，下单仍在控制台完成）。
 */
export function useNavSmsMenu() {
  const items = ref([])
  const loading = ref(false)
  const initialized = ref(false)

  async function load() {
    if (cachedItems && Date.now() - cachedTimestamp < CACHE_TTL) {
      items.value = cachedItems
      return
    }

    if (pendingRequest) {
      await pendingRequest
      return
    }

    loading.value = true
    pendingRequest = fetchSmsPackages()
      .then((res) => {
        const list = (res?.data?.list || [])
          .map(normalizeItem)
          // 没有 code 的货架项拼不出官网路径，直接丢弃好过给出一个会 404 的链接
          .filter((item) => item.code !== '')

        cachedItems = list
        cachedTimestamp = Date.now()
        items.value = list
      })
      .catch((error) => {
        // 与 useNavProductMenu/useNavContentMenu 同构：只告警不抛出，
        // 失败不写缓存（cachedItems 保持 null），下次 init 仍会重试
        console.warn('[useNavSmsMenu] 加载短信资源包失败', error)
        items.value = []
      })
      .finally(() => {
        loading.value = false
        pendingRequest = null
      })

    await pendingRequest
  }

  async function init() {
    if (initialized.value) return
    await load()
    // 空数组是合法结果（后台还没配资源包），也要算初始化成功，
    // 否则每次打开菜单都会重新打接口
    if (cachedItems) {
      initialized.value = true
    }
  }

  return { items, loading, init }
}
