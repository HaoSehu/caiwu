<template>
  <!-- 「费用明细」：桌面合计条的上拉面板与手机抽屉共用同一份结构。
       按「基础 → 配置 → 优惠 → 合计」分组，金额列右对齐等宽，
       与账单类页面的口径一致。 -->
  <div class="cost-detail">
    <t-alert
      v-if="purchaseRequirementList.length"
      theme="warning"
      role="alert"
      class="cost-detail__alert"
    >
      <template #title>购买要求：{{ purchaseRequirementSummary }}</template>
    </t-alert>

    <section class="cost-group">
      <h3 class="cost-group__title">基础费用</h3>
      <dl class="cost-lines">
        <div class="cost-line">
          <dt>{{ baseRow.label }}</dt>
          <dd>¥{{ baseRow.amount }}</dd>
        </div>
        <div v-if="Number(setupFee) > 0" class="cost-line">
          <dt>开通费</dt>
          <dd>¥{{ setupFee }}</dd>
        </div>
      </dl>
    </section>

    <section v-if="rows.length || extraRows.length" class="cost-group">
      <h3 class="cost-group__title">配置费用</h3>
      <dl class="cost-lines">
        <div v-for="row in rows" :key="row.key" class="cost-line">
          <dt>
            <span class="cost-line__label">{{ row.label }}</span>
            <span v-if="row.detail" class="cost-line__detail">{{
              row.detail
            }}</span>
          </dt>
          <dd>{{ row.amount ? `¥${row.amount}` : "—" }}</dd>
        </div>
        <div
          v-for="row in extraRows"
          :key="row.key"
          class="cost-line cost-line--muted"
        >
          <dt>{{ row.label }}</dt>
          <dd>+¥{{ row.amount }}</dd>
        </div>
      </dl>
    </section>

    <section v-if="discountRows.length" class="cost-group">
      <h3 class="cost-group__title">优惠</h3>
      <dl class="cost-lines">
        <div
          v-for="row in discountRows"
          :key="row.key"
          class="cost-line cost-line--discount"
        >
          <dt>{{ row.label }}</dt>
          <dd>{{ row.amount }}</dd>
        </div>
      </dl>
    </section>

    <div class="cost-summary">
      <span class="cost-summary__label"
        >合计<span v-if="cycleLabel" class="cost-summary__cycle"
          >（{{ cycleLabel }}）</span
        ></span
      >
      <strong class="cost-summary__amount">¥{{ totalPrice }}</strong>
    </div>
  </div>
</template>

<script setup>
defineProps({
  purchaseRequirementList: { type: Array, default: () => [] },
  purchaseRequirementSummary: { type: String, default: "" },
  setupFee: { type: String, default: "0.00" },
  baseRow: { type: Object, default: () => ({ label: "商品", amount: "" }) },
  rows: { type: Array, default: () => [] },
  extraRows: { type: Array, default: () => [] },
  discountRows: { type: Array, default: () => [] },
  totalPrice: { type: String, default: "" },
  cycleLabel: { type: String, default: "" },
});
</script>

<style scoped lang="scss">
/* 费用明细：桌面内联面板与手机抽屉共用，样式跟着组件走
   （页面的 page.scss 是 scoped 的，作用域对不上）。 */

.cost-detail__alert {
  margin: 0 0 16px;
  padding: 2px 0 2px 10px;
  border-left: 2px solid $color-warning;
  border-radius: 0;
  background: transparent;
  color: $color-warning-text;
  font-size: 12px;
  line-height: 1.6;

  :deep(.t-alert__icon) {
    display: none;
  }

  :deep(.t-alert__title) {
    color: $color-warning-text;
    font-size: 12px;
    font-weight: 500;
    line-height: 1.6;
  }
}

.cost-group + .cost-group {
  margin-top: 18px;
  padding-top: 16px;
  border-top: 1px solid $divider-color;
}

.cost-group__title {
  margin: 0 0 10px;
  color: $text-color-secondary;
  font-size: 12px;
  font-weight: 400;
  line-height: 1.4;
  letter-spacing: 0.04em;
}

.cost-lines {
  display: flex;
  flex-direction: column;
  margin: 0;
}

.cost-line {
  display: grid;
  // 金额列定宽并右对齐：位数不同时左缘不漂移
  grid-template-columns: minmax(0, 1fr) minmax(96px, auto);
  align-items: baseline;
  gap: 16px;
  padding: 5px 0;

  dt {
    min-width: 0;
    display: flex;
    align-items: baseline;
    gap: 8px;
    flex-wrap: wrap;
    color: $text-color-primary;
    font-size: 13px;
    line-height: 1.6;
  }

  dd {
    margin: 0;
    color: $text-color-primary;
    font-size: 13px;
    font-weight: 500;
    line-height: 1.6;
    text-align: right;
    white-space: nowrap;
    font-variant-numeric: tabular-nums;
  }
}

.cost-line__label {
  flex-shrink: 0;
}

// 配置项的具体取值：次级色，跟在标签后面而不是另起一行
.cost-line__detail {
  min-width: 0;
  color: $text-color-secondary;
  word-break: break-word;
}

.cost-line--muted {
  dt,
  dd {
    color: $text-color-secondary;
    font-size: 12px;
  }
}

.cost-line--discount {
  dt,
  dd {
    color: $color-success-text;
  }

  dd {
    font-weight: 600;
  }
}

.cost-summary {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 16px;
  margin-top: 16px;
  padding-top: 14px;
  border-top: 1px solid var(--www-hairline, #e5e6eb);
}

.cost-summary__label {
  color: $text-color-secondary;
  font-size: 13px;
}

.cost-summary__cycle {
  color: $text-color-placeholder;
}

.cost-summary__amount {
  color: $color-price;
  font-size: 24px;
  font-weight: 700;
  line-height: 1.1;
  font-variant-numeric: tabular-nums;
}
</style>
