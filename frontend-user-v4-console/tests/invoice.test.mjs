import assert from 'node:assert/strict';

import { describe, it } from 'vitest';

import { amountDueCents, readInvoice, readInvoicePage } from '../src/domains/finance/invoice.ts';

/**
 * ID above Number.MAX_SAFE_INTEGER (2^53 - 1). Any `Number(id)` /
 * `parseInt(id)` in the pipeline silently rounds it to ...992.
 */
const UNSAFE_ID = '9007199254740993';

/** Flat Go wire payload: snake_case fields, no PHP `data` envelope. */
function wire(overrides = {}) {
  return {
    id: UNSAFE_ID,
    invoice_no: 'INV-20261120-0001',
    order_id: null,
    status: 'unpaid',
    currency: 'CNY',
    amount_cents: 20001,
    payable_cents: 10001,
    paid_cents: 10000,
    refund_cents: 0,
    type: 'normal',
    created_at: '2026-11-20T06:30:00Z',
    due_at: null,
    paid_at: null,
    ...overrides,
  };
}

/** Raw Go list payload: top-level data array plus meta and links. */
function page({ data, meta } = {}) {
  return {
    data:
      data === undefined
        ? [
            wire({ id: '1', invoice_no: 'INV-1' }),
            wire({
              id: '2',
              invoice_no: 'INV-2',
              status: 'paid',
              paid_cents: 10001,
              paid_at: '2026-11-20T07:00:00Z',
            }),
          ]
        : data,
    meta: {
      page: 1,
      page_size: 20,
      total: 2,
      total_pages: 1,
      ...meta,
    },
    links: {
      self: '/api/v1/client/billing/invoices?page=1&page_size=20',
      prev: null,
      next: null,
    },
  };
}

describe('readInvoice (flat Go wire)', () => {
  it('preserves an unsafe large decimal ID exactly as a string', () => {
    const invoice = readInvoice(wire());

    assert.equal(typeof invoice.id, 'string');
    assert.equal(invoice.id, UNSAFE_ID);
    assert.equal(invoice.id, '9007199254740993');
    assert.equal(invoice.id.length, UNSAFE_ID.length);
    // The float-coerced value differs by one; make sure it never leaks through.
    assert.notEqual(invoice.id, String(Number(UNSAFE_ID)));
  });

  it('keeps the ID exact across a JSON round trip', () => {
    const parsed = JSON.parse(JSON.stringify(readInvoice(wire())));

    assert.equal(parsed.id, UNSAFE_ID);
  });

  it('reads a valid partially paid unpaid invoice', () => {
    const invoice = readInvoice(wire());

    assert.equal(invoice.invoiceNo, 'INV-20261120-0001');
    assert.equal(invoice.orderId, null);
    assert.equal(invoice.status, 'unpaid');
    assert.equal(invoice.currency, 'CNY');
    assert.equal(invoice.amountCents, 20001);
    assert.equal(invoice.payableCents, 10001);
    assert.equal(invoice.paidCents, 10000);
    assert.equal(invoice.refundCents, 0);
    assert.equal(invoice.dueAt, null);
    assert.equal(invoice.paidAt, null);
  });

  it('accepts a zero-amount invoice', () => {
    const invoice = readInvoice(wire({ amount_cents: 0, payable_cents: 0, paid_cents: 0 }));

    assert.equal(invoice.payableCents, 0);
    assert.equal(amountDueCents(invoice), 0);
  });

  it('rejects a numeric ID (precision would be lost)', () => {
    // eslint-disable-next-line no-loss-of-precision -- 故意用超出安全整数的数字字面量，验证「数字 ID 一律拒绝」。
    assert.throws(() => readInvoice(wire({ id: 9007199254740993 })));
    assert.throws(() => readInvoice(wire({ id: 123 })));
  });

  it('rejects zero and malformed IDs', () => {
    assert.throws(() => readInvoice(wire({ id: '0' })));
    assert.throws(() => readInvoice(wire({ id: '' })));
    assert.throws(() => readInvoice(wire({ id: '-1' })));
    assert.throws(() => readInvoice(wire({ id: '12a4' })));
    assert.throws(() => readInvoice(wire({ id: '007' })));
    assert.throws(() => readInvoice(wire({ id: null })));
  });

  it('rejects numeric and malformed order IDs', () => {
    assert.throws(() => readInvoice(wire({ order_id: 123 })));
    assert.throws(() => readInvoice(wire({ order_id: '0' })));
    assert.throws(() => readInvoice(wire({ order_id: '' })));
    assert.equal(readInvoice(wire({ order_id: '77' })).orderId, '77');
  });

  it('rejects unsafe numeric amounts', () => {
    assert.throws(() => readInvoice(wire({ amount_cents: Number.MAX_SAFE_INTEGER + 1 })));
    assert.throws(() => readInvoice(wire({ payable_cents: 9007199254740992 })));
  });

  it('rejects negative amounts', () => {
    assert.throws(() => readInvoice(wire({ amount_cents: -1 })));
    assert.throws(() => readInvoice(wire({ payable_cents: -1 })));
    assert.throws(() => readInvoice(wire({ paid_cents: -1 })));
    assert.throws(() => readInvoice(wire({ refund_cents: -1 })));
  });

  it('rejects fractional amounts', () => {
    assert.throws(() => readInvoice(wire({ payable_cents: 100.5 })));
    assert.throws(() => readInvoice(wire({ paid_cents: 0.01 })));
    assert.throws(() => readInvoice(wire({ refund_cents: 1.5 })));
  });

  it('rejects string amounts', () => {
    assert.throws(() => readInvoice(wire({ amount_cents: '20001' })));
    assert.throws(() => readInvoice(wire({ payable_cents: '10001' })));
    assert.throws(() => readInvoice(wire({ paid_cents: '10000' })));
  });

  it('rejects a non-CNY currency', () => {
    assert.throws(() => readInvoice(wire({ currency: 'USD' })));
    assert.throws(() => readInvoice(wire({ currency: 'cny' })));
    assert.throws(() => readInvoice(wire({ currency: '' })));
  });

  it('rejects an unknown status', () => {
    assert.throws(() => readInvoice(wire({ status: 'pending' })));
    assert.throws(() => readInvoice(wire({ status: '' })));
  });

  it('rejects paid greater than payable on an unpaid invoice', () => {
    assert.throws(() => readInvoice(wire({ payable_cents: 10000, paid_cents: 10001 })));
  });

  it('rejects paid greater than payable on any status', () => {
    for (const status of ['paid', 'cancelled', 'refunded']) {
      assert.throws(() => readInvoice(wire({ status, payable_cents: 10000, paid_cents: 10001 })));
    }
  });

  it('rejects the old PHP nested detail shape', () => {
    assert.throws(() => readInvoice({ data: wire() }));
    assert.throws(() => readInvoice({ data: { invoice: wire() } }));
    assert.throws(() => readInvoice({ invoice: wire() }));
    assert.throws(() => readInvoice({ meta: { page: 1 }, data: wire() }));
  });
});

describe('amountDueCents', () => {
  it('a valid partially paid unpaid invoice owes exactly 1 cent', () => {
    const invoice = readInvoice(wire({ payable_cents: 10001, paid_cents: 10000 }));

    assert.equal(invoice.status, 'unpaid');
    assert.equal(amountDueCents(invoice), 1);
  });

  it('owes the full payable amount when nothing is paid', () => {
    const invoice = readInvoice(wire({ payable_cents: 5000, paid_cents: 0 }));

    assert.equal(amountDueCents(invoice), 5000);
  });

  it('a fully paid invoice still unpaid status owes nothing', () => {
    const invoice = readInvoice(wire({ payable_cents: 5000, paid_cents: 5000 }));

    assert.equal(invoice.status, 'unpaid');
    assert.equal(amountDueCents(invoice), 0);
  });

  for (const status of ['paid', 'cancelled', 'refunded']) {
    it(`${status} invoices have no outstanding payment`, () => {
      const invoice = readInvoice(
        wire({
          status,
          payable_cents: 10001,
          paid_cents: 10001,
          refund_cents: status === 'refunded' ? 10001 : 0,
          paid_at: status === 'paid' ? '2026-11-20T07:00:00Z' : null,
        }),
      );

      assert.equal(amountDueCents(invoice), 0);
    });
  }

  it('a zero payable invoice owes nothing', () => {
    const invoice = readInvoice(wire({ amount_cents: 0, payable_cents: 0, paid_cents: 0 }));

    assert.equal(amountDueCents(invoice), 0);
  });
});

describe('readInvoicePage (flat Go wire)', () => {
  it('reads a valid Go page with data/meta/links', () => {
    const result = readInvoicePage(page());

    assert.equal(result.items.length, 2);
    assert.equal(result.items[0].id, '1');
    assert.equal(result.items[1].id, '2');
    assert.equal(result.items[1].status, 'paid');
    assert.equal(result.page, 1);
    assert.equal(result.pageSize, 20);
    assert.equal(result.total, 2);
  });

  it('preserves unsafe IDs inside page items', () => {
    const result = readInvoicePage(page({ data: [wire({ id: UNSAFE_ID })] }));

    assert.equal(typeof result.items[0].id, 'string');
    assert.equal(result.items[0].id, UNSAFE_ID);
  });

  it('accepts an empty page', () => {
    const result = readInvoicePage(page({ data: [], meta: { total: 0, total_pages: 0 } }));

    assert.deepEqual(result.items, []);
    assert.equal(result.pageSize, 20);
    assert.equal(result.total, 0);
  });

  it('ignores links contents', () => {
    const result = readInvoicePage({ ...page(), links: { first: null, prev: null, next: 'x', last: null } });

    assert.equal(result.items.length, 2);
  });

  it('rejects an invalid page number', () => {
    assert.throws(() => readInvoicePage(page({ meta: { page: 0 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page: -1 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page: 1.5 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page: '1' } })));
  });

  it('rejects an invalid page size', () => {
    assert.throws(() => readInvoicePage(page({ meta: { page_size: 0 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page_size: -20 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page_size: 0.5 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page_size: '20' } })));
  });

  it('rejects malformed pagination containers', () => {
    assert.throws(() => readInvoicePage(page({ data: null })));
    assert.throws(() => readInvoicePage(page({ data: {} })));
    assert.throws(() => readInvoicePage(page({ data: 'nope' })));
    assert.throws(() => readInvoicePage({ ...page(), meta: null }));
    assert.throws(() => readInvoicePage({ ...page(), meta: [] }));
    assert.throws(() => readInvoicePage(page({ meta: { total: -1 } })));
    assert.throws(() => readInvoicePage(page({ meta: { total: '2' } })));
    assert.throws(() => readInvoicePage(page({ meta: { total_pages: 0 } })));
    assert.throws(() => readInvoicePage(page({ meta: { page_size: undefined } })));
    assert.throws(() => readInvoicePage(page({ meta: { page: undefined } })));
    assert.throws(() => readInvoicePage(page({ meta: { total: undefined } })));
  });

  it('rejects a malformed item inside a page', () => {
    assert.throws(() => readInvoicePage(page({ data: [wire({ id: 123 })] })));
    assert.throws(() => readInvoicePage(page({ data: [wire({ currency: 'USD' })] })));
  });

  it('rejects the old PHP nested list shape', () => {
    assert.throws(() => readInvoicePage({ data: { list: [wire()] } }));
    assert.throws(() => readInvoicePage({ data: { items: [wire()], total: 1 } }));
    assert.throws(() => readInvoicePage({ list: [wire()] }));
    assert.throws(() => readInvoicePage({ data: [wire()], meta: { page: 1, page_size: 20 } }));
  });
});
