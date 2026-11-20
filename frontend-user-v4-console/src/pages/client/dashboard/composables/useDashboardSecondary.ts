/**
 * 拆分自 src/pages/client/dashboard/index.vue
 * 拆分日期：2026-10-11（纯机械搬移，零行为变化）
 * 职责：次屏数据加载（消费图表、帮助文章）及相关状态与重试
 */
import { onActivated, onDeactivated, onUnmounted, ref } from 'vue';

import accountApi from '@/api/domains/account';
import { listInvoices } from '@/api/domains/invoices';
import { listCashLedger } from '@/api/domains/ledger';
import { loadInvoiceYear } from '@/domains/finance/invoiceYear';
import { loadCashActivity } from '@/domains/finance/ledger';
import type { ContentArticleRecord } from '@/types/client';

export function resolvePagedList<T>(payload: { list?: T[] } | T[] | null | undefined): T[] {
  if (Array.isArray(payload)) return payload;
  if (Array.isArray(payload?.list)) return payload.list;
  return [];
}

export function toDateText(value: Date) {
  const year = value.getFullYear();
  const month = String(value.getMonth() + 1).padStart(2, '0');
  const day = String(value.getDate()).padStart(2, '0');
  return `${year}-${month}-${day}`;
}

export function useDashboardSecondary(fetchUnreadCount: (silent?: boolean) => Promise<unknown>) {
  const balanceLogsLoadFailed = ref(false);
  const invoicesLoadFailed = ref(false);
  const dailySpending = ref<{ date: string; cents: number }[] | null>(null);
  const invoiceYear = ref<Awaited<ReturnType<typeof loadInvoiceYear>> | null>(null);
  const balanceLogsLoaded = ref(false);
  const invoicesLoaded = ref(false);
  const recentHelpArticles = ref<ContentArticleRecord[]>([]);

  // 空闲期任务的取消句柄：requestIdleCallback 与 setTimeout 两种兜底各自要对应的取消函数。
  // 页面被 keep-alive 缓存后失活不会卸载组件；不取消的话，用户在别的页面时
  // 这两个空闲期任务仍会在 2s 兜底后触发整轮分页拉取（最坏 10 + 20 次请求）。
  let idleHandle: number | null = null;
  let idleScheduledAsIdleCallback = false;
  let secondaryRequested = false;
  // 分页拉取的代次：失活/卸载时自增，让在途的那一轮「不再发下一页、也不回写状态」。
  // 这里不发真正的 AbortSignal：clientApi 的调用签名统一不带 signal，改造面会扩散到 api 层；
  // 用代次守卫能在不触碰接口的前提下达到同样效果——最坏只是已发出的那一页请求白跑。
  let fetchGeneration = 0;
  let invoiceRequest = 0;
  let balanceRequest = 0;

  function cancelIdleTask() {
    // 取消空闲期任务的同时作废在途分页，否则用户在别的页面时它还会继续翻页并写回本页状态
    fetchGeneration += 1;
    if (idleHandle === null) return;
    if (idleScheduledAsIdleCallback) {
      window.cancelIdleCallback(idleHandle);
    } else {
      window.clearTimeout(idleHandle);
    }
    idleHandle = null;
  }

  function scheduleIdleTask(task: () => void) {
    cancelIdleTask();
    if (typeof window.requestIdleCallback === 'function') {
      idleScheduledAsIdleCallback = true;
      idleHandle = window.requestIdleCallback(
        () => {
          idleHandle = null;
          task();
        },
        { timeout: 2000 },
      );
      return;
    }
    idleScheduledAsIdleCallback = false;
    idleHandle = window.setTimeout(() => {
      idleHandle = null;
      task();
    }, 300);
  }

  onDeactivated(cancelIdleTask);
  onUnmounted(cancelIdleTask);

  // 失活时被取消的空闲期任务要补回来，否则「首屏没等空闲期就被切走」的这一次会永久丢图表数据；
  // 已经拿到结果（成功或失败）就不再重打，避免每次切回都发一轮分页请求。
  onActivated(() => {
    if (!secondaryRequested) return;
    if (balanceLogsLoaded.value && invoicesLoaded.value) return;
    const scope = balanceLogsLoaded.value ? 'invoices' : invoicesLoaded.value ? 'balance' : 'all';
    scheduleIdleTask(() => void loadConsumptionCharts(scope));
  });

  // 消费图表数据（今年账单 + 近 7 天流水）：失败时置 failed 标志展示“加载失败 + 重试”，不再无限转圈
  // scope 让两个图表的「重试」各自只重拉自己那一份数据，不再因为局部重试把另一份也置为未加载。
  async function loadConsumptionCharts(scope: 'all' | 'balance' | 'invoices' = 'all') {
    const currentYear = new Date().getFullYear();
    const tasks: Promise<void>[] = [];
    const generation = fetchGeneration;

    if (scope !== 'invoices') {
      const request = ++balanceRequest;
      const isCurrent = () => generation === fetchGeneration && request === balanceRequest;
      const end = new Date();
      const start = new Date(end.getFullYear(), end.getMonth(), end.getDate() - 6);
      dailySpending.value = null;
      balanceLogsLoadFailed.value = false;
      balanceLogsLoaded.value = false;
      tasks.push(
        loadCashActivity(start, end, listCashLedger, isCurrent).then(
          ({ spendingByDay }) => {
            if (!isCurrent()) return;
            dailySpending.value = Array.from({ length: 7 }, (_, index) => {
              const date = toDateText(new Date(start.getFullYear(), start.getMonth(), start.getDate() + index));
              return { date, cents: spendingByDay[date] ?? 0 };
            });
            balanceLogsLoaded.value = true;
          },
          () => {
            if (!isCurrent()) return;
            balanceLogsLoadFailed.value = true;
            // 失败也要收尾：*Loaded 的语义是「这一份数据不再等待」。
            // 只置 failed 会让模板的 :loading="!balanceLogsLoaded" 永久为真，
            // t-loading 的遮罩会盖住失败态里的重试按钮，用户点不到。
            balanceLogsLoaded.value = true;
          },
        ),
      );
    }

    if (scope !== 'balance') {
      const request = ++invoiceRequest;
      const isCurrent = () => generation === fetchGeneration && request === invoiceRequest;
      invoiceYear.value = null;
      invoicesLoadFailed.value = false;
      invoicesLoaded.value = false;
      tasks.push(
        loadInvoiceYear(currentYear, listInvoices, isCurrent).then(
          (summary) => {
            if (!isCurrent()) return;
            invoiceYear.value = summary;
            invoicesLoaded.value = true;
          },
          () => {
            if (!isCurrent()) return;
            invoicesLoadFailed.value = true;
            invoicesLoaded.value = true;
          },
        ),
      );
    }

    await Promise.all(tasks);
  }

  // 次屏延迟加载：图表数据、帮助文章、未读数
  // 这些数据不阻塞首屏显示，提升感知速度
  async function loadSecondaryData() {
    secondaryRequested = true;
    try {
      const [helpRes, _unreadRes] = await Promise.allSettled([
        accountApi.helpArticles({ page: 1, page_size: 10 }),
        fetchUnreadCount(true),
      ]);

      if (helpRes.status === 'fulfilled') {
        recentHelpArticles.value = resolvePagedList(helpRes.value.data);
      }
    } catch (error) {
      // 静默失败，不影响首屏显示
      console.error('Failed to load secondary data:', error);
    }
    // 图表依赖多次分页请求，让出首帧：等主线程空闲后再启动，避免与首屏渲染争抢。
    // 统一走 scheduleIdleTask —— 它持有取消句柄，失活/卸载时能停下（见上方 cancelIdleTask）。
    scheduleIdleTask(() => void loadConsumptionCharts());
  }

  return {
    balanceLogsLoadFailed,
    invoicesLoadFailed,
    dailySpending,
    invoiceYear,
    balanceLogsLoaded,
    invoicesLoaded,
    recentHelpArticles,
    loadConsumptionCharts,
    loadSecondaryData,
  };
}
