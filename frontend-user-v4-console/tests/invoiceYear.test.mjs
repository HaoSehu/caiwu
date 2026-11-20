import assert from 'node:assert/strict';
import { test } from 'node:test';

import { loadInvoiceYear } from '../src/domains/finance/invoiceYear.ts';

const record = (id, more = {}) => ({
  id: String(id),
  status: 'paid',
  paidAt: '2026-05-10T12:00:00Z',
  paidCents: 1,
  ...more,
});
const rows = Array.from({ length: 101 }, (_, i) => record(i + 1));
const getPage = (items) => (page, pageSize) => ({
  page,
  pageSize,
  total: items.length,
  items: items.slice((page - 1) * pageSize, page * pageSize),
});

test('uses paid date and exact cents from all pages, not the invoice creation date or face value', async () => {
  const fetch = getPage([
    ...rows,
    record(102, { paidAt: '2025-01-10T12:00:00Z' }),
    record(103, { status: 'unpaid', paidAt: null }),
  ]);
  const pages = [];
  const result = await loadInvoiceYear(2026, async (page, size) => {
    pages.push(page);
    return fetch(page, size);
  });
  assert.deepEqual(pages, [1, 2]);
  assert.deepEqual(result.months[4], { cents: 101, count: 101 });
  assert.equal(result.totalCents, 101);
  assert.equal(result.unpaidCount, 1);
});

test('a valid empty collection really totals zero', async () => {
  const result = await loadInvoiceYear(2026, getPage([]));
  assert.equal(result.totalCents, 0);
  assert.equal(result.months.length, 12);
});

test('refuses to display an incomplete, duplicated, changing or oversized result', async () => {
  const fetch = getPage(rows);
  for (const changed of [{ total: 102 }, { items: [] }, { items: [record(1)] }, { page: 1 }]) {
    await assert.rejects(loadInvoiceYear(2026, (p, n) => ({ ...fetch(p, n), ...(p === 2 ? changed : {}) })));
  }
  let reads = 0;
  await assert.rejects(
    loadInvoiceYear(2026, (p, n) => {
      reads++;
      return { ...fetch(p, n), total: 10000 };
    }),
  );
  assert.equal(reads, 1);
});

test('a paid invoice without its payment date or with an unrepresentable total is not zero', async () => {
  for (const items of [
    [record(1, { paidAt: null })],
    [record(1, { paidAt: 'invalid' })],
    [record(1), record(2, { paidCents: Number.MAX_SAFE_INTEGER })],
  ]) {
    await assert.rejects(loadInvoiceYear(2026, getPage(items)));
  }
});
