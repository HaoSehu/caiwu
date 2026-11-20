import { SILENT_ERROR_CONFIG } from '@/api/http';
import { CASH_ACCOUNT_TYPE, readLedgerPage } from '@/domains/finance/ledger';
import request from '@/utils/request';

const ledgerPath = '/client/finance/ledger';

/** 与服务端 `httpx.MaxPageSize` / `finance.MaxQueryLimit` 一致：page_size 上限 100。 */
const MAX_PAGE_SIZE = 100;

function positiveInteger(value: unknown, field: string) {
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 1)
    throw new Error(`流水查询参数 ${field} 无效`);
  return value;
}

function rfc3339(value: unknown, field: string) {
  if (typeof value !== 'string' || !value.trim() || Number.isNaN(new Date(value).getTime()))
    throw new Error(`流水查询参数 ${field} 必须是 RFC 3339 时间`);
  return value;
}

/**
 * 读取一页**现金**流水（`account_type=cash`）。
 *
 * `from` / `to` 必须是 RFC 3339 时间串（服务端按闭区间过滤），由聚合层生成；
 * 这里先校验再发请求——把非法参数挡在本地，避免服务端 422 变成一张空图。
 * 响应必须是 Go 的 `{ data, meta }`，解析交给 `readLedgerPage`
 * （PHP 嵌套信封直接拒绝，不做兜底）。
 */
export async function listCashLedger(page: number, pageSize: number, from: string, to: string) {
  const pageNumber = positiveInteger(page, 'page');
  const size = positiveInteger(pageSize, 'page_size');
  if (size > MAX_PAGE_SIZE) throw new Error('流水查询参数 page_size 超出上限');
  const response = await request.get<unknown>(ledgerPath, {
    ...SILENT_ERROR_CONFIG,
    params: {
      page: pageNumber,
      page_size: size,
      account_type: CASH_ACCOUNT_TYPE,
      from: rfc3339(from, 'from'),
      to: rfc3339(to, 'to'),
    },
  });
  return readLedgerPage(response.data);
}
