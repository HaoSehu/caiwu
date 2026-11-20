// Contract tests for the finance balance helpers.
//
// The balance endpoint returns a flat CNY payload of integer cents:
//   { currency: 'CNY', available_cents: <integer cents> }
// Legacy nested payloads, numeric strings, fractional / unsafe numbers and
// non-CNY currencies must be rejected rather than silently coerced.

import { describe, test } from 'node:test';
import assert from 'node:assert/strict';

import {
  readAvailableCents,
  formatBalanceText,
} from '../src/domains/finance/balance.ts';

// U+00A5 YEN SIGN
const YEN = '¥';

const payload = (availableCents, currency = 'CNY') => ({
  currency,
  available_cents: availableCents,
});

describe('readAvailableCents', () => {
  for (const cents of [0, -1, 12345, Number.MAX_SAFE_INTEGER]) {
    test(`preserves CNY integer cents: ${cents}`, () => {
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
    test(`throws for ${label}`, () => {
      assert.throws(() => readAvailableCents(value));
    });
  }
});

describe('formatBalanceText', () => {
  test('renders null as --', () => {
    assert.equal(formatBalanceText(null), '--');
  });

  test('renders non-safe numbers as --', () => {
    assert.equal(formatBalanceText(Number.MAX_SAFE_INTEGER + 1), '--');
  });

  test('renders fractional cents as --', () => {
    assert.equal(formatBalanceText(1.5), '--');
  });

  test('renders 0 as ¥0.00', () => {
    assert.equal(formatBalanceText(0), `${YEN}0.00`);
  });

  test('renders -1 as ¥-0.01', () => {
    assert.equal(formatBalanceText(-1), `${YEN}-0.01`);
  });

  test('renders 12345 as ¥123.45', () => {
    assert.equal(formatBalanceText(12345), `${YEN}123.45`);
  });

  test('renders MAX_SAFE_INTEGER as ¥90071992547409.91', () => {
    assert.equal(
      formatBalanceText(Number.MAX_SAFE_INTEGER),
      `${YEN}90071992547409.91`,
    );
  });
});
