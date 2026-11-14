<template>
  <!-- data-mobile-view：手机端主容器形态标记（form）。与商品配置页一致——
       购买页在手机上以纵向表单一列排列配置项，桌面端不渲染该属性。 -->
  <div class="shop-wrap" :data-mobile-view="isPhone ? 'form' : undefined">
    <div class="shop-body">
      <div class="shop-main">
        <!-- 页面标题视觉隐藏：购买页是配置型界面，层级由各区块标签承担，
             h1 保留在无障碍树与 SEO 里说明页面主题（与商品配置页同一口径）。 -->
        <h1 class="sr-only">短信服务 - 资源包选购与计价</h1>

        <!-- 产品说明：与商品配置页同构的斜切徽标提示条 -->
        <div class="config-notice">
          <div class="config-notice__badge">
            <strong>产品说明</strong>
          </div>
          <p class="config-notice__copy">
            购买资源包后即可通过控制台或开放 API 发送业务短信；先扣资源包，不足部分按量从余额扣费，被防刷拦截的号码不计费。
          </p>
        </div>

        <!-- 资源包：横向选项块，与商品配置页的「地区 / 可用区」同一形态 -->
        <div class="qj-row">
          <div class="qj-label">资源包</div>
          <div class="qj-content">
            <p v-if="loading" class="qj-static">正在加载资源包…</p>
            <p v-else-if="error" class="qj-static">
              {{ error }}
              <button type="button" class="qj-inline-link" @click="load">
                重新加载
              </button>
            </p>
            <p v-else-if="!skus.length" class="qj-static">
              暂无可购买的资源包，请联系客服。
            </p>
            <div v-else class="qj-chips">
              <button
                v-for="sku in skus"
                :key="sku.id"
                type="button"
                class="qj-chip"
                :class="{ active: selectedId === sku.id }"
                :aria-pressed="selectedId === sku.id"
                @click="select(sku)"
              >
                {{ sku.name || `${sku.count} 条短信包` }}
              </button>
            </div>
          </div>
        </div>

        <!-- 规格：随资源包切换的只读信息，形态对齐配置页的静态信息行 -->
        <div v-if="selected" class="qj-row">
          <div class="qj-label">规格</div>
          <div class="qj-content">
            <p class="sms-spec">
              <span class="sms-spec__item"
                >{{ selected.count.toLocaleString() }} 条</span
              >
              <span class="sms-spec__item"
                >有效期 {{ selected.valid_days }} 天</span
              >
              <span class="sms-spec__item sms-spec__price"
                >¥{{ selected.price }} / 份</span
              >
              <span v-if="!selected.purchasable" class="sms-spec__unavailable"
                >暂不可购买</span
              >
            </p>
            <p v-if="selected.description" class="sms-spec__desc">
              {{ selected.description }}
            </p>
          </div>
        </div>

        <!-- 购买份数 -->
        <div v-if="selected" class="qj-row">
          <div class="qj-label">购买份数</div>
          <div class="qj-content">
            <div class="sms-qty">
              <button
                type="button"
                class="sms-qty__step"
                aria-label="减少一份"
                :disabled="safeQuantity <= 1"
                @click="stepQuantity(-1)"
              >
                −
              </button>
              <input
                id="sms-qty"
                v-model.number="quantity"
                type="number"
                min="1"
                max="10"
                inputmode="numeric"
                aria-label="购买份数"
                @blur="normalizeQuantity"
              />
              <button
                type="button"
                class="sms-qty__step"
                aria-label="增加一份"
                :disabled="safeQuantity >= 10"
                @click="stepQuantity(1)"
              >
                +
              </button>
              <span class="sms-qty__hint"
                >共 {{ totalCount.toLocaleString() }} 条短信用量</span
              >
            </div>
          </div>
        </div>

        <!-- 计费与限制：配置区内的说明块，标题占左标签列 -->
        <div class="config-block">
          <h2 class="config-block-title">计费与限制</h2>
          <dl class="sms-faq">
            <div>
              <dt>怎么计费</dt>
              <dd>
                每条按单价计费（长短信按拆分条数计）；先扣资源包，不足部分从账户余额按量扣除。
              </dd>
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
            <div>
              <dt>购买流程</dt>
              <dd>
                点击购买即创建账单并直接进入支付页；同一资源包存在同数量的待支付账单时会直接复用，不会重复建单。
              </dd>
            </div>
          </dl>
        </div>
      </div>
    </div>

    <!-- 费用合计条：与商品配置页同一条 sticky 吸底条（合计在左、动作在右） -->
    <div class="allocation-footer">
      <div class="allocation-footer-inner">
        <div class="allocation-footer-main">
          <span class="allocation-footer-label">合计</span>
          <div class="allocation-footer-price">
            <span class="allocation-footer-symbol">¥</span>
            <span class="allocation-footer-num">{{ totalAmount }}</span>
          </div>
          <span class="allocation-footer-cycle">{{ footerCycleText }}</span>
        </div>
        <div class="allocation-footer-actions">
          <button
            type="button"
            class="allocation-footer-action"
            :disabled="!canBuy || submitting"
            :class="{ loading: submitting }"
            @click="goBuy"
          >
            {{ submitting ? "正在创建账单…" : buyButtonLabel }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { MessagePlugin } from 'tdesign-vue-next'

import { createSmsPackageOrder, fetchSmsPackages } from '@/api/sms'
import { usePhoneBreakpoint } from '@/composables/useMobileBreakpoint'
import { getToken, isSessionExpired } from '@/utils/auth'
import { buildConsoleUrl, isConsolePath, navigateToConsole } from '@/utils/consoleUrl'
import { buildWebsiteSmsPackagePath } from '@/utils/productRoute'

// 单次最多买 10 份：与后端下单参数校验保持一致，避免用户在页面上配出无效数量
const MAX_QUANTITY = 10

const route = useRoute()
const router = useRouter()

// 只用于手机端形态标记，布局本身由 CSS 断点控制
const { isMobile: isPhone } = usePhoneBreakpoint()

const skus = ref([])
const loading = ref(false)
const error = ref('')
const selectedId = ref(0)
const quantity = ref(1)
// 建单请求在飞行中：避免连点攒出多张账单（后端虽会复用，但多一次请求也是浪费）
const submitting = ref(false)

const selected = computed(() => skus.value.find((item) => item.id === selectedId.value) || null)

// 资源包编码：/products/sms/{code} 里唯一可信的来源
const activeCode = computed(() => String(route.params.code || ''))

function clampQuantity(value) {
  const num = Math.floor(Number(value))
  if (!Number.isFinite(num) || num < 1) return 1
  return Math.min(MAX_QUANTITY, num)
}

// 输入框允许中途清空/手打出界，展示与下单都走钳制后的值
const safeQuantity = computed(() => clampQuantity(quantity.value))

const totalCount = computed(() => (selected.value ? selected.value.count * safeQuantity.value : 0))

const totalAmount = computed(() => {
  if (!selected.value) return '0.00'
  return (Number(selected.value.price) * safeQuantity.value).toFixed(2)
})

const canBuy = computed(() => Boolean(selected.value?.purchasable))

const loggedIn = computed(() => Boolean(getToken()) && !isSessionExpired())

const buyButtonLabel = computed(() => {
  // 货架还在加载时不能显示「暂不可购买」，容易被误读成已停售
  if (loading.value) return '加载中…'
  if (!canBuy.value) return '暂不可购买'
  return loggedIn.value ? '立即购买' : '登录后购买'
})

const footerCycleText = computed(() => {
  if (!selected.value) return ''
  return `${safeQuantity.value} 份 · ${totalCount.value.toLocaleString()} 条`
})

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
  // 从 /products/sms 总览进来时不改地址，避免换路由记录导致整页重渲染、滚动位置丢失。
  if (
    route.name === 'WwwProductsSmsPackage' &&
    sku.code &&
    activeCode.value !== String(sku.code)
  ) {
    void router.replace(buildWebsiteSmsPackagePath(sku.code))
  }
}

function stepQuantity(delta) {
  quantity.value = clampQuantity(safeQuantity.value + delta)
}

function normalizeQuantity() {
  quantity.value = safeQuantity.value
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
  void submitOrder()
}

async function submitOrder() {
  if (!selected.value || submitting.value) return

  // 未配价的货架项不允许进入下单流程（后端也会拒，但前端不该把用户送进去）
  if (!canBuy.value) {
    MessagePlugin.warning('该资源包暂未开放购买')
    return
  }

  if (!loggedIn.value) {
    // 登录后落到控制台短信中心（跨站 redirect 只允许站内路径），页面上有回官网购买的入口
    navigateToConsole('/client/login', { redirect: '/client/sms' })
    return
  }

  submitting.value = true
  try {
    const res = await createSmsPackageOrder({
      sku_id: selected.value.id,
      quantity: safeQuantity.value,
    })
    const payload = res?.data || {}
    const invoiceId = Number(payload.invoice_id || 0)

    if (!invoiceId) {
      throw new Error('下单响应缺少账单号，请稍后重试')
    }

    // 账单已建好，直接进既有收银台（优惠券/会员折扣/混合支付全部复用账单链路）
    const payPath = `/client/invoices/${invoiceId}/pay`
    if (isConsolePath(buildConsoleUrl(payPath))) {
      MessagePlugin.error(
        '控制台地址未配置（VITE_CONSOLE_SITE_URL），暂时无法继续支付，请联系客服',
      )
      return
    }

    navigateToConsole(payPath)
    MessagePlugin.success(
      payload.invoice_no
        ? `账单 ${payload.invoice_no} 已创建，正在进入支付`
        : '账单已创建，正在进入支付',
    )
  } catch (err) {
    // 拦截器已经弹过提示（__handled）时不再重复提示
    if (!err?.__handled) {
      MessagePlugin.error(String(err?.message || '创建账单失败，请稍后重试'))
    }
  } finally {
    submitting.value = false
  }
}

onMounted(() => {
  void load()
})
</script>

<style scoped lang="scss">
/* 视觉口径与 pages/website/products/page.scss（云计算的购买页）同一套：
   页面骨架 / 区块行（左侧 92px 标签 + 右侧内容）/ 选项块 / 吸底合计条。
   两页的类名与尺寸必须保持同值，改动时两边同步。
   短信自身的差异只有内容：资源包选项、份数步进、计费说明。 */
.shop-wrap {
  max-width: 1440px;
  margin: 0 auto;
  padding: 0 20px;
  background: $bg-color-card;
}

.shop-body {
  display: block;
}

.shop-main {
  min-width: 0;
}

/* ===== 区块行：左标签 + 右内容 ===== */
.qj-row {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 20px;
  padding: 18px 0;
  border-bottom: 1px solid var(--www-hairline, #e5e6eb);

  &:first-of-type {
    padding-top: 24px;
  }
}

.qj-label {
  color: $text-color-primary;
  font-size: 14px;
  line-height: 42px;
  white-space: nowrap;
}

.qj-content {
  min-width: 0;
}

.qj-static {
  display: inline-block;
  margin: 0;
  padding: 10px 0;
  color: $text-color-primary;
  font-size: 14px;
  line-height: 1.6;
}

.qj-inline-link {
  margin-left: 8px;
  padding: 0;
  border: 0;
  background: none;
  color: $color-primary;
  font: inherit;
  cursor: pointer;

  &:hover {
    color: $color-primary-hover;
  }
}

/* 产品说明：提示条（与配置页同款斜切浅蓝徽标） */
.config-notice {
  display: flex;
  align-items: center;
  gap: 14px;
  margin: 16px 0;
  padding: 0 18px 0 0;
  border: 1px solid var(--www-hairline, #e5e6eb);
  background: $bg-color-card;
  box-shadow: 0 4px 16px rgba(32, 52, 88, 0.04);
}

.config-notice__badge {
  position: relative;
  flex-shrink: 0;
  padding: 6px 16px 6px 12px;
  background: linear-gradient(
    100deg,
    rgba(0, 87, 254, 0.1),
    rgba(0, 87, 254, 0.03)
  );

  /* 右缘斜切：与参考站同一个 22° 斜角，徽标到文案之间不断色 */
  &::after {
    content: "";
    position: absolute;
    top: 0;
    right: -9px;
    bottom: 0;
    width: 18px;
    background: inherit;
    transform: skewX(-22deg);
  }

  strong {
    position: relative;
    z-index: 1;
    color: $text-color-heading;
    font-size: 16px;
    font-weight: 700;
    line-height: 1.6;
    white-space: nowrap;
  }
}

.config-notice__copy {
  min-width: 0;
  margin: 0;
  color: $text-color-primary;
  font-size: 13px;
  line-height: 1.8;
}

/* 资源包：横向选项块，选中为品牌色实心块 */
.qj-chips {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
}

.qj-chip {
  min-width: 118px;
  height: 42px;
  padding: 0 18px;
  border: 0;
  border-radius: 0;
  background: $bg-color-muted;
  color: $text-color-secondary;
  font-size: 13px;
  cursor: pointer;
  transition:
    background-color $motion-fast ease,
    color $motion-fast ease;

  &:hover {
    color: $color-primary;
    background: $bg-color-hover;
  }

  &.active {
    background: $color-primary;
    color: $text-color-inverse;
    font-weight: 500;
  }
}

/* ===== 规格 / 份数 ===== */
.sms-spec {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 8px 20px;
  margin: 0;
  padding: 9px 0;
}

.sms-spec__item {
  color: $text-color-primary;
  font-size: 14px;
  line-height: 1.6;
}

.sms-spec__price {
  color: $color-price;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
}

.sms-spec__unavailable {
  color: $color-warning-text;
  font-size: 12px;
}

.sms-spec__desc {
  margin: 2px 0 0;
  color: $text-color-secondary;
  font-size: 12px;
  line-height: 1.7;
}

.sms-qty {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  min-height: 42px;

  input {
    width: 72px;
    height: 42px;
    padding: 0 10px;
    border: 1px solid $border-color;
    border-radius: 0;
    background: $bg-color-card;
    color: $text-color-primary;
    font: inherit;
    text-align: center;
    font-variant-numeric: tabular-nums;

    &:focus {
      border-color: $color-primary;
      outline: none;
    }
  }
}

.sms-qty__step {
  width: 42px;
  height: 42px;
  border: 1px solid $border-color;
  border-radius: 0;
  background: $bg-color-muted;
  color: $text-color-primary;
  font-size: 16px;
  line-height: 1;
  cursor: pointer;
  transition:
    background-color $motion-fast ease,
    color $motion-fast ease;

  &:hover:not(:disabled) {
    background: $bg-color-hover;
    color: $color-primary;
  }

  &:disabled {
    color: $text-color-disabled;
    cursor: not-allowed;
  }
}

.sms-qty__hint {
  color: $text-color-secondary;
  font-size: 12px;
}

/* ===== 配置块：与 qj-row 同构的内层块 ===== */
.config-block {
  display: grid;
  grid-template-columns: 92px minmax(0, 1fr);
  gap: 20px;
  padding: 18px 0;
  border-bottom: 1px solid var(--www-hairline, #e5e6eb);
}

/* 区块标题占据左标签列：h2 保留（与配置页同一结构），视觉上是标签 */
.config-block-title {
  grid-column: 1;
  grid-row: 1;
  margin: 0;
  color: $text-color-primary;
  font-size: 14px;
  font-weight: 400;
  line-height: 42px;
  white-space: nowrap;
}

.config-block > :not(.config-block-title) {
  grid-column: 2;
  min-width: 0;
}

.sms-faq {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px 32px;
  margin: 0;

  dt {
    color: $text-color-secondary;
    font-size: 13px;
    font-weight: 600;
    line-height: 1.6;
  }

  dd {
    margin: 4px 0 0;
    color: $text-color-primary;
    font-size: 13px;
    line-height: 1.8;
  }
}

/* ===== 费用合计条 ===== */
.allocation-footer {
  position: sticky;
  bottom: 0;
  z-index: 20;
  margin: 0 -20px;
  padding: 0 20px;
  border-top: 1px solid var(--www-hairline, #e5e6eb);
  background: $bg-color-card;
}

.allocation-footer-inner {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 20px;
  max-width: 1440px;
  margin: 0 auto;
  padding: 14px 20px;
}

.allocation-footer-main {
  display: grid;
  grid-template-columns: auto auto auto;
  align-items: baseline;
  justify-content: start;
  column-gap: 10px;
  row-gap: 2px;
  min-width: 0;
}

.allocation-footer-label {
  color: $text-color-secondary;
  font-size: 13px;
  line-height: 1.4;
}

.allocation-footer-price {
  display: inline-flex;
  align-items: baseline;
  gap: 2px;
  color: $color-price;
}

/* 金额排版：符号小一号、数字等宽，数量变化时整块不抽动 */
.allocation-footer-symbol {
  font-size: $font-price-symbol;
  font-weight: 600;
  line-height: 1;
}

.allocation-footer-num {
  font-size: $font-price-lg;
  font-weight: 600;
  line-height: 1.1;
  font-variant-numeric: tabular-nums;
}

.allocation-footer-cycle {
  color: $text-color-secondary;
  font-size: 12px;
  line-height: 1.4;
}

.allocation-footer-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: 12px;
  min-width: 0;
}

/* 购买主按钮：价格橙实心，与商品配置页的「加入购物车」同一款 */
.allocation-footer-action {
  flex: 0 0 auto;
  min-width: 148px;
  height: 48px;
  padding: 0 32px;
  border: none;
  border-radius: 4px;
  background: $color-price;
  color: $text-color-inverse;
  font-size: 16px;
  font-weight: 600;
  cursor: pointer;
  transition:
    background-color $motion-fast ease,
    opacity $motion-fast ease;

  &:hover:not(:disabled) {
    background: $color-price-hover;
  }

  &:active:not(:disabled) {
    background: $color-price-active;
  }

  &:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  /* 建单请求在飞行中：按钮不置灰（会让人以为不可用），只降不透明度 */
  &.loading {
    opacity: 0.7;
  }
}

/* ===== 响应式：断点与形态切换口径同商品配置页 ===== */
@media (max-width: $breakpoint-nav) {
  .shop-wrap {
    padding: 0 14px;
    padding-bottom: calc(24px + env(safe-area-inset-bottom, 0px));
  }

  /* 移动形态：区块改成「标签在上、内容在下」的单列 */
  .qj-row,
  .config-block {
    grid-template-columns: minmax(0, 1fr);
    gap: 10px;
    padding: 14px 0;
  }

  .qj-label,
  .config-block-title {
    line-height: 1.4;
    font-size: 16px;
    font-weight: 600;
    color: $text-color-heading;
  }

  .config-block-title,
  .config-block > :not(.config-block-title) {
    grid-column: 1;
    grid-row: auto;
  }

  /* 产品说明：徽标缩小、文案用小字，避免徽标把正文挤成细条（同配置页） */
  .config-notice {
    gap: 10px;
    padding-right: 12px;
  }

  .config-notice__badge {
    padding: 4px 12px 4px 8px;

    &::after {
      right: -7px;
      width: 14px;
    }

    strong {
      font-size: 14px;
    }
  }

  .config-notice__copy {
    font-size: 12px;
    line-height: 1.7;
  }

  /* 资源包选项：按 3 列铺开，与配置页的手机端选项块一致 */
  .qj-chips {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 8px;
  }

  .qj-chip {
    min-width: 0;
    height: 44px;
    padding: 0 8px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .sms-faq {
    grid-template-columns: minmax(0, 1fr);
    gap: 12px;
  }

  /* 合计条：sticky 在视口底部，到内容末尾时随页面一起滚走 */
  .allocation-footer {
    margin: 0;
    padding: 0;
    z-index: 30;
  }

  .allocation-footer-inner {
    padding: 8px 12px calc(8px + env(safe-area-inset-bottom, 0px));
    gap: 8px;
    flex-wrap: nowrap;
  }

  .allocation-footer-main {
    flex-shrink: 0;
  }

  .allocation-footer-label,
  .allocation-footer-cycle {
    white-space: nowrap;
  }

  .allocation-footer-actions {
    gap: 8px;
    flex-wrap: nowrap;
    margin-left: auto;
  }

  .allocation-footer-action {
    min-width: 112px;
    height: 44px;
    padding: 0 16px;
  }

  .allocation-footer-label {
    font-size: 12px;
  }

  .allocation-footer-symbol {
    font-size: 15px;
  }

  .allocation-footer-num {
    font-size: 22px;
  }

  .allocation-footer-cycle {
    font-size: 11px;
  }
}

@media (max-width: $breakpoint-compact) {
  /* 小屏一行放不下三段文案：份数/条数在「购买份数」行已经写明 */
  .allocation-footer-cycle {
    display: none;
  }
}
</style>
