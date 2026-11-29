// Contract tests for the per-service finance ledger reader.
//
// Wire shape (flat Go page, no PHP envelope):
//   { data: [{ id: '<decimal string>', entry_no, invoice_no, event_type,
//              change_cents: <signed safe int>, created_at: '<RFC3339>', remark: null | string }],
//     meta: { page, page_size, total, total_pages },
//     summary: { income_cents, expense_cents, refund_cents },
//     links: { ... } }
//
// The summary is a whole-service total, so it must be read from the payload itself and
// never recomputed from (or defaulted to) the rows on the current page.

import assert from 'node:assert/strict';

import { describe, it } from 'vitest';

import {
  readServiceLedgerEntry,
  readServiceLedgerPage,
  readServiceLedgerSummary,
} from '../src/domains/finance/serviceLedger.ts';

/** ID above Number.MAX_SAFE_INTEGER (2^53 - 1); Number() would round it to ...992. */
const UNSAFE_ID = '9007199254740993';

function wire(overrides = {}) {
  return {
    id: '1',
    entry_no: 'LED-20261120-0001',
    invoice_no: 'INV-20261120-0001',
    event_type: 'consumption',
    change_cents: -12345,
    created_at: '2026-11-20T06:30:00+08:00',
    remark: null,
    ...overrides,
  };
}

const summary = (overrides = {}) => ({
  income_cents: 50000,
  expense_cents: 12345,
  refund_cents: 0,
  ...overrides,
});

// 成功响应形状（ADR-0001）：{code:0, message:"ok", data:{list,total,page,...,summary}, links}
function page(overrides = {}) {
  return {
    code: 0,
    message: 'ok',
    data: {
      list: [wire()],
      page: 1,
      page_size: 10,
      total: 1,
      total_pages: 1,
      summary: summary(),
      ...overrides,
    },
    links: { self: '/api/v1/client/finance/services/1/ledger?page=1&page_size=10', next: null, prev: null },
  };
}

describe('readServiceLedgerEntry', () => {
  it('maps snake_case onto camelCase and keeps the ID string exact', () => {
    const entry = readServiceLedgerEntry(wire({ id: UNSAFE_ID }));

    assert.deepEqual(entry, {
      id: UNSAFE_ID,
      entryNo: 'LED-20261120-0001',
      invoiceNo: 'INV-20261120-0001',
      eventType: 'consumption',
      changeCents: -12345,
      createdAt: '2026-11-20T06:30:00+08:00',
      remark: null,
    });
    assert.equal(typeof entry.id, 'string');
    assert.notEqual(entry.id, String(Number(UNSAFE_ID)));
  });

  it('keeps a null remark distinct from a present one', () => {
    assert.equal(readServiceLedgerEntry(wire({ remark: null })).remark, null);
    assert.equal(readServiceLedgerEntry(wire({ remark: '续费抵扣' })).remark, '续费抵扣');
    // 备注是自由文本：空串是合法值，缺失或非字符串才是协议错误。
    assert.equal(readServiceLedgerEntry(wire({ remark: '' })).remark, '');
    assert.throws(() => readServiceLedgerEntry(wire({ remark: 7 })));
    assert.throws(() => readServiceLedgerEntry(wire({ remark: undefined })));
  });

  it('accepts an empty invoice number but rejects a missing or non-string one', () => {
    assert.equal(readServiceLedgerEntry(wire({ invoice_no: '' })).invoiceNo, '');
    assert.throws(() => readServiceLedgerEntry(wire({ invoice_no: null })));
    assert.throws(() => readServiceLedgerEntry(wire({ invoice_no: 12 })));
    assert.throws(() => readServiceLedgerEntry(wire({ invoice_no: undefined })));
  });

  it('accepts any non-empty event type, including ones the status map does not know yet', () => {
    for (const event_type of ['consumption', 'recharge', 'sms_payg', 'brand_new_event']) {
      assert.equal(readServiceLedgerEntry(wire({ event_type })).eventType, event_type);
    }
    for (const event_type of ['', '   ', null, undefined, 3]) {
      assert.throws(() => readServiceLedgerEntry(wire({ event_type })));
    }
  });

  it('rejects numeric, zero and malformed IDs', () => {
    // eslint-disable-next-line no-loss-of-precision -- 故意用超出安全整数的数字字面量，验证「数字 ID 一律拒绝」。
    for (const id of [9007199254740993, 123, '0', '', '-1', '12a4', '007', null, undefined]) {
      assert.throws(() => readServiceLedgerEntry(wire({ id })));
    }
  });

  it('requires a non-empty entry number', () => {
    for (const entry_no of ['', '  ', null, undefined, 9]) {
      assert.throws(() => readServiceLedgerEntry(wire({ entry_no })));
    }
  });

  it('keeps both signed safe-integer extremes intact', () => {
    assert.equal(
      readServiceLedgerEntry(wire({ change_cents: Number.MAX_SAFE_INTEGER })).changeCents,
      Number.MAX_SAFE_INTEGER,
    );
    assert.equal(
      readServiceLedgerEntry(wire({ change_cents: Number.MIN_SAFE_INTEGER })).changeCents,
      Number.MIN_SAFE_INTEGER,
    );
    assert.equal(readServiceLedgerEntry(wire({ change_cents: 0 })).changeCents, 0);
  });

  it('rejects string, fractional, unsafe and missing amounts', () => {
    for (const change_cents of ['10000', 100.5, Number.MAX_SAFE_INTEGER + 1, Number.MIN_SAFE_INTEGER - 1, null]) {
      assert.throws(() => readServiceLedgerEntry(wire({ change_cents })));
    }
  });

  it('rejects timestamps that are not RFC 3339 with an offset', () => {
    for (const created_at of ['2026-11-20', '2026-11-20 06:30:00', '2026-02-30T06:30:00Z', '', null]) {
      assert.throws(() => readServiceLedgerEntry(wire({ created_at })));
    }
  });

  it('rejects the old PHP nested detail shape', () => {
    assert.throws(() => readServiceLedgerEntry({ data: wire() }));
    assert.throws(() => readServiceLedgerEntry({ meta: {}, ...wire() }));
  });
});

describe('readServiceLedgerSummary', () => {
  it('reads the whole-service nonnegative totals', () => {
    assert.deepEqual(readServiceLedgerSummary(summary()), {
      incomeCents: 50000,
      expenseCents: 12345,
      refundCents: 0,
    });
  });

  it('rejects missing, negative, fractional or unsafe totals', () => {
    assert.throws(() => readServiceLedgerSummary(null));
    assert.throws(() => readServiceLedgerSummary({}));
    assert.throws(() => readServiceLedgerSummary(summary({ income_cents: undefined })));
    assert.throws(() => readServiceLedgerSummary(summary({ income_cents: -1 })));
    assert.throws(() => readServiceLedgerSummary(summary({ expense_cents: '12345' })));
    assert.throws(() => readServiceLedgerSummary(summary({ refund_cents: 1.5 })));
    assert.throws(() => readServiceLedgerSummary(summary({ refund_cents: Number.MAX_SAFE_INTEGER + 1 })));
  });
});

describe('readServiceLedgerPage', () => {
  it('reads data, meta and summary while ignoring links', () => {
    const parsed = readServiceLedgerPage(page());

    assert.equal(parsed.items.length, 1);
    assert.equal(parsed.items[0].changeCents, -12345);
    assert.deepEqual([parsed.page, parsed.pageSize, parsed.total], [1, 10, 1]);
    assert.deepEqual(parsed.summary, { incomeCents: 50000, expenseCents: 12345, refundCents: 0 });
  });

  it('keeps the server summary even when it disagrees with the page rows', () => {
    // Page 2 of 3 shows one -100 row, but the totals cover the whole service.
    const parsed = readServiceLedgerPage(
      page({
        list: [wire({ id: '7', change_cents: -100 })],
        page: 2,
        page_size: 10,
        total: 21,
        total_pages: 3,
        summary: summary({ income_cents: 999999, expense_cents: 888888, refund_cents: 77 }),
      }),
    );

    assert.deepEqual(parsed.summary, { incomeCents: 999999, expenseCents: 888888, refundCents: 77 });
  });

  it('accepts a genuinely empty page with zero totals', () => {
    const parsed = readServiceLedgerPage(
      page({
        list: [],
        page: 1,
        page_size: 10,
        total: 0,
        total_pages: 0,
        summary: summary({ income_cents: 0, expense_cents: 0, refund_cents: 0 }),
      }),
    );

    assert.deepEqual(parsed.items, []);
    assert.equal(parsed.total, 0);
    assert.deepEqual(parsed.summary, { incomeCents: 0, expenseCents: 0, refundCents: 0 });
  });

  it('rejects inconsistent or missing pagination metadata', () => {
    assert.throws(() => readServiceLedgerPage(page({ page: 0, page_size: 10, total: 1, total_pages: 1 })));
    assert.throws(() => readServiceLedgerPage(page({ page: 1, page_size: 0, total: 1, total_pages: 1 })));
    assert.throws(() => readServiceLedgerPage(page({ page: 1, page_size: 10, total: -1, total_pages: -1 })));
    assert.throws(() => readServiceLedgerPage(page({ page: 1, page_size: 10, total: 1, total_pages: 2 })));
    // 缺 total_pages：直接构造 data（page() 默认值里仍有该字段）
    assert.throws(() =>
      readServiceLedgerPage({
        code: 0,
        message: 'ok',
        data: { list: [wire()], page: 1, page_size: 10, total: 1, summary: summary() },
      }),
    );
    assert.throws(() => readServiceLedgerPage(page({ page: 1, page_size: 10, total: 1, total_pages: '1' })));
  });

  it('rejects a payload without the summary instead of inventing zeroes', () => {
    const without = page();
    delete without.data.summary;
    assert.throws(() => readServiceLedgerPage(without));
    assert.throws(() => readServiceLedgerPage(page({ summary: null })));
  });

  it('rejects malformed containers and rows', () => {
    assert.throws(() => readServiceLedgerPage(page({ list: null })));
    assert.throws(() => readServiceLedgerPage(page({ list: {} })));
    assert.throws(() => readServiceLedgerPage(page({ list: [wire({ id: 1 })] })));
    assert.throws(() => readServiceLedgerPage(null));
    assert.throws(() => readServiceLedgerPage([]));
  });

  it('rejects the old PHP nested list shape', () => {
    assert.throws(() => readServiceLedgerPage({ data: { list: [wire()] }, summary: summary() }));
    assert.throws(() => readServiceLedgerPage({ list: [wire()], total: 1 }));
  });
});
