import { withDefaultSystemDisk } from '@caiwu/shared/finance';
import {
  ACCOUNT_TRANSACTION_EVENT_MAP,
  getStatusLabel,
  PAYMENT_STATUS_MAP,
  toSelectOptions,
} from '@caiwu/shared/statusConfig';
import { computed, onActivated, onMounted, reactive, ref, shallowRef, watch } from 'vue';
import type { LocationQuery } from 'vue-router';
import { useRoute, useRouter } from 'vue-router';

import type { ApiEnvelope, ClientFinanceListParams, PagedList } from '@/types/client';
import { getErrorMessage } from '@/utils/error';
import { formatMoney } from '@/utils/format';

import { matchQuickFilterByRange, resolveQuickDateRange } from './dateFilters';

type AnyRecord = Record<string, unknown>;

export interface RecordListOptions<T> {
  fetcher: (params?: ClientFinanceListParams) => Promise<ApiEnvelope<PagedList<T>>>;
  errorMessage: string;
  pageSize?: number;
}

const PAGE_SIZE_OPTIONS = [10, 20, 50];
const QUERY_DATE_PATTERN = /^\d{4}-\d{2}-\d{2}$/;

export const PAYMENT_STATUS_OPTIONS = toSelectOptions(PAYMENT_STATUS_MAP, false);

// 用户端只展示支付渠道，插件名（如「易支付」）不得出现在任何面向用户的位置。
// 值是后端 ListPaymentsRequest 允许的网关 key，文案是渠道名，两者语义一致。
export const PAYMENT_GATEWAY_OPTIONS = [
  { label: '支付宝', value: 'alipay' },
  { label: '微信支付', value: 'wechat' },
];

export const BALANCE_EVENT_OPTIONS = toSelectOptions(ACCOUNT_TRANSACTION_EVENT_MAP, false);

export function fieldValue(value: unknown) {
  if (value === null || value === undefined || value === '') return '--';
  return String(value);
}

export { formatDateTime } from '@/utils/format';

// 计费周期英文键 → 用户端展示文案。列表「计费模式」列与详情页共用这一份映射：
// 周期由商品定价决定（下单时按商品周期写进订单/账单），这里只负责把键翻译成人话。
// semi_annual 是上游导入数据的另一种写法，与 semiannually 同义，必须一起映射，否则会漏出英文键。
const BILLING_CYCLE_LABEL_MAP: Record<string, string> = {
  monthly: '一个月',
  quarterly: '三个月',
  semi_annual: '半年',
  semi_annually: '半年',
  semiannually: '半年',
  biennially: '两年',
  triennially: '三年',
  annually: '一年',
  yearly: '一年',
  one_time: '按量',
  onetime: '按量',
  free: '免费',
};

const BILLING_CYCLE_KEYS = new Set(['billing_cycle', 'billingcycle', 'billingcycle_zh', 'period']);
const SNAPSHOT_DISPLAY_META_KEYS = new Set([
  'product_full_path',
  'product_path',
  'product_display_path',
  'product_path_segments',
  'first_product_group_name',
  'second_product_group_name',
  'third_product_group_name',
  // 管理端手工开通订单的流程元数据，不属于产品配置，不能展示给用户
  'trace_id',
  'source_type',
  'admin_manual',
]);

export function formatBillingCycle(value: unknown) {
  const raw = String(value ?? '').trim();
  if (!raw) return '--';
  return BILLING_CYCLE_LABEL_MAP[raw.toLowerCase()] || raw;
}

export function toRecord(value: unknown): AnyRecord {
  return value && typeof value === 'object' ? (value as AnyRecord) : {};
}

const SNAPSHOT_LABEL_MAP: Record<string, string> = {
  bw: '带宽',
  in_bw: '下行带宽',
  out_bw: '上行带宽',
  os: '操作系统',
  cpu: 'CPU',
  area: '区域',
  region: '区域',
  node: '节点',
  node_group: '节点分组',
  ip: 'IP数量',
  ip_num: 'IP数量',
  ipv6_num: 'IPv6数量',
  memory: '内存',
  hostname: '主机名',
  quantity: '数量',
  setup_fee: '初装费',
  base_amount: '基础金额',
  total_amount: '合计金额',
  config_amount: '配置金额',
  subtotal_amount: '小计金额',
  discount_amount: '优惠金额',
  amount: '金额',
  price: '价格',
  pricing: '价格',
  items: '配置项',
  meta: '扩展信息',
  configoption: '配置参数',
  kind: '类型',
  mode: '模式',
  target_label: '目标服务',
  target_service_id: '目标服务ID',
  product_id: '产品ID',
  product_name: '产品名称',
  billing_cycle: '周期',
  billingcycle: '周期',
  billingcycle_zh: '周期',
  period: '周期',
  remark: '备注',
  data_disk_size: '数据盘',
  system_disk_size: '系统盘',
  flow_limit: '流量上限',
  network_type: '网络类型',
  traffic_bill_type: '流量计费方式',
  stock_reserved: '数量',
  stock: '库存',
  ip_count: 'IP数量',
  memory_size: '内存',
  cpu_count: 'CPU核数',
};

export function snapshotLabel(value: unknown) {
  const key = String(value || '').trim();
  if (!key) return '--';
  return SNAPSHOT_LABEL_MAP[key] || key;
}

export function flattenSnapshot(
  obj: unknown,
  valueLabelMap: Record<string, string> = {},
): { label: string; value: string }[] {
  const source = toRecord(obj);
  const result: { label: string; value: string }[] = [];

  for (const [key, val] of Object.entries(source)) {
    if (SNAPSHOT_DISPLAY_META_KEYS.has(key)) continue;
    if (
      [
        'unit_setup_fee',
        'unit_base_amount',
        'unit_total_amount',
        'unit_config_amount',
        '_schema_version',
        '_schema_type',
      ].includes(key)
    ) {
      continue;
    }
    if (val === null || val === undefined || val === '') continue;
    if (key === 'items' && Array.isArray(val)) {
      val.forEach((item, index) => {
        const record = toRecord(item);
        result.push({
          label: snapshotLabel(
            record.label || record.name || record.option_name || record.spec_key || `${key}.${index + 1}`,
          ),
          value: formatSnapshotItem(record),
        });
      });
      continue;
    }

    if (val && typeof val === 'object' && !Array.isArray(val)) {
      const nested = flattenSnapshot(val, valueLabelMap);
      nested.forEach((item) => result.push({ label: `${snapshotLabel(key)} / ${item.label}`, value: item.value }));
    } else {
      result.push({ label: snapshotLabel(key), value: formatSnapshotValue(valueLabelMap[key] || val, key) });
    }
  }

  // 确保“合计金额 / total_amount”始终排在最后
  result.sort((a, b) => {
    const isTotalA = a.label === '合计金额' || a.label.includes('合计金额');
    const isTotalB = b.label === '合计金额' || b.label.includes('合计金额');
    if (isTotalA && !isTotalB) return 1;
    if (!isTotalA && isTotalB) return -1;
    return 0;
  });

  return result;
}

/**
 * 计价配置明细展平视图（带默认系统盘兜底）。
 * 兜底常量与补行逻辑收敛在 shared/finance，本端只保留各自的展平实现。
 *
 * 两类键不进这个视图：
 * - `meta`：调度用的内部元数据（kind / sku_id / service_id / target_label …），
 *   展开后是「扩展信息 / sku_id 1」这类对用户毫无意义的行；
 * - 金额汇总键：明细项自己已经带了「金额 ¥x」，再列一遍基础/配置/初装金额
 *   只是把同一个数字拆开重复。费用构成由订单详情的「费用明细」与账单摘要承担。
 *
 * 短信资源包的条数与有效期也不在这里补行：它们属于账单信息（`smsPackageInfo`），
 * 与账单号/类型/周期同处一个田字格，在中英文展示上不与明细项重复。
 */
const PRICING_SUMMARY_KEYS = new Set([
  'base_amount',
  'config_amount',
  'setup_fee',
  'subtotal_amount',
  'total_amount',
  'discount_amount',
]);

export function pricingSnapshotItems(snapshot: unknown): { label: string; value: string }[] {
  const source = withDefaultSystemDisk(snapshot);
  const displayable = Object.fromEntries(
    Object.entries(source).filter(([key]) => key !== 'meta' && !PRICING_SUMMARY_KEYS.has(key)),
  );
  return flattenSnapshot(displayable);
}

export function configValueLabelMap(row: AnyRecord | null | undefined): Record<string, string> {
  const snapshot = toRecord(row?.config_pricing_snapshot);
  const items = Array.isArray(snapshot.items) ? snapshot.items : [];
  return items.reduce(
    (result, item) => {
      const record = toRecord(item);
      const field = String(record.field || '').trim();
      const label = String(
        record.value_label || record.suboption_name || record.option_name || record.value || '',
      ).trim();
      if (field && label) result[field] = label;
      return result;
    },
    {} as Record<string, string>,
  );
}

function formatSnapshotItem(record: AnyRecord) {
  const value = fieldValue(
    record.value_label ||
      record.option_value_label ||
      record.suboption_label ||
      record.value ||
      record.option_value ||
      record.suboption_name ||
      record.suboption_name_first ||
      record.option_name_first ||
      record.version ||
      record.label ||
      record.name,
  );
  const amount = record.amount ?? record.total_amount ?? record.price ?? record.pricing ?? record.fee;
  const setupFee = record.setup_fee ?? record.setupfee;
  const parts = [value];
  if (amount !== null && amount !== undefined && amount !== '') parts.push(`金额 ¥${formatMoney(amount)}`);
  if (setupFee !== null && setupFee !== undefined && setupFee !== '') parts.push(`初装费 ¥${formatMoney(setupFee)}`);
  return parts.join(' / ');
}

function formatSnapshotValue(value: unknown, key = ''): string {
  if (value === null || value === undefined || value === '') return '--';
  if (Array.isArray(value)) {
    return value
      .map((item, index) => {
        if (item && typeof item === 'object') return `${index + 1}. ${formatSnapshotItem(toRecord(item))}`;
        return fieldValue(item);
      })
      .join('；');
  }
  if (value && typeof value === 'object') {
    return Object.entries(toRecord(value))
      .filter(([, childValue]) => childValue !== null && childValue !== undefined && childValue !== '')
      .map(([childKey, childValue]) => `${snapshotLabel(childKey)}：${formatSnapshotValue(childValue, childKey)}`)
      .join('；');
  }
  const raw = String(value);
  if (BILLING_CYCLE_KEYS.has(key)) return formatBillingCycle(raw);
  if (['bw', 'in_bw', 'out_bw'].includes(key) && /^\d+(?:\.\d+)?$/.test(raw)) return `${raw} Mbps`;
  if (key === 'memory' && /^\d+(?:\.\d+)?$/.test(raw)) return `${raw} MB`;
  if (['ip_num', 'ipv6_num', 'quantity'].includes(key) && /^\d+(?:\.\d+)?$/.test(raw)) return `${raw} 个`;
  return raw;
}

export function resolvePaymentStatusLabel(status: unknown) {
  return getStatusLabel(PAYMENT_STATUS_MAP, Number(status));
}

export function resolveAccountTransactionEventLabel(eventType: unknown) {
  return getStatusLabel(ACCOUNT_TRANSACTION_EVENT_MAP, String(eventType || ''));
}

export function resolveBalanceTheme(value: unknown) {
  return Number(value || 0) >= 0 ? 'success' : 'danger';
}

// 筛选项「未选」的统一判据：表单初值是空串，而 t-select 清空后是 undefined，
// 两者语义相同（都是「不过滤」），任何单一比较都会漏掉其中一种。
function isFieldEmpty(value: unknown): boolean {
  return value === '' || value === undefined || value === null;
}

function compactParams(params: ClientFinanceListParams): ClientFinanceListParams {
  return Object.fromEntries(
    Object.entries(params)
      .map(([key, value]) => [key, typeof value === 'string' ? value.trim() : value])
      .filter(([, value]) => value !== '' && value !== undefined && value !== null),
  ) as ClientFinanceListParams;
}

function resolveListPayload<T>(response: ApiEnvelope<PagedList<T>> | null | undefined) {
  const payload = response?.data;
  if (!payload || Array.isArray(payload)) {
    return { list: [] as T[], total: 0 };
  }
  const parsedTotal = Number(payload.total);
  return {
    list: Array.isArray(payload.list) ? payload.list : ([] as T[]),
    total: Number.isFinite(parsedTotal) ? parsedTotal : 0,
  };
}

// 财务记录列表统一引擎：筛选状态、URL 同步、快捷标签、日期范围联动与竞态防护的唯一实现。
// 订单/账单/充值三个域 composable 仅注入 fetcher 与错误文案，页面不再各自维护列表逻辑。
export function useRecordList<T>(options: RecordListOptions<T>) {
  const { fetcher, errorMessage } = options;
  const defaultPageSize = Number(options.pageSize) > 0 ? Number(options.pageSize) : 10;
  const route = useRoute();
  const router = useRouter();
  const loading = ref(false);
  const list = shallowRef<T[]>([]);
  const total = ref(0);
  const loadError = ref(false);
  const loadErrorText = ref('');
  // 请求序号防竞态：快速切换筛选时，晚返回的旧响应不会覆盖新结果
  let requestSeq = 0;
  const filters = reactive({
    page: 1,
    page_size: defaultPageSize,
    keyword: '',
    status: '' as string | number,
    type: '',
    start_date: '',
    end_date: '',
    quickFilter: '',
  });

  const hasRows = computed(() => list.value.length > 0);

  // 是否存在生效筛选（关键词/状态/类型/日期/快捷标签）：用于空态区分“暂无数据”与“未找到匹配结果”（DESIGN.md §4.3）。
  // quickFilter 必须单列：快捷标签当前都会物化成 status 或日期，但把判断挂在“物化结果”上是隐式耦合，
  // 一旦某个标签只表达语义不落参数，空态就会错回「暂无记录」。
  // 顺序说明：t-select 的 clearable 清空后值是 undefined 而非空串
  // （node_modules/tdesign-vue-next/es/select/select.mjs:596-607 的 onClear 走 setInnerValue(void 0)）。
  // 若只判 !== ''，用户点「清空」后 hasActiveFilters 仍是真，空态会错成「未找到匹配结果」
  // 并多出一个「清除筛选条件」按钮——筛选早已清空，这个按钮点了什么也不会发生。
  // status / type 走 isFieldEmpty，keyword 与日期由表单初值保证是字符串。
  const hasActiveFilters = computed(
    () =>
      filters.keyword.trim() !== '' ||
      !isFieldEmpty(filters.status) ||
      !isFieldEmpty(filters.type) ||
      filters.start_date !== '' ||
      filters.end_date !== '' ||
      filters.quickFilter !== '',
  );

  // 筛选与页码同步到 URL，刷新/回退不丢状态
  restoreFiltersFromQuery();

  // URL 由外部改变（浏览器前进/后退、从别处带 query 跳入同一路由且组件被复用）时，
  // 需要重新从 query 还原筛选并重载。自身 syncFiltersToQuery 写入的 query 会被
  // isQueryEqualToFilters 判定为「与当前筛选一致」而跳过，避免每次筛选多打一次请求。
  watch(
    () => route.query,
    (next) => {
      if (isQueryEqualToFilters(next)) return;
      restoreFiltersFromQuery();
      void loadList();
    },
  );

  function restoreFiltersFromQuery() {
    const query = route.query;
    // 以 query 为准做「全量还原」：缺失字段回到默认值，避免上一次筛选在 URL 变化后残留
    const page = Number(query.page);
    filters.page = Number.isFinite(page) && page > 0 ? page : 1;
    const pageSize = Number(query.page_size);
    filters.page_size = Number.isFinite(pageSize) && PAGE_SIZE_OPTIONS.includes(pageSize) ? pageSize : defaultPageSize;
    filters.keyword = typeof query.keyword === 'string' ? query.keyword : '';
    const statusParam = typeof query.status === 'string' && query.status !== '' ? Number(query.status) : Number.NaN;
    filters.status = Number.isFinite(statusParam) ? statusParam : '';
    filters.type = typeof query.type === 'string' ? query.type : '';
    if (typeof query.quick === 'string' && query.quick) {
      // 快捷标签与显式状态冲突时（标签 pending 但 status 已被手动改为其它值），以显式状态为准、熄灭标签。
      // 「没选状态」既可能是空串（表单初值）也可能是 undefined（t-select 清空），两种都算未选，
      // 此时标签负责物化 status=0；否则清空后刷新页面会让标签与参数脱节。
      const pendingConflict = query.quick === 'pending' && !isFieldEmpty(filters.status) && filters.status !== 0;
      filters.quickFilter = pendingConflict ? '' : query.quick;
      if (!pendingConflict && query.quick === 'pending' && isFieldEmpty(filters.status)) filters.status = 0;
      // 显式日期优先：手选区间命中快捷折算时 URL 同时带 quick 与日期，跨天后再按 quick 重算会漂移，
      // 因此只要 URL 有合法日期就采纳之，标签选中态由区间匹配回写
      const hasExplicitDates =
        typeof query.start_date === 'string' &&
        QUERY_DATE_PATTERN.test(query.start_date) &&
        typeof query.end_date === 'string' &&
        QUERY_DATE_PATTERN.test(query.end_date);
      if (hasExplicitDates && typeof query.start_date === 'string' && typeof query.end_date === 'string') {
        filters.start_date = query.start_date;
        filters.end_date = query.end_date;
        if (filters.quickFilter) {
          filters.quickFilter = matchQuickFilterByRange(filters.start_date, filters.end_date);
        }
      } else {
        const range = resolveQuickDateRange(query.quick);
        filters.start_date = range.start_date || '';
        filters.end_date = range.end_date || '';
      }
    } else {
      filters.start_date =
        typeof query.start_date === 'string' && QUERY_DATE_PATTERN.test(query.start_date) ? query.start_date : '';
      filters.end_date =
        typeof query.end_date === 'string' && QUERY_DATE_PATTERN.test(query.end_date) ? query.end_date : '';
      // 仅有显式日期的 URL（分享/回退/手工修改）也要反查到对应快捷标签，
      // 否则会显示「全部」选中但实际按 7 天/本月过滤。
      filters.quickFilter = matchQuickFilterByRange(filters.start_date, filters.end_date);
    }
  }

  function buildQueryFromFilters(): Record<string, string> {
    const next: Record<string, string> = {};
    if (filters.page > 1) next.page = String(filters.page);
    if (filters.page_size !== defaultPageSize) next.page_size = String(filters.page_size);
    if (filters.keyword?.trim()) next.keyword = filters.keyword.trim();
    if (filters.status !== '' && filters.status !== null && filters.status !== undefined)
      next.status = String(filters.status);
    if (filters.type) next.type = filters.type;
    if (filters.quickFilter) {
      next.quick = filters.quickFilter;
    }
    // 日期区间独立持久化：quick 仅表达标签语义，日期始终以显式值入库（写入侧复用读取侧的格式校验）
    if (filters.start_date && QUERY_DATE_PATTERN.test(filters.start_date)) next.start_date = filters.start_date;
    if (filters.end_date && QUERY_DATE_PATTERN.test(filters.end_date)) next.end_date = filters.end_date;
    return next;
  }

  function isQueryEqualToFilters(query: LocationQuery): boolean {
    const expected = buildQueryFromFilters();
    const keys = Object.keys(query);
    return (
      keys.length === Object.keys(expected).length && keys.every((key) => String(query[key] ?? '') === expected[key])
    );
  }

  function syncFiltersToQuery() {
    const next = buildQueryFromFilters();
    const current = route.query;
    const currentKeys = Object.keys(current);
    const changed =
      currentKeys.length !== Object.keys(next).length ||
      currentKeys.some((key) => String(current[key] ?? '') !== next[key]);
    if (!changed) return;
    void router.replace({ query: next });
  }

  function buildParams(): ClientFinanceListParams {
    return compactParams({
      page: filters.page,
      page_size: filters.page_size,
      keyword: filters.keyword,
      status: filters.status,
      type: filters.type,
      start_date: filters.start_date,
      end_date: filters.end_date,
    });
  }

  async function loadList() {
    const seq = ++requestSeq;
    loading.value = true;
    loadError.value = false;
    try {
      const response = await fetcher(buildParams());
      if (seq !== requestSeq) return;
      const payload = resolveListPayload<T>(response);
      list.value = payload.list;
      total.value = payload.total;
      syncFiltersToQuery();
    } catch (error: unknown) {
      if (seq !== requestSeq) return;
      loadError.value = true;
      loadErrorText.value = getErrorMessage(error, errorMessage);
      list.value = [];
      total.value = 0;
      // O-13：列表失败只由 DataState 的错误态（含「重新加载」出口）呈现。
      // 原先这里再弹一条同文案 toast，两者同时出现在屏幕上、互相遮挡，
      // 且 toast 3 秒后消失，用户回头只看到错误页却不知道刚才弹过什么。
    } finally {
      if (seq === requestSeq) loading.value = false;
    }
  }

  function handleSearch() {
    // 手动切换状态时，若与"待支付"标签语义冲突则熄灭标签，避免 URL 持久化矛盾组合
    if (filters.quickFilter === 'pending' && filters.status !== '' && filters.status !== 0) {
      filters.quickFilter = '';
    }
    filters.page = 1;
    void loadList();
  }

  // C-26：t-pagination 变更每页条数时会同时 emit page-size-change 与 change
  // （node_modules/tdesign-vue-next/es/pagination/pagination.mjs:266-292 的 onSelectorChange 里
  // setInnerPageSize 触发 page-size-change，nextTick 内再调 onChange），
  // 两个事件里都发请求会打两次接口。这里只重置页码，翻页统一由 @change 负责。
  function handlePageSizeChange() {
    filters.page = 1;
  }

  // W-17：筛选命中 0 条时原先只改文案不给出路，用户被困在「未找到匹配结果」上。
  // 复位只清筛选、不动页码以外的语义，随后重发一次列表请求。
  function resetFilters() {
    filters.keyword = '';
    filters.status = '';
    filters.type = '';
    filters.quickFilter = '';
    filters.start_date = '';
    filters.end_date = '';
    filters.page = 1;
    void loadList();
  }

  function applyQuickFilter(key: string) {
    filters.quickFilter = key;
    filters.page = 1;
    filters.status = '';
    filters.type = '';
    filters.start_date = '';
    filters.end_date = '';

    if (key === 'pending') {
      filters.status = 0;
    }
    const range = resolveQuickDateRange(key);
    filters.start_date = range.start_date || '';
    filters.end_date = range.end_date || '';
    void loadList();
  }

  // 日期范围选择器与快捷标签双向联动：
  // 快捷标签选中时日期由 applyQuickFilter 物化到 filters，选择器直接展示；
  // 手动改日期时若区间与某快捷标签折算结果一致则回写选中态，否则视为自定义区间
  const dateRange = computed<string[]>({
    get() {
      if (filters.start_date && filters.end_date) return [filters.start_date, filters.end_date];
      return [];
    },
    set(value) {
      const range = Array.isArray(value) ? value : [];
      const prevQuick = filters.quickFilter;
      // 选择器正常产出双值或空数组；清空或半开区间按空处理
      const [start, end] = range.length === 2 ? range : [];
      filters.start_date = start || '';
      filters.end_date = end || '';
      filters.quickFilter = matchQuickFilterByRange(filters.start_date, filters.end_date);
      // 由"待支付"标签带入的 status=0 随标签熄灭复位，避免显式状态残留
      if (prevQuick === 'pending' && filters.quickFilter !== 'pending' && filters.status === 0) {
        filters.status = '';
      }
      filters.page = 1;
      void loadList();
    },
  });

  onMounted(() => {
    void loadList();
  });

  // keep-alive 现在真的会缓存页面（Content.vue 按 route.name 做 key），onMounted 一生只跑一次，
  // 从别的页签切回来会看到上次留下的旧数据。这里补一次重新拉取，只在非首次激活时触发，
  // 避免刚挂载完紧跟着又来一次同样的请求。
  let activatedOnce = false;
  onActivated(() => {
    if (!activatedOnce) {
      activatedOnce = true;
      return;
    }
    void loadList();
  });

  return {
    loading,
    list,
    total,
    filters,
    hasRows,
    hasActiveFilters,
    loadError,
    loadErrorText,
    loadList,
    handleSearch,
    handlePageSizeChange,
    applyQuickFilter,
    resetFilters,
    dateRange,
  };
}
