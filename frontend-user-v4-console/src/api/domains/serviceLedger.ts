import { SILENT_ERROR_CONFIG } from '@/api/http';
import { readServiceLedgerPage } from '@/domains/finance/serviceLedger';
import request from '@/utils/request';

const DECIMAL_ID = /^[1-9]\d*$/;

/**
 * 读取某个服务的资金流水（`GET /client/finance/services/{serviceId}/ledger`）。
 *
 * **一次请求拿齐列表 + 全服务汇总**：响应自带的 `summary` 就是整服务口径，不需要再发
 * 一次汇总请求，也不回落到全局流水 `/client/finance/ledger`。
 *
 * `serviceId` 用路由参数原样字符串，不做 `Number()` 转换——大整数 ID 转换会静默丢精度，
 * 而且这里只拼 URL，本来也不需要数值。响应必须是 Go 的 `{ data, meta, summary }`，
 * 解析交给 `readServiceLedgerPage`（PHP 嵌套信封直接拒绝，不做兜底）。
 */
export async function listServiceLedger(serviceId: string, page: number, pageSize: number) {
  if (typeof serviceId !== 'string' || !DECIMAL_ID.test(serviceId)) throw new Error('服务标识无效');
  const response = await request.get<unknown>(`/client/finance/services/${serviceId}/ledger`, {
    ...SILENT_ERROR_CONFIG,
    params: { page, page_size: pageSize },
  });
  return readServiceLedgerPage(response.data);
}
