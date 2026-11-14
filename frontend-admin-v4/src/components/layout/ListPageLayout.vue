<template>
  <div class="list-page-layout" :data-mobile-view="mobileView">
    <!-- 列表页单卡结构（Arco Pro views/list/search-table）：
         一张 a-card.general-card 内依次是 筛选区 → 分隔线 → 工具栏 → 表格/卡片 → 分页。
         不再拆成「筛选卡 + 内容卡」两张，也不再由页面自拼分页容器。 -->
    <a-card :bordered="false" class="general-card list-page-layout__card">
      <!-- 筛选区：紧凑表单，右侧查询/重置（即时筛选型页面可不传 filter-actions） -->
      <div v-if="$slots.filter" class="list-page-layout__filter">
        <a-form :model="{}" layout="inline" class="list-page-layout__form" @submit.prevent>
          <slot name="filter" />
        </a-form>
        <div v-if="$slots['filter-actions']" class="list-page-layout__filter-actions">
          <slot name="filter-actions" />
        </div>
      </div>

      <a-divider
        v-if="$slots.filter && ($slots.toolbar || $slots['toolbar-right'])"
        class="list-page-layout__divider"
      />

      <!-- 工具栏：左侧批量操作与选中计数，右侧新建/导出/刷新 -->
      <div v-if="$slots.toolbar || $slots['toolbar-right']" class="list-page-layout__toolbar">
        <div class="list-page-layout__toolbar-left">
          <slot name="toolbar" />
        </div>
        <div class="list-page-layout__toolbar-right">
          <slot name="toolbar-right" />
        </div>
      </div>

      <!-- 三态包裹：loading / empty / error 走同一套表达，页面只提供内容。
           注意 `:empty` 必须透传：骨架的 `v-if="!loading && (empty || error)"` 依赖它，
           但漏传时 data-state 收不到 empty，于是「进入空态分支」与「渲染空态内容」对不上，
           结果是 data-state 渲染成一个空 div —— 页面既不显示表格也不显示空态文案。
           实测 coupon-campaigns / users/verification 传 :empty 后整块内容消失。 -->
      <a-spin :loading="loading" class="list-page-layout__spin">
        <data-state
          v-if="!loading && (empty || error)"
          :loading="false"
          :empty="Boolean(empty)"
          :error="Boolean(error)"
          :error-text="errorText"
          :description="emptyText"
          @retry="emit('retry')"
        >
          <template v-if="$slots['empty-action']" #empty-action>
            <slot name="empty-action" />
          </template>
        </data-state>
        <slot v-else />
      </a-spin>

      <div v-if="$slots.pagination" class="list-page-layout__pagination">
        <slot name="pagination" />
      </div>
    </a-card>
  </div>
</template>
<script setup lang="ts">
/**
 * 列表页统一骨架（docs/DESIGN.md §5.1）。
 *
 * 插槽契约：
 * - `filter` / `filter-actions`：筛选区与查询/重置；即时筛选型页面可只传 filter。
 * - `toolbar` / `toolbar-right`：工具栏左右分组。
 * - 默认插槽：表格或卡片列表本体。**分页由页面经 a-table 原生 pagination 或 `pagination` 插槽提供**。
 * - `pagination`：手机卡片列表等无表格场景下的分页出口。
 * - `empty-action`：空态下一步入口（如「前往选购」）。
 *
 * 三态：传 `loading` / `empty` / `error` 即由骨架统一表达；不传则完全由默认插槽自理（兼容旧页面）。
 */
import DataState from '@/components/data-state/index.vue';

withDefaults(
  defineProps<{
    /** 手机端形态标记：只在手机断点传值，桌面端必须为 undefined（e2e 契约） */
    mobileView?: string;
    loading?: boolean;
    empty?: boolean;
    error?: boolean;
    errorText?: string;
    emptyText?: string;
  }>(),
  {
    mobileView: undefined,
    loading: false,
    empty: false,
    error: false,
    errorText: '',
    emptyText: '暂无数据',
  },
);

const emit = defineEmits<{
  (e: 'retry'): void;
}>();
</script>
<style lang="less" scoped>
.list-page-layout {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.list-page-layout__card {
  :deep(.arco-card-body) {
    padding: 20px;
  }
}

.list-page-layout__filter {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: flex-start;
  justify-content: space-between;
}

.list-page-layout__form {
  display: flex;
  flex: 1;
  flex-wrap: wrap;
  gap: 12px;
  align-items: center;
  min-width: 0;

  :deep(.arco-form-item) {
    margin-right: 0;
    margin-bottom: 0;
  }
}

.list-page-layout__filter-actions {
  display: inline-flex;
  gap: 8px;
  align-items: center;
}

.list-page-layout__divider {
  margin: 16px 0;
}

.list-page-layout__toolbar {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: center;
  justify-content: space-between;
  margin-bottom: 16px;
}

.list-page-layout__toolbar-left,
.list-page-layout__toolbar-right {
  display: inline-flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
}

.list-page-layout__spin {
  width: 100%;
}

.list-page-layout__pagination {
  display: flex;
  justify-content: flex-end;
  margin-top: 16px;
}

@media (max-width: 767.98px) {
  .list-page-layout__card {
    :deep(.arco-card-body) {
      padding: 12px;
    }
  }

  .list-page-layout__filter {
    flex-direction: column;
    align-items: stretch;
  }

  .list-page-layout__form {
    flex-direction: column;
    align-items: stretch;

    :deep(.arco-form-item) {
      width: 100%;
    }

    :deep(.arco-form-item-control-wrapper) {
      width: 100%;
    }
  }

  .list-page-layout__filter-actions {
    justify-content: stretch;
    // 窄屏下筛选动作按钮可能多达 4 个（查询/重置/分类管理/新建）：等分 flex 会把每个都压到
    // 放不下文字（实测 content-help 的「新建帮助文章」scrollWidth 93 > clientWidth 80）。
    // 改为按内容撑开 + 允许换行：一行放得下就均分剩余空间，放不下就折行。
    flex-wrap: wrap;

    :deep(.arco-btn) {
      flex: 1 1 auto;
      min-width: max-content;
      white-space: nowrap;
    }
  }

  .list-page-layout__pagination {
    justify-content: flex-start;
    // 分页在手机端不横向滚动：a-pagination 的「共 N 条 / 页码 / 每页条数 / 跳至」合计
    // 实测 530~624px，远超 327px 可用宽度；靠 overflow-x 滚动会把页码裁到视口外，
    // 触屏上又没有滚动提示，等于「分页消失」。改为整块折行，始终完整可见。
    overflow: visible;

    :deep(.arco-pagination) {
      flex-wrap: wrap;
      width: 100%;
      row-gap: 8px;

      // 页码行自身是 flex/nowrap 且宽度由内容决定（352px），会顶破容器。
      // 必须显式 min-width:0 + flex-wrap，页码才会折成两行而不是溢出。
      .arco-pagination-list {
        flex-wrap: wrap;
        min-width: 0;
      }
    }
  }

  // 工具栏在窄屏必须换行成上下两行，并禁止按钮被 flex 压窄。
  // 不处理时：toolbar 是 `display:flex; justify-content:space-between`，左侧标题/批量操作
  // 吃掉整行后，右侧主操作被挤到 44px 宽（实测 375px 下「新建活动」只露出半个字，
  // 六字按钮 scrollWidth 60 > clientWidth 44），且 overflow 为 visible 时直接溢出页面。
  .list-page-layout__toolbar {
    flex-direction: column;
    align-items: stretch;
    gap: 10px;
  }

  .list-page-layout__toolbar-left,
  .list-page-layout__toolbar-right {
    width: 100%;
    min-width: 0;
  }

  .list-page-layout__toolbar-right {
    justify-content: flex-start;

    // 主操作是整行的落点：按内容撑开、不参与收缩。
    // 只写 flex/white-space 还不够——Arco `.arco-btn` 自带 `min-width: 40px`，
    // 实测「新建活动」仍被压到 44px（scrollWidth 60），文字只露出半个字；
    // 必须把 min-width 提到 max-content 才会按内容撑开（实测 44 → 110）。
    :deep(.arco-btn) {
      flex: 0 0 auto;
      min-width: max-content;
      white-space: nowrap;
    }
  }
}
</style>
