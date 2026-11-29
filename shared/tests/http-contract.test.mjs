import assert from 'node:assert/strict'
import { test } from 'node:test'

import { EnvelopeError, unwrapData, unwrapPage } from '../runtime/http/envelope.ts'
import {
  IdempotencyKeyError,
  createIdempotencyKey,
  resolveIdempotencyKey,
} from '../runtime/http/idempotency.ts'
import { resolveUserAction } from '../runtime/http/action.ts'

function envelope(data, extra = {}) {
  return { code: 0, message: 'ok', data, ...extra }
}

test('unwrapData returns data from a valid envelope', () => {
  assert.deepEqual(unwrapData(envelope({ id: '1' })), { id: '1' })
})

test('unwrapData passes a bare payload through during migration', () => {
  assert.deepEqual(unwrapData({ id: '1' }), { id: '1' })
})

test('unwrapData rejects non-zero code with PLT_ENVELOPE_INVALID', () => {
  assert.throws(
    () => unwrapData({ code: 1001, message: '余额不足', data: null }),
    (error) => error instanceof EnvelopeError
      && error.code === 'PLT_ENVELOPE_INVALID'
      && error.message === '余额不足',
  )
})

test('unwrapPage reads list/total and lifts top-level links', () => {
  const page = unwrapPage(envelope(
    { list: [{ id: '1' }], total: 1, page: 1, page_size: 20, total_pages: 1 },
    { links: { next: null } },
  ))
  assert.deepEqual(page.list, [{ id: '1' }])
  assert.equal(page.total, 1)
  assert.equal(page.page, 1)
  assert.equal(page.page_size, 20)
  assert.equal(page.total_pages, 1)
  assert.deepEqual(page.links, { next: null })
})

test('unwrapPage accepts a bare page payload during migration', () => {
  const page = unwrapPage({ list: [], total: 0 })
  assert.deepEqual(page.list, [])
  assert.equal(page.total, 0)
  assert.equal(page.links, undefined)
})

test('unwrapPage rejects missing list or total', () => {
  assert.throws(() => unwrapPage(envelope({ total: 0 })), EnvelopeError)
  assert.throws(() => unwrapPage(envelope({ list: [] })), EnvelopeError)
})

test('resolveIdempotencyKey accepts 16 and 128 characters', () => {
  assert.equal(resolveIdempotencyKey('a'.repeat(16)).length, 16)
  assert.equal(resolveIdempotencyKey('a'.repeat(128)).length, 128)
})

test('resolveIdempotencyKey rejects 15/129 characters and illegal characters', () => {
  assert.throws(() => resolveIdempotencyKey('a'.repeat(15)), IdempotencyKeyError)
  assert.throws(() => resolveIdempotencyKey('a'.repeat(129)), IdempotencyKeyError)
  assert.throws(() => resolveIdempotencyKey('invalid key with spaces'), IdempotencyKeyError)
  assert.throws(() => resolveIdempotencyKey(undefined), IdempotencyKeyError)
})

test('createIdempotencyKey produces a valid key without reusing it', () => {
  const first = createIdempotencyKey()
  const second = createIdempotencyKey()
  assert.equal(resolveIdempotencyKey(first), first)
  assert.equal(resolveIdempotencyKey(second), second)
  assert.notEqual(first, second)
})

test('resolveUserAction maps status codes to actions', () => {
  const cases = [
    [400, 'none'],
    [401, 'login'],
    [403, 'forbidden'],
    [404, 'none'],
    [409, 'none'],
    [422, 'none'],
    [429, 'retry'],
    [500, 'none'],
    [501, 'none'],
    [503, 'none'],
  ]
  for (const [status, action] of cases) {
    const resolution = resolveUserAction(status, undefined)
    assert.equal(resolution.action, action, `status ${status}`)
    assert.ok(resolution.message.length > 0, `status ${status} message`)
  }
})

test('401 and 403 keep distinct messages and actions', () => {
  const unauthorized = resolveUserAction(401, '登录状态已过期，请重新登录', 'IDN_UNAUTHENTICATED')
  const forbidden = resolveUserAction(403, '当前账号无权执行该操作', 'IDN_FORBIDDEN')
  assert.equal(unauthorized.action, 'login')
  assert.equal(forbidden.action, 'forbidden')
  assert.equal(unauthorized.message, '登录状态已过期，请重新登录')
  assert.equal(forbidden.message, '当前账号无权执行该操作')
})

test('unregistered status falls back without leaking English text', () => {
  const resolution = resolveUserAction(418, undefined)
  assert.equal(resolution.action, 'none')
  assert.equal(resolution.message, '操作失败，请稍后重试')
})