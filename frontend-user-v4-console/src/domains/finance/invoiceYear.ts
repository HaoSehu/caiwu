import type { readInvoicePage } from './invoice';

type InvoicePage = ReturnType<typeof readInvoicePage>;

// Go 的账单列表没有付款日期筛选。只发布完整统计，超过读取预算时交由页面提示不可用。
export async function loadInvoiceYear(
  year: number,
  fetchPage: (page: number, pageSize: number) => Promise<InvoicePage>,
  isCurrent: () => boolean = () => true,
) {
  const pageSize = 100;
  const maxPages = 20;
  const months = Array.from({ length: 12 }, () => ({ cents: 0, count: 0 }));
  const seen = new Set<string>();
  let totalCents = 0;
  let unpaidCount = 0;
  let total: number | undefined;
  for (let page = 1; ; page++) {
    const batch = await fetchPage(page, pageSize);
    if (!isCurrent()) throw new Error('统计请求已过期');
    total ??= batch.total;
    if (
      batch.page !== page ||
      batch.pageSize !== pageSize ||
      total !== batch.total ||
      total > maxPages * pageSize ||
      batch.items.length !== Math.min(pageSize, total - seen.size)
    )
      throw new Error('未能取得完整账单列表');
    for (const invoice of batch.items) {
      if (seen.has(invoice.id)) throw new Error('账单分页数据已变化');
      seen.add(invoice.id);
      if (invoice.status === 'unpaid') unpaidCount++;
      if (invoice.status !== 'paid') continue;
      const date = new Date(invoice.paidAt ?? '');
      if (Number.isNaN(date.getTime())) throw new Error('已付账单缺少支付日期');
      if (date.getFullYear() !== year) continue;
      totalCents += invoice.paidCents;
      if (!Number.isSafeInteger(totalCents)) throw new Error('账单合计超出金额范围');
      const month = months[date.getMonth()];
      month.cents += invoice.paidCents;
      month.count++;
    }
    if (seen.size === total) return { months, totalCents, unpaidCount };
  }
}
