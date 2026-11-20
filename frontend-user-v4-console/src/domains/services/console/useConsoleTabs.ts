import { DialogPlugin } from 'tdesign-vue-next/es/dialog/plugin';
import { MessagePlugin } from 'tdesign-vue-next/es/message/plugin';
import { computed, reactive, ref, watch } from 'vue';

import { listServiceLedger } from '@/api/domains/serviceLedger';
import servicesApi from '@/api/domains/services';
import type { ServiceLedgerEntry } from '@/domains/finance/serviceLedger';
import type {
  ConsoleSelectOption,
  MonitorChartRecord,
  MonitorRangePayload,
  NatForwardingRecord,
  PagedList,
  ServiceOperationLogRecord,
  ServiceOperationLogSummary,
} from '@/types/client';
import { getErrorMessage } from '@/utils/error';

type MonitorRangePreset = '3h' | '24h' | '7d' | '30d';

/** 汇总来自服务端全服务口径；未加载/加载失败时必须为 null，不能谎报 ¥0.00。 */
interface FinanceSummaryState {
  incomeCents: number | null;
  expenseCents: number | null;
  refundCents: number | null;
}

/** `total` 同样可空：「加载失败」与「确实 0 条」必须可区分。 */
interface FinanceState {
  loading: boolean;
  list: ServiceLedgerEntry[];
  total: number | null;
  page: number;
  page_size: number;
  summary: FinanceSummaryState;
  error: string;
}

function emptyFinanceSummary(): FinanceSummaryState {
  return { incomeCents: null, expenseCents: null, refundCents: null };
}

function createEmptyLogsState() {
  return {
    loading: false,
    list: [] as ServiceOperationLogRecord[],
    total: 0,
    page: 1,
    page_size: 10,
    category: '',
    keyword: '',
    summary: {
      total: 0,
      today_total: 0,
      latest_created_at: '',
      service_name: '',
    } as ServiceOperationLogSummary,
  };
}

function createEmptyFinanceState(): FinanceState {
  return {
    loading: false,
    list: [] as ServiceLedgerEntry[],
    total: 0,
    page: 1,
    page_size: 10,
    summary: emptyFinanceSummary(),
    error: '',
  };
}

export interface UseConsoleTabsOptions {
  serviceId: { value: number };
  /** 路由参数原文：服务流水路径按原样拼接，不做 Number() 转换。 */
  serviceIdText: { value: string };
}

export function useConsoleTabs(options: UseConsoleTabsOptions) {
  const { serviceId, serviceIdText } = options;

  const monitorState = reactive({
    loading: false,
    range: '3h' as MonitorRangePreset,
    window: null as MonitorRangePayload | null,
    supported: true,
    message: '',
    error: '',
    charts: [] as MonitorChartRecord[],
  });

  const natState = reactive({
    loading: false,
    submitting: false,
    supported: true,
    message: '',
    error: '',
    can_create: false,
    protocols: [] as ConsoleSelectOption[],
    list: [] as NatForwardingRecord[],
  });
  const natVisible = ref(false);
  const natForm = reactive({ name: '', ext_port: '', int_port: '', protocol: '' });

  const logsState = reactive(createEmptyLogsState());
  const financeState = reactive<FinanceState>(createEmptyFinanceState());
  const loadedTabs = reactive({ monitor: false, security: false, nat: false, logs: false, finance: false });

  // 竞态防护：快速切换监控范围/翻页时，慢的旧响应不得覆盖新数据（对齐 useRecords.ts 的 requestSeq 模式）
  let monitorRequestSeq = 0;
  let natRequestSeq = 0;
  let logsRequestSeq = 0;
  let financeRequestSeq = 0;

  function resetLazyTabs() {
    loadedTabs.monitor = false;
    loadedTabs.security = false;
    loadedTabs.nat = false;
    loadedTabs.logs = false;
    loadedTabs.finance = false;
  }

  async function loadMonitor(force = false) {
    const requestSeq = ++monitorRequestSeq;
    monitorState.loading = true;
    monitorState.error = '';
    try {
      const params: Record<string, unknown> = { range: monitorState.range };
      if (force) params.fresh = 1;
      const res = await servicesApi.serviceMonitorBatch(serviceId.value, params, { timeout: 12000 });
      if (requestSeq !== monitorRequestSeq) return false;
      const payload = res.data || {};
      monitorState.supported = payload.supported !== false;
      monitorState.message = String(payload.message || '');
      monitorState.window = payload.range || null;
      monitorState.charts = Array.isArray(payload.charts) ? payload.charts : [];
      return true;
    } catch (error: unknown) {
      if (requestSeq !== monitorRequestSeq) return false;
      monitorState.error = getErrorMessage(error, '加载监控数据失败');
      return false;
    } finally {
      if (requestSeq === monitorRequestSeq) monitorState.loading = false;
    }
  }

  async function loadNatForwardings() {
    const requestSeq = ++natRequestSeq;
    natState.loading = true;
    natState.error = '';
    try {
      const res = await servicesApi.serviceNatForwardings(serviceId.value);
      if (requestSeq !== natRequestSeq) return false;
      const payload = res.data || {};
      natState.supported = payload.supported !== false;
      natState.message = String(payload.message || '');
      natState.error = String(payload.error || '');
      natState.can_create = Boolean(payload.can_create);
      natState.protocols = Array.isArray(payload.protocols) ? payload.protocols : [];
      natState.list = Array.isArray(payload.list) ? payload.list : [];
      return true;
    } catch (error: unknown) {
      if (requestSeq !== natRequestSeq) return false;
      natState.error = getErrorMessage(error, '加载 NAT 转发失败');
      return false;
    } finally {
      if (requestSeq === natRequestSeq) natState.loading = false;
    }
  }

  function openNatForwardingDialog() {
    natForm.name = '';
    natForm.ext_port = '';
    natForm.int_port = '';
    natForm.protocol = String(natState.protocols[0]?.value || '');
    natVisible.value = true;
  }

  async function submitNatForwarding() {
    const name = natForm.name.trim();
    const externalPort = natForm.ext_port.trim();
    const internalPort = natForm.int_port.trim();
    const protocol = natForm.protocol.trim();

    if (!name || !internalPort || !protocol) {
      MessagePlugin.warning('请填写完整的端口转发信息');
      return;
    }

    if (!isValidPort(internalPort) || (externalPort !== '' && !isValidPort(externalPort))) {
      MessagePlugin.warning('端口范围应为 1 到 65535');
      return;
    }

    natState.submitting = true;
    try {
      const response = await servicesApi.createNatForwarding(serviceId.value, {
        name,
        ext_port: externalPort || undefined,
        int_port: internalPort,
        protocol,
      });
      natVisible.value = false;
      const message = String((response.data as { message?: unknown } | undefined)?.message || '').trim();
      MessagePlugin.success(message || '端口转发创建成功');
      await loadNatForwardings();
    } catch (error: unknown) {
      MessagePlugin.error(getErrorMessage(error, '创建端口转发失败'));
    } finally {
      natState.submitting = false;
    }
  }

  function deleteNatForwarding(forwarding: NatForwardingRecord) {
    const forwardingId = Number(forwarding.id || 0);
    if (!forwardingId || forwarding.can_delete === false) return;

    const dialog = DialogPlugin.confirm({
      header: '删除端口转发',
      body: `确定删除端口转发“${String(forwarding.name || forwardingId)}”吗？删除后相关流量将不再转发，且不可恢复。`,
      theme: 'danger',
      confirmBtn: { content: '删除', theme: 'danger' },
      cancelBtn: '取消',
      onConfirm: async () => {
        dialog.setConfirmLoading(true);
        natState.submitting = true;
        try {
          const response = await servicesApi.deleteNatForwarding(serviceId.value, forwardingId);
          const message = String((response.data as { message?: unknown } | undefined)?.message || '').trim();
          MessagePlugin.success(message || '端口转发删除成功');
          await loadNatForwardings();
          dialog.hide();
        } catch (error: unknown) {
          MessagePlugin.error(getErrorMessage(error, '删除端口转发失败'));
        } finally {
          natState.submitting = false;
          dialog.setConfirmLoading(false);
        }
      },
    });
  }

  // C-26：t-pagination 变更每页条数时会同时 emit page-size-change 与 change
  // （node_modules/tdesign-vue-next/es/pagination/pagination.mjs:266-292 的 onSelectorChange 里
  // setInnerPageSize 触发 page-size-change，nextTick 内再调 onChange），
  // 两个事件里都发请求会打两次接口。page 与 page_size 已由 v-model 写入状态，
  // 这里只把页码重置到第一页，翻页与刷新统一交给 @change。
  function handleLogsPageSizeChange() {
    logsState.page = 1;
  }

  /**
   * SC-21：category / keyword 原先只存在于请求参数里、没有任何 UI 写入，属于死字段。
   * 后端 ListServiceOperationLogsRequest 同时支持这两个筛选项，因此这里补齐 UI 侧的入口
   * （日志 tab 的筛选条），而不是把字段删掉。
   */
  function handleLogsSearch() {
    logsState.page = 1;
    void loadLogs();
  }

  /** 清空筛选：关键词与分类一起复位，只发一次请求。 */
  function resetLogsFilters() {
    logsState.keyword = '';
    logsState.category = '';
    logsState.page = 1;
    void loadLogs();
  }

  const logsHasActiveFilters = computed(() => Boolean(logsState.keyword.trim() || logsState.category));

  function handleFinancePageSizeChange() {
    financeState.page = 1;
  }

  async function loadLogs() {
    const requestSeq = ++logsRequestSeq;
    logsState.loading = true;
    try {
      const params: Record<string, unknown> = { page: logsState.page, page_size: logsState.page_size };
      if (logsState.category) params.category = logsState.category;
      if (logsState.keyword.trim()) params.keyword = logsState.keyword.trim();
      const res = await servicesApi.serviceOperationLogs(serviceId.value, params);
      if (requestSeq !== logsRequestSeq) return false;
      const payload: PagedList<ServiceOperationLogRecord> & { summary?: ServiceOperationLogSummary } = res.data || {
        list: [],
        total: 0,
      };
      logsState.list = Array.isArray(payload.list) ? payload.list : [];
      logsState.total = Number(payload.total || 0);
      logsState.summary = { ...logsState.summary, ...(payload.summary || {}) };
      return true;
    } catch (error: unknown) {
      if (requestSeq !== logsRequestSeq) return false;
      MessagePlugin.error(getErrorMessage(error, '加载操作日志失败'));
      return false;
    } finally {
      if (requestSeq === logsRequestSeq) logsState.loading = false;
    }
  }

  async function loadFinanceLogs() {
    const requestSeq = ++financeRequestSeq;
    // 切服务后旧请求可能才回包：请求发出时的服务 ID 必须与当前一致，否则直接丢弃。
    const requestedServiceId = serviceIdText.value;
    financeState.loading = true;
    financeState.error = '';
    try {
      const result = await listServiceLedger(requestedServiceId, financeState.page, financeState.page_size);
      if (requestSeq !== financeRequestSeq || requestedServiceId !== serviceIdText.value) return false;
      financeState.list = result.items;
      financeState.total = result.total;
      financeState.summary = {
        incomeCents: result.summary.incomeCents,
        expenseCents: result.summary.expenseCents,
        refundCents: result.summary.refundCents,
      };
      return true;
    } catch (error: unknown) {
      if (requestSeq !== financeRequestSeq || requestedServiceId !== serviceIdText.value) return false;
      // 失败必须清空旧数据与旧汇总：留着上一个服务/上一页的数字比空列表更误导。
      // 错误只走标签页内的提示条（与监控/安全组同口径），不再叠一条 toast。
      financeState.list = [];
      // 条数置 null 而不是 0：失败时「共 0 条」会被读成「这个服务没有资金往来」。
      financeState.total = null;
      financeState.summary = emptyFinanceSummary();
      financeState.error = getErrorMessage(error, '加载财务日志失败');
      return false;
    } finally {
      if (requestSeq === financeRequestSeq) financeState.loading = false;
    }
  }

  // 切换服务：丢弃在途请求、清空旧服务的流水与汇总，避免旧数据在新实例下短暂可见。
  watch(serviceIdText, () => {
    financeRequestSeq++;
    financeState.loading = false;
    financeState.list = [];
    financeState.total = 0;
    financeState.page = 1;
    financeState.summary = emptyFinanceSummary();
    financeState.error = '';
  });

  return {
    monitorState,
    natState,
    natVisible,
    natForm,
    logsState,
    financeState,
    loadedTabs,
    resetLazyTabs,
    loadMonitor,
    loadNatForwardings,
    openNatForwardingDialog,
    submitNatForwarding,
    deleteNatForwarding,
    loadLogs,
    loadFinanceLogs,
    handleLogsPageSizeChange,
    handleLogsSearch,
    resetLogsFilters,
    logsHasActiveFilters,
    handleFinancePageSizeChange,
  };
}

function isValidPort(value: string): boolean {
  const port = Number(value);

  return Number.isInteger(port) && port >= 1 && port <= 65535;
}
