<template>
  <article class="sms-page" :data-mobile-view="isMobile ? 'card' : undefined">
    <section class="sms-hero">
      <div class="sms-container">
        <p class="sms-hero__kicker">短信服务</p>
        <h1 class="sms-hero__title">按条计费的短信发送能力</h1>
        <p class="sms-hero__desc">
          购买资源包后即可通过控制台或开放 API 发送业务短信。先扣资源包，不足部分按量从余额扣费；
          被防刷拦截的号码不计费。
        </p>
      </div>
    </section>

    <section class="sms-container sms-section">
      <header class="sms-section__head">
        <h2>选择资源包</h2>
        <p>资源包按「条数 × 有效期」售卖，先到期的先扣。</p>
      </header>

      <div v-if="loading" class="sms-state">正在加载资源包…</div>
      <div v-else-if="error" class="sms-state sms-state--error">
        <p>{{ error }}</p>
        <button type="button" class="sms-btn sms-btn--plain" @click="load">重新加载</button>
      </div>
      <div v-else-if="skus.length === 0" class="sms-state">
        暂无可购买的资源包，请联系客服。
      </div>

      <ul v-else class="sms-sku-list">
        <li
          v-for="sku in skus"
          :key="sku.id"
          class="sms-sku"
          :class="{ 'is-active': selectedId === sku.id }"
        >
          <button type="button" class="sms-sku__button" @click="select(sku)">
            <span class="sms-sku__name">{{ sku.name }}</span>
            <span class="sms-sku__count">{{ sku.count.toLocaleString() }} 条</span>
            <span class="sms-sku__valid">有效期 {{ sku.valid_days }} 天</span>
            <span class="sms-sku__price">¥{{ sku.price }}</span>
            <span v-if="!sku.purchasable" class="sms-sku__unavailable">暂不可购买</span>
            <span v-if="sku.description" class="sms-sku__desc">{{ sku.description }}</span>
          </button>
        </li>
      </ul>
    </section>

    <section v-if="selected" class="sms-container sms-checkout">
      <div class="sms-checkout__summary">
        <div>
          <strong>{{ selected.name }}</strong>
          <span>{{ selected.count.toLocaleString() }} 条 · 有效期 {{ selected.valid_days }} 天</span>
        </div>
        <div class="sms-checkout__qty">
          <label for="sms-qty">购买份数</label>
          <input id="sms-qty" v-model.number="quantity" type="number" min="1" max="10" />
        </div>
        <div class="sms-checkout__total">
          <span>应付</span>
          <strong>¥{{ totalAmount }}</strong>
        </div>
        <button
          type="button"
          class="sms-btn sms-btn--primary"
          :disabled="!selected.purchasable"
          @click="goBuy"
        >
          {{ !selected.purchasable ? '暂不可购买' : loggedIn ? '立即购买' : '登录后购买' }}
        </button>
      </div>
      <p class="sms-checkout__hint">
        下单后进入控制台完成支付；同一资源包存在待支付账单时会直接复用，不会重复建单。
      </p>
    </section>

    <section class="sms-container sms-section">
      <h2>计费与限制</h2>
      <dl class="sms-faq">
        <div>
          <dt>怎么计费</dt>
          <dd>每条按单价计费（长短信按拆分条数计）；先扣资源包，不足部分从账户余额按量扣除。</dd>
        </div>
        <div>
          <dt>哪些不计费</dt>
          <dd>被防刷规则拦截、额度不足或号码非法的发送不会产生费用。</dd>
        </div>
        <div>
          <dt>签名要求</dt>
          <dd>发送前需先申请短信签名并审核通过，未同步到上游的签名无法发送。</dd>
        </div>
        <div>
          <dt>资源包有效期</dt>
          <dd>到期后剩余条数失效、不退款；系统会优先消耗先到期的资源包。</dd>
        </div>
      </dl>
    </section>
  </article>
</template>

<script setup>
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { MessagePlugin } from 'tdesign-vue-next'

import { fetchSmsPackages } from '@/api/sms'
import { getToken, isSessionExpired } from '@/utils/auth'
import { navigateToConsole } from '@/utils/consoleUrl'
import { buildWebsiteSmsPackagePath } from '@/utils/productRoute'

const route = useRoute()
const router = useRouter()

const skus = ref([])
const loading = ref(false)
const error = ref('')
const selectedId = ref(0)
const quantity = ref(1)
const isMobile = ref(false)

const selected = computed(() => skus.value.find((item) => item.id === selectedId.value) || null)

// 资源包编码：/products/sms/{code} 里唯一可信的来源
const activeCode = computed(() => String(route.params.code || ''))

const totalAmount = computed(() => {
  if (!selected.value) return '0.00'
  return (Number(selected.value.price) * Math.max(1, quantity.value)).toFixed(2)
})

const loggedIn = computed(() => Boolean(getToken()) && !isSessionExpired())

async function load() {
  loading.value = true
  error.value = ''
  try {
    const res = await fetchSmsPackages()
    const list = Array.isArray(res?.data?.list) ? res.data.list : []
    skus.value = list
    applyRouteSelection(list)
  } catch (err) {
    error.value = String(err?.message || '加载资源包失败，请稍后重试')
    skus.value = []
  } finally {
    loading.value = false
  }
}

// 深链里的 code 优先：命中了就选它，否则退回首项（货架改版/下架时不至于空白）
function applyRouteSelection(list) {
  const code = activeCode.value
  const matched = code ? list.find((sku) => String(sku.code) === code) : null
  const target = matched || list[0] || null
  selectedId.value = target ? target.id : 0
  quantity.value = 1
}

function select(sku) {
  selectedId.value = sku.id
  quantity.value = 1

  // 已在资源包详情路由时同步 code（同一条路由记录内的参数替换，不会重挂载页面）；
  // 从 /sms 概览进来时不改地址，避免换路由记录导致整页重渲染、滚动位置丢失。
  if (
    route.name === 'WwwProductsSmsPackage' &&
    sku.code &&
    activeCode.value !== String(sku.code)
  ) {
    void router.replace(buildWebsiteSmsPackagePath(sku.code))
  }
}

// 前进/后退切换资源包时组件被复用，需要跟着地址同步选中态
watch(activeCode, (code) => {
  if (!code || skus.value.length === 0) return
  const matched = skus.value.find((sku) => String(sku.code) === code)
  if (matched && matched.id !== selectedId.value) {
    selectedId.value = matched.id
    quantity.value = 1
  }
})

function goBuy() {
  if (!selected.value) return

  // 未配价的货架项不允许进入下单流程（后端也会拒，但前端不该把用户送进去）
  if (!selected.value.purchasable) {
    MessagePlugin.warning('该资源包暂未开放购买')
    return
  }

  if (!loggedIn.value) {
    // 登录后回跳到控制台资源包页，避免用户在官网反复找入口
    navigateToConsole('/client/login', { redirect: '/client/sms/packages' })
    return
  }

  if (quantity.value < 1 || quantity.value > 10) {
    MessagePlugin.warning('份数需在 1–10 之间')
    return
  }

  // 购买动作只发生在登录后的控制台：官网不持有下单凭证，也不自建收银台
  navigateToConsole('/client/sms/packages', { sku: selected.value.id, qty: quantity.value })
}

function syncViewport() {
  isMobile.value = typeof window !== 'undefined' && window.innerWidth < 768
}

onMounted(() => {
  syncViewport()
  window.addEventListener('resize', syncViewport)
  void load()
})
</script>

<style scoped lang="scss">
.sms-page {
  background: var(--td-bg-color-page);
  padding-bottom: 64px;
}

.sms-container {
  width: 100%;
  max-width: 1120px;
  margin: 0 auto;
  padding: 0 20px;
}

.sms-hero {
  padding: 56px 0 40px;
  border-bottom: 1px solid var(--td-component-stroke);
  background: var(--td-bg-color-container);

  &__kicker {
    margin: 0 0 8px;
    color: var(--td-text-color-secondary);
    font-size: 13px;
  }

  &__title {
    margin: 0;
    font-size: 32px;
    font-weight: 600;
    line-height: 1.3;
  }

  &__desc {
    max-width: 680px;
    margin: 14px 0 0;
    color: var(--td-text-color-secondary);
    font-size: 14px;
    line-height: 1.8;
  }
}

.sms-section {
  padding-top: 40px;

  &__head {
    margin-bottom: 18px;

    h2 {
      margin: 0;
      font-size: 20px;
      font-weight: 600;
    }

    p {
      margin: 8px 0 0;
      color: var(--td-text-color-secondary);
      font-size: 13px;
    }
  }

  > h2 {
    margin: 0 0 18px;
    font-size: 20px;
    font-weight: 600;
  }
}

.sms-state {
  padding: 40px 0;
  color: var(--td-text-color-secondary);
  font-size: 14px;
  text-align: center;

  &--error {
    color: var(--td-error-color);
  }
}

.sms-sku-list {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(240px, 1fr));
  gap: 16px;
  margin: 0;
  padding: 0;
  list-style: none;
}

.sms-sku {
  border: 1px solid var(--td-component-stroke);
  border-radius: 8px;
  background: var(--td-bg-color-container);
  transition: border-color 0.15s ease;

  &.is-active {
    border-color: var(--td-brand-color);
  }

  &__button {
    display: flex;
    width: 100%;
    padding: 20px;
    flex-direction: column;
    align-items: flex-start;
    gap: 8px;
    border: 0;
    background: transparent;
    cursor: pointer;
    text-align: left;
  }

  &__name {
    font-size: 15px;
    font-weight: 600;
  }

  &__count {
    font-size: 24px;
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }

  &__valid,
  &__desc {
    color: var(--td-text-color-secondary);
    font-size: 12px;
    line-height: 1.6;
  }

  &__price {
    color: var(--td-brand-color);
    font-size: 18px;
    font-weight: 600;
  }

  &__unavailable {
    color: var(--td-warning-color);
    font-size: 12px;
  }
}

.sms-checkout {
  margin-top: 24px;
  padding: 20px;
  border: 1px solid var(--td-component-stroke);
  border-radius: 8px;
  background: var(--td-bg-color-container);

  &__summary {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 20px;
  }

  &__qty {
    display: flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;

    input {
      width: 72px;
      padding: 6px 8px;
      border: 1px solid var(--td-component-border);
      border-radius: 4px;
      font-size: 13px;
    }
  }

  &__total {
    margin-left: auto;
    display: flex;
    align-items: baseline;
    gap: 8px;

    span {
      color: var(--td-text-color-secondary);
      font-size: 12px;
    }

    strong {
      color: var(--td-brand-color);
      font-size: 22px;
      font-variant-numeric: tabular-nums;
    }
  }

  &__hint {
    margin: 12px 0 0;
    color: var(--td-text-color-secondary);
    font-size: 12px;
  }
}

.sms-btn {
  padding: 10px 20px;
  border-radius: 4px;
  cursor: pointer;
  font-size: 14px;

  &--primary {
    border: 1px solid var(--td-brand-color);
    background: var(--td-brand-color);
    color: #fff;

    &:disabled {
      border-color: var(--td-component-border);
      background: var(--td-bg-color-component-disabled);
      color: var(--td-text-color-disabled);
      cursor: not-allowed;
    }
  }

  &--plain {
    border: 1px solid var(--td-component-border);
    background: transparent;
    color: var(--td-text-color-primary);
  }
}

.sms-faq {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 20px 32px;
  margin: 0;

  dt {
    margin-bottom: 6px;
    font-size: 14px;
    font-weight: 600;
  }

  dd {
    margin: 0;
    color: var(--td-text-color-secondary);
    font-size: 13px;
    line-height: 1.8;
  }
}

@media (max-width: 767px) {
  .sms-hero {
    padding: 32px 0 24px;

    &__title {
      font-size: 24px;
    }
  }

  .sms-sku-list {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 12px;
  }

  .sms-checkout__summary {
    align-items: stretch;
    flex-direction: column;
  }

  .sms-checkout__total {
    margin-left: 0;
  }

  .sms-faq {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
