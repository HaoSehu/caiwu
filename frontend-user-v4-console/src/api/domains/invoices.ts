import { SILENT_ERROR_CONFIG } from '@/api/http';
import { invoiceId, readInvoice, readInvoicePage } from '@/domains/finance/invoice';
import request from '@/utils/request';

const invoicesPath = '/client/billing/invoices';

function invoicePath(id: string) {
  return `${invoicesPath}/${invoiceId(id)}`;
}

function matchingInvoice(id: string, payload: unknown) {
  const invoice = readInvoice(payload);
  if (invoice.id !== id) throw new Error('返回的账单编号不匹配');
  return invoice;
}

export async function listInvoices(page: number, pageSize: number) {
  const response = await request.get<unknown>(invoicesPath, {
    ...SILENT_ERROR_CONFIG,
    params: { page, page_size: pageSize },
  });
  return readInvoicePage(response.data);
}

export async function getInvoice(id: string) {
  const response = await request.get<unknown>(invoicePath(id), SILENT_ERROR_CONFIG);
  return matchingInvoice(id, response.data);
}

export async function payInvoiceFromBalance(id: string, key: string) {
  const response = await request.post<unknown>(`${invoicePath(id)}/pay/balance`, undefined, {
    ...SILENT_ERROR_CONFIG,
    headers: { 'Idempotency-Key': key },
  });
  const invoice = matchingInvoice(id, response.data);
  if (invoice.status !== 'paid' || invoice.paidCents !== invoice.payableCents) {
    throw new Error('付款结果待核实，请刷新账单');
  }
  return invoice;
}
