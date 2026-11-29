// Contract tests for the finance balance helpers.
//
// The balance endpoint returns a flat CNY payload of integer cents:
//   { currency: 'CNY', available_cents: <integer cents> }
// Legacy nested payloads, numeric strings, fractional / unsafe numbers and
// non-CNY currencies must be rejected rather than silently coerced.

import assert from 'node:assert/strict';

import { describe, it } from 'vitest';

import { formatBalanceText, readAvailableCents } from '../src/domains/finance/balance.ts';

// U+00A5 YEN SIGN
const YEN = '¥';

const payload = (availableCents, currency = 'CNY') => ({
  currency,
  available_cents: availableCents,
});

describe('readAvailableCents', () => {
  for (const cents of [0, -1, 12345, Number.MAX_SAFE_INTEGER]) {
    it(`preserves CNY integer cents: ${cents}`, () => {
      assert.equal(readAvailableCents(payload(cents)), cents);
    });
  }

  const rejected = [
    ['null', null],
    ['undefined', undefined],
    ['empty object', {}],
    ['missing available_cents', { currency: 'CNY' }],
    ['missing currency', { available_cents: 100 }],
    ['legacy nested payload', { data: { currency: 'CNY', available_cents: 100 } }],
    ['numeric string cents', payload('12345')],
    ['fractional cents', payload(12.5)],
    ['non-safe number cents', payload(Number.MAX_SAFE_INTEGER + 1)],
    ['USD currency', payload(100, 'USD')],
  ];

  for (const [label, value] of rejected) {
    it(`throws for ${label}`, () => {
      assert.throws(() => readAvailableCents(value));
    });
  }
});

describe('formatBalanceText', () => {
  it('renders null as --', () => {
    assert.equal(formatBalanceText(null), '--');
  });

  it('renders non-safe numbers as --', () => {
    assert.equal(formatBalanceText(Number.MAX_SAFE_INTEGER + 1), '--');
  });

  it('renders fractional cents as --', () => {
    assert.equal(formatBalanceText(1.5), '--');
  });

  it('renders 0 as ¥0.00', () => {
    assert.equal(formatBalanceText(0), `${YEN}0.00`);
  });

  it('renders -1 as ¥-0.01', () => {
    assert.equal(formatBalanceText(-1), `${YEN}-0.01`);
  });

  it('renders 12345 as ¥123.45', () => {
    assert.equal(formatBalanceText(12345), `${YEN}123.45`);
  });

  it('renders MAX_SAFE_INTEGER as ¥90071992547409.91', () => {
    assert.equal(formatBalanceText(Number.MAX_SAFE_INTEGER), `${YEN}90071992547409.91`);
  });
});
