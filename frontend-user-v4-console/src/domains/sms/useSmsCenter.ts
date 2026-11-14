import { ref } from 'vue';

import smsApi from '@/api/domains/sms';
import type {
  SmsMessageRecord,
  SmsOverviewPayload,
  SmsPackageCatalogRecord,
  SmsResourcePackRecord,
  SmsResourcePackSummary,
  SmsSignatureRecord,
} from '@/types/sms';

/**
 * 短信控制台的数据加载。
 *
 * 只做「请求 + 状态」，不做展示决策：页面负责把空态、错误态、分页渲染出来。
 * 错误不在这里弹 toast，交给 DataState 的 error 态统一呈现（与 api-keys 页同口径）。
 */
export function useSmsCenter() {
  const overviewLoading = ref(false);
  const overviewError = ref('');
  const overview = ref<SmsOverviewPayload | null>(null);

  async function loadOverview(): Promise<void> {
    overviewLoading.value = true;
    overviewError.value = '';
    try {
      const res = await smsApi.overview();
      overview.value = res.data ?? null;
    } catch (error) {
      overviewError.value = String((error as Error)?.message || '加载短信概览失败');
      overview.value = null;
    } finally {
      overviewLoading.value = false;
    }
  }

  const messagesLoading = ref(false);
  const messagesError = ref('');
  const messages = ref<SmsMessageRecord[]>([]);
  const messagesTotal = ref(0);

  async function loadMessages(params: Record<string, unknown> = {}): Promise<void> {
    messagesLoading.value = true;
    messagesError.value = '';
    try {
      const res = await smsApi.messages(params);
      messages.value = Array.isArray(res.data?.list) ? (res.data.list as SmsMessageRecord[]) : [];
      messagesTotal.value = Number(res.data?.total ?? 0);
    } catch (error) {
      messagesError.value = String((error as Error)?.message || '加载发送记录失败');
      messages.value = [];
      messagesTotal.value = 0;
    } finally {
      messagesLoading.value = false;
    }
  }

  const catalogLoading = ref(false);
  const catalogError = ref('');
  const catalog = ref<SmsPackageCatalogRecord[]>([]);

  async function loadCatalog(): Promise<void> {
    catalogLoading.value = true;
    catalogError.value = '';
    try {
      const res = await smsApi.packageCatalog();
      catalog.value = Array.isArray(res.data?.list) ? res.data.list : [];
    } catch (error) {
      catalogError.value = String((error as Error)?.message || '加载资源包货架失败');
      catalog.value = [];
    } finally {
      catalogLoading.value = false;
    }
  }

  const packsLoading = ref(false);
  const packsError = ref('');
  const packs = ref<SmsResourcePackRecord[]>([]);
  const packsTotal = ref(0);
  const packsSummary = ref<SmsResourcePackSummary>({});

  async function loadPacks(params: Record<string, unknown> = {}): Promise<void> {
    packsLoading.value = true;
    packsError.value = '';
    try {
      const res = await smsApi.packages(params);
      packs.value = Array.isArray(res.data?.list) ? (res.data.list as SmsResourcePackRecord[]) : [];
      packsTotal.value = Number(res.data?.total ?? 0);
      packsSummary.value = (res.data?.summary as SmsResourcePackSummary) ?? {};
    } catch (error) {
      packsError.value = String((error as Error)?.message || '加载资源包失败');
      packs.value = [];
      packsTotal.value = 0;
    } finally {
      packsLoading.value = false;
    }
  }

  const signaturesLoading = ref(false);
  const signaturesError = ref('');
  const signatures = ref<SmsSignatureRecord[]>([]);
  const signaturesTotal = ref(0);

  async function loadSignatures(params: Record<string, unknown> = {}): Promise<void> {
    signaturesLoading.value = true;
    signaturesError.value = '';
    try {
      const res = await smsApi.signatures(params);
      signatures.value = Array.isArray(res.data?.list) ? (res.data.list as SmsSignatureRecord[]) : [];
      signaturesTotal.value = Number(res.data?.total ?? 0);
    } catch (error) {
      signaturesError.value = String((error as Error)?.message || '加载签名失败');
      signatures.value = [];
      signaturesTotal.value = 0;
    } finally {
      signaturesLoading.value = false;
    }
  }

  return {
    overview,
    overviewLoading,
    overviewError,
    loadOverview,
    messages,
    messagesLoading,
    messagesError,
    messagesTotal,
    loadMessages,
    catalog,
    catalogLoading,
    catalogError,
    loadCatalog,
    packs,
    packsLoading,
    packsError,
    packsTotal,
    packsSummary,
    loadPacks,
    signatures,
    signaturesLoading,
    signaturesError,
    signaturesTotal,
    loadSignatures,
  };
}

/**
 * 金额展示：后端一律用「分」传整型，避免浮点显示误差。
 */
export function formatCents(cents: number | null | undefined): string {
  const value = Number(cents ?? 0) / 100;

  return `¥${value.toFixed(2)}`;
}

/**
 * 比率展示：后端返回 0–1 的小数（4 位精度），这里转百分比。
 */
export function formatRate(rate: number | null | undefined): string {
  const value = Number(rate ?? 0);

  return `${(value * 100).toFixed(2)}%`;
}
