import assert from 'node:assert/strict'
import { test } from 'node:test'

import { createHttpClient } from '../runtime/http/client.ts'
import { toUserMessage } from '../runtime/http/userMessage.ts'

// Go API 契约：所有路径都相对 /api/v1，业务路径形如 /client/auth/login
const BASE_URL = '/api/v1'

function createAdapter(responder) {
  return (config) => new Promise((resolve, reject) => {
    const result = responder(config)
    if (result.reject) {
      const status = result.response?.status
      const error = Object.assign(
        new Error(`Request failed with status code ${status}`),
        { config, response: result.response, isAxiosError: true },
      )
      error.response.config = config
      reject(error)
      return
    }
    result.response.config = config
    resolve(result.response)
  })
}

function goResponse(data, status = 200, headers = {}) {
  return {
    data,
    status,
    statusText: String(status),
    headers,
    config: {},
    request: {},
  }
}

/** 失败响应是 RFC 7807 Problem Details：code/detail/status，422 另带 errors 列表 */
function problemResponse(problem, status = 400, headers = {}) {
  return goResponse({ ...problem, status }, status, headers)
}

/**
 * axios 把 config.headers 归一化成 AxiosHeaders（键保留调用方原始大小写，
 * 查找时大小写不敏感）。这里按大小写不敏感收集同名头的全部取值：
 * 一旦出现「调用方值 + 随机值」两个同名头，也会被发现，不能被首个命中掩盖。
 */
function headerValues(config, name) {
  const headers = config?.headers
  if (!headers || typeof headers !== 'object') {
    return []
  }

  const wanted = name.toLowerCase()
  const values = []
  const push = (value) => {
    if (value === undefined || value === null) {
      return
    }
    const text = String(value)
    if (!values.includes(text)) {
      values.push(text)
    }
  }

  for (const [key, value] of Object.entries(headers)) {
    if (String(key).toLowerCase() === wanted) {
      push(value)
    }
  }
  if (typeof headers.get === 'function') {
    push(headers.get(name))
  }

  return values
}

function createTestClient(responder, options = {}) {
  const errors = []
  const unauthorized = []
  const client = createHttpClient({
    baseURL: BASE_URL,
    showError: (message) => errors.push(message),
    onUnauthorized: (message, requestToken) => unauthorized.push([message, requestToken]),
    ...options,
  })
  client.defaults.adapter = createAdapter(responder)
  return { client, errors, unauthorized }
}

test('toUserMessage only trusts Chinese server messages', () => {
  assert.equal(toUserMessage('登录已过期'), '登录已过期')
  assert.equal(toUserMessage('Server Error'), '操作失败，请稍后重试')
  assert.equal(toUserMessage(undefined, '自定义回退'), '自定义回退')
})

test('successful Go responses resolve with the full AxiosResponse', async () => {
  const replies = [
    ['post', '/client/auth/login', { access_token: 'issued-token', user: { id: '9007199254740993' } }, 200],
    ['get', '/client/auth/me', { id: '42', nickname: '会员' }, 200],
    ['get', '/client/finance/balance', { balance: '12.34', currency: 'CNY' }, 200],
    // 分页元数据必须原样保留，不能被当成信封解包丢掉
    ['get', '/client/finance/ledger', { data: [{ id: '9007199254740993' }], meta: { total: 1 }, links: {} }, 200],
    ['post', '/client/auth/logout', '', 204],
  ]
  const byPath = new Map(replies.map(([, path, body, status]) => [path, { body, status }]))
  const seen = []
  const { client, errors } = createTestClient((config) => {
    seen.push(String(config.url))
    const reply = byPath.get(String(config.url))
    return { response: goResponse(reply.body, reply.status) }
  })

  for (const [method, path, body, status] of replies) {
    const response = await client.request({ method, url: path, data: method === 'post' ? {} : undefined })
    // 成功不再解包信封：调用方拿到的就是完整 AxiosResponse，body 原样保留
    assert.equal(response.status, status)
    assert.deepEqual(response.data, body)
    assert.equal(typeof response.headers, 'object')
    assert.equal(response.config.url, path)
    assert.equal(response.request !== undefined, true)
  }

  assert.deepEqual(seen, replies.map(([, path]) => path))
  assert.deepEqual(errors, [])
})

test('failed Problem Details keep machine code, detail and handled flag', async () => {
  const { client, errors } = createTestClient(() => ({
    reject: true,
    response: problemResponse(
      { code: 'FIN_INSUFFICIENT_BALANCE', title: '余额不足', detail: '账户余额不足以支付该账单' },
      409,
    ),
  }))

  await assert.rejects(client.post('/client/billing/invoices/2/pay/balance'), (err) => {
    assert.equal(err.message, '账户余额不足以支付该账单')
    // 机器码必须透传，否则调用方无法按 code 分支
    assert.equal(err.code, 'FIN_INSUFFICIENT_BALANCE')
    assert.equal(err.__handled, true)
    assert.equal(err.response?.status, 409)
    assert.equal(err.config.url, '/client/billing/invoices/2/pay/balance')
    return true
  })
  assert.deepEqual(errors, ['账户余额不足以支付该账单'])
})

test('silentError keeps the error for the caller without showing a message', async () => {
  const { client, errors } = createTestClient(() => ({
    reject: true,
    response: problemResponse({ code: 'AUTH_INVALID_CREDENTIALS', detail: '账号或密码错误' }, 400),
  }))

  await assert.rejects(client.post('/client/auth/login', {}, { silentError: true }), (err) => {
    assert.equal(err.__handled, false)
    assert.equal(err.message, '账号或密码错误')
    assert.equal(err.code, 'AUTH_INVALID_CREDENTIALS')
    return true
  })
  assert.deepEqual(errors, [])
})

test('422 Problem Details group field errors per field', async () => {
  const { client, errors } = createTestClient(() => ({
    reject: true,
    response: problemResponse(
      {
        code: 'VALIDATION_FAILED',
        title: '参数校验失败',
        detail: '请求参数不合法',
        errors: [
          { field: 'email', message: '邮箱不能为空' },
          { field: 'email', message: '邮箱格式不正确' },
          { field: 'password', message: '密码至少 8 位' },
        ],
      },
      422,
    ),
  }))

  await assert.rejects(client.post('/client/auth/login', {}), (err) => {
    assert.equal(err.message, '请求参数不合法')
    assert.equal(err.code, 'VALIDATION_FAILED')
    assert.equal(err.__handled, true)
    // 同一字段的多条错误必须聚合成列表，表单才能定位到具体输入项
    assert.deepEqual({ ...err.validationErrors }, {
      email: ['邮箱不能为空', '邮箱格式不正确'],
      password: ['密码至少 8 位'],
    })
    return true
  })
  assert.deepEqual(errors, ['请求参数不合法'])
})

test('401 with a bearer token triggers unauthorized and rethrows the axios error', async () => {
  const { client, errors, unauthorized } = createTestClient(() => ({
    reject: true,
    response: problemResponse({ code: 'AUTH_TOKEN_EXPIRED', detail: '登录状态已过期，请重新登录' }, 401),
  }), { resolveToken: () => 'token-abc' })

  await assert.rejects(client.get('/client/auth/me'), (err) => {
    // 401 原样抛出 axios 错误：中文文案写回 message，code 透传
    assert.equal(err.message, '登录状态已过期，请重新登录')
    assert.equal(err.code, 'AUTH_TOKEN_EXPIRED')
    assert.equal(err.response?.status, 401)
    // 拦截器没有代调用方提示，调用方要能看出「没弹过」
    assert.equal(err.__handled, undefined)
    return true
  })
  assert.deepEqual(unauthorized, [['登录状态已过期，请重新登录', 'token-abc']])
  assert.deepEqual(errors, [])
})

test('anonymous login 401 must not trigger unauthorized', async () => {
  const seen = []
  const { client, errors, unauthorized } = createTestClient((config) => {
    seen.push(config)
    return {
      reject: true,
      response: problemResponse({ code: 'AUTH_INVALID_CREDENTIALS', detail: '账号或密码错误' }, 401),
    }
  }, { resolveToken: () => null })

  await assert.rejects(client.post('/client/auth/login', { account: 'member', password: 'secret' }), (err) => {
    assert.equal(err.message, '账号或密码错误')
    assert.equal(err.response?.status, 401)
    assert.equal(err.__handled, undefined)
    return true
  })
  // 登录接口本身返回 401 时不能清 token / 跳登录，否则用户无法重新登录
  assert.deepEqual(unauthorized, [])
  assert.deepEqual(errors, [])
  assert.deepEqual(headerValues(seen[0], 'Authorization'), [])
})

test('401 carries the request token so stale failures can be ignored', async () => {
  let currentToken = 'token-old'
  const events = []
  const client = createHttpClient({
    baseURL: BASE_URL,
    showError: () => {},
    resolveToken: () => currentToken,
    onUnauthorized: (message, requestToken) => {
      // 失效是否已过时：与当前凭证比较后再决定是否清会话
      events.push({ message, requestToken, stale: requestToken !== currentToken })
      if (requestToken === currentToken) {
        currentToken = null
      }
    },
  })

  let calls = 0
  client.defaults.adapter = async (config) => {
    calls += 1
    if (calls === 1) {
      // 请求在飞行中完成重新登录：旧凭证的 401 到达时已是过时失效
      currentToken = 'token-new'
    }
    const response = problemResponse({ code: 'AUTH_TOKEN_EXPIRED', detail: '登录状态已过期，请重新登录' }, 401)
    response.config = config
    throw Object.assign(new Error('Request failed with status code 401'), {
      config,
      response,
      isAxiosError: true,
    })
  }

  await assert.rejects(client.get('/client/auth/me'), (err) => err.message === '登录状态已过期，请重新登录')
  await assert.rejects(client.get('/client/finance/balance'), (err) => err.message === '登录状态已过期，请重新登录')

  assert.deepEqual(events, [
    { message: '登录状态已过期，请重新登录', requestToken: 'token-old', stale: true },
    { message: '登录状态已过期，请重新登录', requestToken: 'token-new', stale: false },
  ])
})

test('write requests keep a caller supplied X-Request-Id', async () => {
  const seen = []
  const { client } = createTestClient((config) => {
    seen.push(config)
    return { response: goResponse({ ok: true }) }
  }, {
    resolveToken: () => 'token-123',
  })

  await client.post(
    '/client/billing/invoices/2/refund',
    { reason: '重复扣款' },
    { headers: { 'X-Request-Id': 'refund-idem-1' } },
  )
  await client.post('/client/billing/invoices/3/refund', { reason: '重复扣款' })

  // 显式传入的幂等键优先，不被随机值覆盖（同名头只能有一个值）
  assert.deepEqual(headerValues(seen[0], 'X-Request-Id'), ['refund-idem-1'])
  assert.deepEqual(headerValues(seen[0], 'Content-Type'), ['application/json'])
  assert.deepEqual(headerValues(seen[0], 'Authorization'), ['Bearer token-123'])

  const generated = headerValues(seen[1], 'X-Request-Id')
  assert.equal(generated.length, 1)
  assert.equal(generated[0].length > 0, true)
  assert.notEqual(generated[0], 'refund-idem-1')
})

test('429 exposes the Retry-After hint', async () => {
  let calls = 0
  const { client, errors } = createTestClient(() => {
    calls += 1
    return {
      reject: true,
      response: problemResponse(
        { code: 'RATE_LIMITED', detail: '请求过于频繁' },
        429,
        { 'retry-after': '30' },
      ),
    }
  })

  await assert.rejects(client.post('/client/auth/login', {}), (err) => {
    assert.equal(err.message, '请求过于频繁，请 30 秒后重试')
    assert.equal(err.code, 'RATE_LIMITED')
    assert.equal(err.__handled, true)
    return true
  })
  assert.equal(calls, 1, '429 可重试状态码但写请求不得重试')
  assert.deepEqual(errors, ['请求过于频繁，请 30 秒后重试'])
})

test('network failures are reported once and never retried', async () => {
  const seen = []
  const errors = []
  const client = createHttpClient({
    baseURL: BASE_URL,
    showError: (message) => errors.push(message),
  })
  client.defaults.adapter = async (config) => {
    seen.push(config.url)
    throw Object.assign(new Error('Network Error'), {
      config,
      code: 'ERR_NETWORK',
      isAxiosError: true,
    })
  }

  await assert.rejects(client.get('/client/finance/balance'), (err) => {
    assert.equal(err.message, '网络异常')
    assert.equal(err.__handled, true)
    return true
  })
  assert.equal(seen.length, 1, '无响应错误不应重试')
  assert.deepEqual(errors, ['网络异常'])
})

test('timeouts are reported once without retrying', async () => {
  const seen = []
  const errors = []
  const client = createHttpClient({
    baseURL: BASE_URL,
    showError: (message) => errors.push(message),
  })
  client.defaults.adapter = async (config) => {
    seen.push(config.url)
    throw Object.assign(new Error('timeout of 16000ms exceeded'), {
      config,
      code: 'ECONNABORTED',
      isAxiosError: true,
    })
  }

  await assert.rejects(
    client.get('/client/finance/balance'),
    (err) => err.message === '请求超时，请检查网络后重试',
  )
  assert.equal(seen.length, 1, '超时不重试')
  assert.deepEqual(errors, ['请求超时，请检查网络后重试'])
})

test('retryable status codes are retried once for safe reads', async () => {
  let attempts = 0
  const client = createHttpClient({ baseURL: BASE_URL, showError: () => {} })
  client.defaults.adapter = async (config) => {
    attempts += 1
    if (attempts === 1) {
      throw Object.assign(new Error('Request failed with status code 503'), {
        config,
        response: goResponse(null, 503),
        isAxiosError: true,
      })
    }
    return goResponse({ balance: '12.34' })
  }

  const response = await client.get('/client/finance/balance')
  assert.equal(attempts, 2, '503 应重试一次')
  assert.equal(response.status, 200)
  assert.deepEqual(response.data, { balance: '12.34' })
})

test('safe reads use SAFE_TIMEOUT while writes keep the default timeout', async () => {
  const seen = []
  const { client } = createTestClient((config) => {
    seen.push(config.timeout)
    return { response: goResponse({ ok: true }) }
  })

  await client.get('/client/finance/balance')
  await client.get('/client/finance/ledger', { timeout: 45000 })
  await client.post('/client/auth/logout')

  assert.equal(seen[0], 16000, '安全请求默认应使用 SAFE_TIMEOUT（16s）')
  assert.equal(seen[1], 45000, '调用方显式传入的超时必须保留')
  assert.equal(seen[2], 18000, '写请求默认超时保持 18s')
})

test('paths outside the Go surface never reach the adapter', async () => {
  const seen = []
  const { client, errors } = createTestClient((config) => {
    seen.push(config)
    return { response: goResponse({}) }
  })

  await assert.rejects(client.post('/v2/client/recharge'), (err) => {
    assert.equal(err.code, 'API_UNAVAILABLE')
    assert.equal(err.__handled, true)
    return true
  })
  await assert.rejects(client.get('/anything', { silentError: true }), (err) => {
    assert.equal(err.code, 'API_UNAVAILABLE')
    assert.equal(err.__handled, false)
    return true
  })

  assert.equal(seen.length, 0, '未接入的路径不应发出请求')
  assert.deepEqual(errors, ['该功能尚未接入 Go API'])
})
