<template>
  <section class="console-panel-section">
    <t-card title="操作日志" :bordered="false">
      <template #actions>
        <t-button :loading="logsState.loading" @click="loadLogs">刷新</t-button>
      </template>

      <!--
        SC-21：category / keyword 此前只存在于请求参数里、没有 UI 入口，属死字段；
        后端 ListServiceOperationLogsRequest 已支持这两个筛选项，这里补上。
      -->
      <div class="log-filters">
        <t-select
          v-model="logsState.category"
          clearable
          placeholder="全部类型"
          class="log-filters__category"
          @change="handleLogsSearch"
        >
          <t-option v-for="item in LOG_CATEGORY_OPTIONS" :key="item.value" :label="item.label" :value="item.value" />
        </t-select>
        <t-input
          v-model="logsState.keyword"
          clearable
          placeholder="搜索操作内容"
          class="log-filters__keyword"
          @enter="handleLogsSearch"
          @clear="handleLogsSearch"
        />
        <t-button variant="outline" @click="handleLogsSearch">查询</t-button>
        <t-button v-if="logsHasActiveFilters" variant="text" @click="resetLogsFilters">重置</t-button>
      </div>
      <div class="log-summary">
        <span>共 {{ logsState.summary.total || logsState.total || 0 }} 条</span>
        <span>今日 {{ logsState.summary.today_total || 0 }} 条</span>
        <span v-if="logsState.summary.latest_created_at"
          >最近 {{ formatDateTime(logsState.summary.latest_created_at) }}</span
        >
      </div>
      <div class="console-table-scroll" :data-mobile-view="isMobile ? 'scroll' : undefined">
        <t-table
          row-key="id"
          :data="logsState.list"
          :columns="logColumns"
          :loading="logsState.loading"
          :pagination="null"
          size="small"
        >
          <template #empty>
            <t-empty :description="logsState.total > 0 ? '未找到匹配结果' : '暂无操作日志'" />
          </template>
        </t-table>
      </div>
      <div v-if="logsState.total > 0" class="console-pagination">
        <t-pagination
          v-model="logsState.page"
          v-model:page-size="logsState.page_size"
          :total="logsState.total"
          :page-size-options="[10, 20, 50]"
          show-total
          @change="loadLogs"
          @page-size-change="handleLogsPageSizeChange"
        />
      </div>
    </t-card>
  </section>
</template>
<script setup lang="ts">
import { useDeviceLayout } from '@/composables/useDeviceLayout';
import { formatDateTime } from '@/utils/format';

import { logColumns } from '../../composables/useConsoleTables';
import { useServiceConsoleContext } from '../context';

const { isMobile } = useDeviceLayout();
const { logsState, loadLogs, handleLogsPageSizeChange, handleLogsSearch, resetLogsFilters, logsHasActiveFilters } =
  useServiceConsoleContext();

/** 与后端 ListServiceOperationLogsRequest 的 category 枚举一一对应。 */
const LOG_CATEGORY_OPTIONS = [
  { label: '电源操作', value: 'power' },
  { label: '重置密码', value: 'password' },
  { label: '重装系统', value: 'reinstall' },
  { label: '续费', value: 'renew' },
  { label: '端口转发', value: 'nat_forwarding' },
  { label: '安全组', value: 'security_group' },
  { label: '安全组规则', value: 'security_rule' },
  { label: '服务变更', value: 'service' },
];
</script>
<style scoped lang="less">
.log-filters {
  display: flex;
  flex-wrap: wrap;
  gap: var(--td-comp-margin-s);
  align-items: center;
  margin-bottom: var(--td-comp-margin-m);

  &__category {
    width: 10rem;
  }

  &__keyword {
    width: 16rem;
  }
}

@media (max-width: @screen-mobile-max) {
  .log-filters {
    &__category,
    &__keyword {
      width: 100%;
    }
  }
}
</style>
