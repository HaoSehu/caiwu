import assert from 'node:assert/strict';
import { test } from 'node:test';
import { createHttpClient } from '../runtime/http/client.ts';

function fixture(reply) {
  const calls = [];
  const unauthorized = [];
  const client = createHttpClient({
    baseURL: '/api/v1', showError() {}, resolveToken: () => 'member_token',
    onUnauthorized: (_, token) => unauthorized.push(token),
  });
  client.defaults.adapter = async (config) => {
    calls.push(config);
    const [status, data] = reply;
    const response = { status, data, config, headers: {}, statusText: String(status) };
    if (status >= 400) throw Object.assign(new Error('HTTP error'), { response, config });
    return response;
  };
  return { client, calls, unauthorized };
}

test('successful Go documents retain the full body, including page metadata', async () => {
  for (const body of [{ access_token: 'test' }, { data: [{ id: '9007199254740993' }], meta: { total: 1 }, links: {} }]) {
    const { client } = fixture([200, body]);
    assert.deepEqual((await client.get('/client/finance/ledger')).data, body);
  }
  const { client } = fixture([204, '']);
  assert.equal((await client.post('/client/auth/logout')).status, 204);
});

test('payment Problem Details retains machine code and does not retry the write', async () => {
  const { client, calls } = fixture([409, { code: 'FIN_INSUFFICIENT_BALANCE', detail: '余额不足', status: 409 }]);
  await assert.rejects(client.post('/client/billing/invoices/2/pay/balance'),
    (error) => error.code === 'FIN_INSUFFICIENT_BALANCE' && error.message === '余额不足');
  assert.equal(calls.length, 1);
});

test('unsupported v2 operations cannot reach an adapter or send a token', async () => {
  const { client, calls } = fixture([200, {}]);
  await assert.rejects(client.post('/v2/client/recharge'), /未接入/);
  assert.equal(calls.length, 0);
});
