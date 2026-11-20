// Contract tests for the Go cash-ledger reader and the cash-activity aggregation.
//
// Wire shape (flat Go page, no PHP envelope):
//   { data: [{ id: '<decimal string>', account_type, event_type, source_type,
//              currency: 'CNY', change_cents: <signed safe int>, created_at: '<RFC3339>' }],
//     meta: { page, page_size, total, total_pages } }
//
// The aggregator must never turn a corrupt / partial / overlapping / stale page set
// into numbers: every such case rejects instead of publishing a partial total.

import { describe, test } from 'node:test';
import assert from 'node:assert/strict';

import {
  LEDGER_PAGE_SIZE,
  MAX_LEDGER_ENTRIES,
  loadCashActivity,
  readLedgerEntry,
  readLedgerPage,
} from '../src/domains/finance/ledger.ts';

/** ID above Number.MAX_SAFE_INTEGER (2^53 - 1); Number() would round it to ...992. */
const UNSAFE_ID = '9007199254740993';

const FROM = new Date(Date.UTC(2026, 10, 14, 0, 0, 0));
const TO = new Date(Date.UTC(2026, 10, 20, 23, 59, 59, 999));
const FROM_TEXT = FROM.toISOString();
const TO_TEXT = TO.toISOString();

/** Raw snake_case Go wire row. */
function wire(overrides = {}) {
  return {
    id: '1',
    account_type: 'cash',
    event_type: 'recharge',
    source_type: null,
    currency: 'CNY',
    change_cents: 10000,
    created_at: '2026-11-15T04:00:00Z',
    ...overrides,
  };
}

/** Parsed camelCase model row — what the API layer hands the aggregator. */
function row(overrides = {}) {
  return {
    id: '1',
    accountType: 'cash',
    eventType: 'recharge',
    sourceType: null,
    currency: 'CNY',
    changeCents: 10000,
    createdAt: '2026-11-15T04:00:00Z',
    ...overrides,
  };
}

/** Local civil day, computed independently of the implementation. */
function localDay(date) {
  const month = String(date.getMonth() + 1).padStart(2, '0');
  const day = String(date.getDate()).padStart(2, '0');
  return `${date.getFullYear()}-${month}-${day}`;
}

/** A paging fetcher over a fixed row list that records every call. */
function pager(rows, calls = []) {
  return async (page, pageSize, from, to) => {
    calls.push({ page, pageSize, from, to });
    return {
      page,
      pageSize,
      total: rows.length,
      items: rows.slice((page - 1) * pageSize, page * pageSize),
    };
  };
}

describe('readLedgerEntry (flat Go wire)', () => {
  test('maps snake_case onto a camelCase model and keeps the ID string exact', () => {
    const entry = readLedgerEntry(
      wire({
        id: UNSAFE_ID,
        event_type: 'consumption',
        change_cents: -12345,
        source_type: 'billing_invoice_payment',
      }),
    );

    assert.deepEqual(entry, {
      id: UNSAFE_ID,
      accountType: 'cash',
      eventType: 'consumption',
      sourceType: 'billing_invoice_payment',
      currency: 'CNY',
      changeCents: -12345,
      createdAt: '2026-11-15T04:00:00Z',
    });
    assert.equal(typeof entry.id, 'string');
    assert.notEqual(entry.id, String(Number(UNSAFE_ID)));
    assert.equal(JSON.parse(JSON.stringify(entry)).id, UNSAFE_ID);
  });

  test('ignores extra Go fields instead of rejecting the row', () => {
    const entry = readLedgerEntry(
      wire({ entry_no: 'FL20261115040000000ABCDEF', balance_after_cents: 51000, remark: '充值', source_id: '77' }),
    );

    assert.equal(entry.changeCents, 10000);
    assert.equal('entryNo' in entry, false);
  });

  test('accepts every registered event type with its legal sign', () => {
    for (const event of ['recharge', 'payment_credit', 'refund_credit', 'referral_reward', 'manual_credit']) {
      assert.equal(readLedgerEntry(wire({ event_type: event, change_cents: 1 })).eventType, event);
    }
    for (const event of ['consumption', 'refund_debit', 'manual_debit', 'sms_payg']) {
      assert.equal(readLedgerEntry(wire({ event_type: event, change_cents: -1 })).eventType, event);
    }
    for (const event of ['calibration', 'restore', 'freeze', 'unfreeze']) {
      assert.equal(readLedgerEntry(wire({ event_type: event, change_cents: 1 })).eventType, event);
      assert.equal(readLedgerEntry(wire({ event_type: event, change_cents: -1 })).eventType, event);
    }
  });

  test('keeps null source_type distinct from a blank one', () => {
    assert.equal(readLedgerEntry(wire({ source_type: null })).sourceType, null);
    assert.equal(readLedgerEntry(wire({ source_type: 'sms_package' })).sourceType, 'sms_package');
    assert.throws(() => readLedgerEntry(wire({ source_type: '' })));
    assert.throws(() => readLedgerEntry(wire({ source_type: 7 })));
    assert.throws(() => readLedgerEntry(wire({ source_type: undefined })));
  });

  test('rejects numeric, zero and malformed IDs', () => {
    for (const id of [9007199254740993, 123, '0', '', '-1', '12a4', '007', null, undefined]) {
      assert.throws(() => readLedgerEntry(wire({ id })));
    }
  });

  test('rejects a non-CNY currency', () => {
    for (const currency of ['USD', 'cny', '', null, undefined]) {
      assert.throws(() => readLedgerEntry(wire({ currency })));
    }
  });

  test('rejects unknown or missing event types', () => {
    for (const event_type of ['pending', '', null, undefined, 'Recharge']) {
      assert.throws(() => readLedgerEntry(wire({ event_type })));
    }
  });

  test('rejects an event whose sign contradicts its direction', () => {
    assert.throws(() => readLedgerEntry(wire({ event_type: 'recharge', change_cents: -1 })));
    assert.throws(() => readLedgerEntry(wire({ event_type: 'manual_credit', change_cents: -1 })));
    assert.throws(() => readLedgerEntry(wire({ event_type: 'consumption', change_cents: 1 })));
    assert.throws(() => readLedgerEntry(wire({ event_type: 'sms_payg', change_cents: 1 })));
  });

  test('accepts a zero-change evidence row without giving it a direction', () => {
    // Historic zero-amount rows are not corruption; they simply are not money moving.
    assert.equal(readLedgerEntry(wire({ event_type: 'consumption', change_cents: 0 })).changeCents, 0);
    assert.equal(readLedgerEntry(wire({ event_type: 'recharge', change_cents: 0 })).changeCents, 0);
  });

  test('rejects string, fractional, unsafe and missing amounts', () => {
    for (const change_cents of ['10000', 100.5, Number.MAX_SAFE_INTEGER + 1, null, undefined]) {
      assert.throws(() => readLedgerEntry(wire({ change_cents })));
    }
    assert.throws(() =>
      readLedgerEntry(wire({ event_type: 'calibration', change_cents: Number.MIN_SAFE_INTEGER - 1 })),
    );
  });

  test('accepts the signed safe-integer extremes for a signed boundary event', () => {
    const high = readLedgerEntry(wire({ event_type: 'calibration', change_cents: Number.MAX_SAFE_INTEGER }));
    const low = readLedgerEntry(wire({ event_type: 'calibration', change_cents: Number.MIN_SAFE_INTEGER }));

    assert.equal(high.changeCents, Number.MAX_SAFE_INTEGER);
    assert.equal(low.changeCents, Number.MIN_SAFE_INTEGER);
  });

  test('rejects non-RFC3339 or impossible creation timestamps', () => {
    for (const created_at of ['2026-11-15', '2026-11-15 04:00:00', '2026-02-30T04:00:00Z', '', null]) {
      assert.throws(() => readLedgerEntry(wire({ created_at })));
    }
  });

  test('rejects the old PHP nested detail shape', () => {
    assert.throws(() => readLedgerEntry({ data: wire() }));
    assert.throws(() => readLedgerEntry({ meta: {}, ...wire() }));
  });
});

describe('readLedgerPage (flat Go wire)', () => {
  // 成功响应形状（ADR-0001）：{code:0, message:"ok", data:{list,total,page,page_size,total_pages}, links}
  function page(overrides = {}) {
    return {
      code: 0,
      message: 'ok',
      data: {
        list: [wire({ id: '1' }), wire({ id: '2', event_type: 'consumption', change_cents: -100 })],
        page: 1,
        page_size: 20,
        total: 2,
        total_pages: 1,
        ...overrides,
      },
    };
  }

  test('reads data plus meta and ignores links', () => {
    const parsed = readLedgerPage({ ...page(), links: { self: 'x', next: null, prev: null } });

    assert.equal(parsed.items.length, 2);
    assert.equal(parsed.items[1].eventType, 'consumption');
    assert.deepEqual([parsed.page, parsed.pageSize, parsed.total], [1, 20, 2]);
  });

  test('accepts a genuinely empty page', () => {
    const parsed = readLedgerPage(page({ list: [], page: 1, page_size: 20, total: 0, total_pages: 0 }));

    assert.deepEqual(parsed.items, []);
    assert.equal(parsed.total, 0);
  });

  test('rejects inconsistent or missing pagination metadata', () => {
    assert.throws(() => readLedgerPage(page({ page: 0, page_size: 20, total: 2, total_pages: 1 })));
    assert.throws(() => readLedgerPage(page({ page: 1, page_size: 0, total: 2, total_pages: 1 })));
    assert.throws(() => readLedgerPage(page({ page: 1, page_size: 20, total: -1, total_pages: -1 })));
    assert.throws(() => readLedgerPage(page({ page: 1, page_size: 20, total: 2, total_pages: 2 })));
    // 缺 total_pages：直接构造 data（不能用 page() 的默认值，否则字段仍在）
    assert.throws(() => readLedgerPage({ code: 0, message: 'ok', data: { list: [], page: 1, page_size: 20, total: 2 } }));
    assert.throws(() => readLedgerPage(page({ page: 1, page_size: 20, total: 2, total_pages: '1' })));
    assert.throws(() => readLedgerPage({ ...page(), data: null }));
  });

  test('rejects malformed containers and rows', () => {
    assert.throws(() => readLedgerPage(page({ list: null })));
    assert.throws(() => readLedgerPage(page({ list: {} })));
    assert.throws(() => readLedgerPage(page({ list: [wire({ id: 1 })] })));
  });

  test('rejects the old PHP nested list shape', () => {
    assert.throws(() => readLedgerPage({ data: { list: [wire()] } }));
    assert.throws(() => readLedgerPage({ list: [wire()], total: 1 }));
  });
});

describe('loadCashActivity — mixed event semantics', () => {
  // Local 10:00, so both instants fall on distinct local days in any timezone.
  const day16 = new Date(2026, 10, 16, 10, 0, 0).toISOString();
  const day17 = new Date(2026, 10, 17, 10, 0, 0).toISOString();

  const mixed = [
    row({ id: '1', eventType: 'recharge', changeCents: 50000, createdAt: day16 }),
    // Third-party credit is not a cash recharge and must not inflate rechargeCents.
    row({ id: '2', eventType: 'payment_credit', sourceType: 'billing_invoice_payment', changeCents: 1000 }),
    row({ id: '3', eventType: 'refund_credit', sourceType: 'billing_payment_restore', changeCents: 3000 }),
    row({ id: '4', eventType: 'manual_credit', changeCents: 700 }),
    row({ id: '5', eventType: 'referral_reward', changeCents: 900 }),
    // Invoice paid from the cash balance: both an invoice payment and spending.
    row({
      id: '6',
      eventType: 'consumption',
      sourceType: 'billing_invoice_payment',
      changeCents: -12345,
      createdAt: day16,
    }),
    // A consumption from another source: spending, but not an invoice payment.
    row({ id: '7', eventType: 'consumption', sourceType: 'service_renewal', changeCents: -500, createdAt: day16 }),
    // SMS pay-as-you-go: spending only.
    row({ id: '8', eventType: 'sms_payg', sourceType: 'sms_package', changeCents: -200, createdAt: day17 }),
    // Refunds, adjustments and freezes are neither recharge nor spending.
    row({ id: '9', eventType: 'refund_debit', sourceType: 'billing_refund', changeCents: -100, createdAt: day17 }),
    row({ id: '10', eventType: 'manual_debit', changeCents: -400, createdAt: day17 }),
    row({ id: '11', eventType: 'calibration', changeCents: -250, createdAt: day17 }),
    row({ id: '12', eventType: 'freeze', changeCents: -1000, createdAt: day17 }),
    row({ id: '13', eventType: 'unfreeze', changeCents: 1000, createdAt: day17 }),
  ];

  test('counts only positive recharges, invoice payments and real consumption', async () => {
    const result = await loadCashActivity(FROM, TO, pager(mixed));
    const expected = {};
    expected[localDay(new Date(day16))] = 12345 + 500;
    expected[localDay(new Date(day17))] = 200;

    assert.equal(result.rechargeCents, 50000);
    assert.equal(result.invoicePaymentCents, 12345);
    assert.deepEqual(result.spendingByDay, expected);
  });

  test('a zero-change row lands in no bucket, and a negative recharge is rejected', async () => {
    const result = await loadCashActivity(
      FROM,
      TO,
      pager([
        row({ id: '1', eventType: 'recharge', changeCents: 0 }),
        row({ id: '2', eventType: 'consumption', changeCents: 0 }),
        row({ id: '3', eventType: 'sms_payg', changeCents: 0 }),
      ]),
    );

    assert.deepEqual(result, { rechargeCents: 0, invoicePaymentCents: 0, spendingByDay: {} });
    await assert.rejects(loadCashActivity(FROM, TO, pager([row({ eventType: 'recharge', changeCents: -5 })])));
  });

  test('a freeze pair leaves every total at zero', async () => {
    const result = await loadCashActivity(
      FROM,
      TO,
      pager([
        row({ id: '1', eventType: 'freeze', changeCents: -999 }),
        row({ id: '2', eventType: 'unfreeze', changeCents: 999 }),
      ]),
    );

    assert.deepEqual(result, { rechargeCents: 0, invoicePaymentCents: 0, spendingByDay: {} });
  });
});

describe('loadCashActivity — dates, IDs and bounds', () => {
  test('buckets by the browser-local civil date, never by the UTC date in the string', async () => {
    // Local midnight + 30 min: in UTC+8 the UTC string still says the previous day,
    // so a `created_at.slice(0, 10)` implementation would bucket it wrongly.
    const localEarly = new Date(2026, 10, 20, 0, 30, 0);
    const result = await loadCashActivity(
      new Date(2026, 10, 19, 0, 0, 0),
      new Date(2026, 10, 20, 23, 59, 59, 999),
      pager([row({ id: '1', eventType: 'consumption', changeCents: -100, createdAt: localEarly.toISOString() })]),
    );

    assert.deepEqual(Object.keys(result.spendingByDay), ['2026-11-20']);
    assert.equal(result.spendingByDay['2026-11-20'], 100);
  });

  test('buckets a late-UTC instant by the local day it actually falls on', async () => {
    const lateUtc = new Date('2026-11-16T23:30:00Z');
    const result = await loadCashActivity(
      FROM,
      TO,
      pager([row({ id: '1', eventType: 'sms_payg', changeCents: -7, createdAt: lateUtc.toISOString() })]),
    );

    assert.deepEqual(result.spendingByDay, { [localDay(lateUtc)]: 7 });
  });

  test('keeps IDs above JS precision distinct and exact while de-duplicating', async () => {
    const result = await loadCashActivity(
      FROM,
      TO,
      pager([
        row({ id: UNSAFE_ID, changeCents: 10 }),
        row({ id: '9007199254740992', changeCents: 20 }),
      ]),
    );

    assert.equal(result.rechargeCents, 30);
    await assert.rejects(
      loadCashActivity(
        FROM,
        TO,
        pager([
          row({ id: UNSAFE_ID, changeCents: 10 }),
          row({ id: UNSAFE_ID, changeCents: 20 }),
        ]),
      ),
    );
  });

  test('passes RFC3339 from/to bounds and a 100-row page size to every fetch', async () => {
    const calls = [];
    await loadCashActivity(FROM, TO, pager([row()], calls));

    assert.deepEqual(calls, [{ page: 1, pageSize: LEDGER_PAGE_SIZE, from: FROM_TEXT, to: TO_TEXT }]);
    assert.equal(calls[0].pageSize, 100);
  });

  test('rejects invalid or reversed bounds before any fetch', async () => {
    const calls = [];
    const fetchPage = pager([row()], calls);

    await assert.rejects(loadCashActivity(TO, FROM, fetchPage));
    await assert.rejects(loadCashActivity(new Date('nope'), TO, fetchPage));
    await assert.rejects(loadCashActivity(FROM, '2026-11-20', fetchPage));
    assert.deepEqual(calls, []);
  });

  test('rejects rows outside the requested window instead of silently dropping them', async () => {
    await assert.rejects(loadCashActivity(FROM, TO, pager([row({ createdAt: '2026-11-21T00:00:00Z' })])));
    await assert.rejects(loadCashActivity(FROM, TO, pager([row({ createdAt: '2026-11-13T23:59:59Z' })])));
  });

  test('rejects non-cash rows leaking into a cash-only read', async () => {
    await assert.rejects(loadCashActivity(FROM, TO, pager([row({ accountType: 'referral' })])));
  });

  test('rejects a snake_case row that bypassed the wire reader', async () => {
    await assert.rejects(loadCashActivity(FROM, TO, pager([{ ...wire(), changeCents: 1 }])));
  });

  test('rejects totals that leave the safe-integer range', async () => {
    const oversize = [
      row({ id: '1', eventType: 'recharge', changeCents: Number.MAX_SAFE_INTEGER }),
      row({ id: '2', eventType: 'recharge', changeCents: 1 }),
    ];
    await assert.rejects(loadCashActivity(FROM, TO, pager(oversize)));

    const undersize = [
      row({ id: '1', eventType: 'consumption', changeCents: Number.MIN_SAFE_INTEGER }),
      row({ id: '2', eventType: 'sms_payg', changeCents: -1 }),
    ];
    await assert.rejects(loadCashActivity(FROM, TO, pager(undersize)));
  });

  test('a genuinely empty collection really is zero', async () => {
    const result = await loadCashActivity(FROM, TO, pager([]));

    assert.deepEqual(result, { rechargeCents: 0, invoicePaymentCents: 0, spendingByDay: {} });
  });
});

describe('loadCashActivity — paging and refusal to publish partial data', () => {
  const rows = Array.from({ length: 150 }, (_, i) => row({ id: String(i + 1), changeCents: 100 }));

  test('walks every page for a multi-page result', async () => {
    const calls = [];
    const result = await loadCashActivity(FROM, TO, pager(rows, calls));

    assert.deepEqual(
      calls.map((call) => [call.page, call.pageSize]),
      [
        [1, 100],
        [2, 100],
      ],
    );
    assert.equal(result.rechargeCents, 15000);
  });

  test('requests a second page only when the first one is full', async () => {
    const calls = [];
    await loadCashActivity(FROM, TO, pager(rows.slice(0, 100), calls));

    assert.deepEqual(
      calls.map((call) => call.page),
      [1],
    );
  });

  test('rejects a truncated page', async () => {
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page) => ({ page, pageSize: 100, total: 3, items: [row({ id: '1' })] })),
    );
  });

  test('rejects an over-long page', async () => {
    const items = [row({ id: '1' }), row({ id: '2' })];
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page) => ({ page, pageSize: 100, total: 1, items })),
    );
  });

  test('rejects overlapping pages that repeat an ID', async () => {
    const fetchPage = pager(rows);
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page, size, from, to) => {
        const batch = await fetchPage(page, size, from, to);
        // Page 2 keeps its expected 50 rows but one of them (id 100) was already on page 1.
        return page === 2 ? { ...batch, items: [rows[99], ...batch.items.slice(1)] } : batch;
      }),
    );
  });

  test('rejects a total that changes between pages', async () => {
    const fetchPage = pager(rows);
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page, size, from, to) => {
        const batch = await fetchPage(page, size, from, to);
        return page === 2 ? { ...batch, total: 151, items: [...batch.items, row({ id: '999' })] } : batch;
      }),
    );
  });

  test('rejects a page number that does not match the request', async () => {
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page) => ({ page: page + 1, pageSize: 100, total: 0, items: [] })),
    );
  });

  test('rejects a page that answers with a different page size', async () => {
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page) => ({ page, pageSize: 20, total: 0, items: [] })),
    );
  });

  test('rejects more than 2000 rows without pretending to have them all', async () => {
    let reads = 0;
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page) => {
        reads += 1;
        return { page, pageSize: 100, total: MAX_LEDGER_ENTRIES + 1, items: rows.slice(0, 100) };
      }),
    );
    assert.equal(reads, 1);
  });

  test('rejects a sequence whose reported total never arrives', async () => {
    let reads = 0;
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page) => {
        reads += 1;
        const offset = (page - 1) * 100;
        const items = Array.from({ length: 100 }, (_, i) => row({ id: String(offset + i + 1) }));
        return { page, pageSize: 100, total: 150, items };
      }),
    );
    assert.ok(reads <= 20);
  });

  test('propagates a failed page instead of returning the pages read so far', async () => {
    const fetchPage = pager(rows);
    await assert.rejects(
      loadCashActivity(FROM, TO, async (page, size, from, to) => {
        if (page === 2) throw new Error('network down');
        return fetchPage(page, size, from, to);
      }),
    );
  });

  test('a stale request publishes nothing and stops fetching', async () => {
    let reads = 0;
    let current = true;
    const fetchPage = async (page, size, from, to) => {
      reads += 1;
      current = false;
      return pager(rows)(page, size, from, to);
    };

    await assert.rejects(loadCashActivity(FROM, TO, fetchPage, () => current));
    assert.equal(reads, 1);
  });

  test('a request that goes stale after the first page does not fetch the second', async () => {
    let reads = 0;
    let current = true;
    const fetchPage = pager(rows);

    await assert.rejects(
      loadCashActivity(
        FROM,
        TO,
        async (page, size, from, to) => {
          reads += 1;
          if (page === 1) current = false;
          return fetchPage(page, size, from, to);
        },
        () => current,
      ),
    );
    assert.equal(reads, 1);
  });

  test('an already-stale request never fetches a page', async () => {
    let reads = 0;
    const fetchPage = async (page, size, from, to) => {
      reads += 1;
      return pager(rows)(page, size, from, to);
    };

    await assert.rejects(loadCashActivity(FROM, TO, fetchPage, () => false));
    assert.equal(reads, 0);
  });
});
