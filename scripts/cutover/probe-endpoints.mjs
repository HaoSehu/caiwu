#!/usr/bin/env node
import { createHash, createHmac, randomUUID } from 'node:crypto'
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'
import yaml from 'js-yaml'

const METHODS = ['get', 'post', 'put', 'patch', 'delete']
const READ_METHODS = new Set(['GET'])
const WRITE_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])
const WRITE_METHODS_WITH_IDEMPOTENCY = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])

function parseArgs(argv) {
  const options = {
    base: 'http://127.0.0.1:8080',
    spec: 'backend/api/openapi.yaml',
    mode: 'readonly',
    out: null,
    timeout: 15000,
    tokens: {},
    openKey: null,
    json: false,
  }
  let index = 0
  while (index < argv.length) {
    const arg = argv[index]
    const take = () => {
      const value = argv[index + 1]
      index += 2
      return value
    }
    if (arg === '--base') options.base = take()
    else if (arg === '--spec') options.spec = take()
    else if (arg === '--mode') options.mode = take()
    else if (arg === '--out') options.out = take()
    else if (arg === '--timeout') options.timeout = Number(take())
    else if (arg === '--token-client') options.tokens.client = take()
    else if (arg === '--token-client-fund') options.tokens.clientFund = take()
    else if (arg === '--token-admin') options.tokens.admin = take()
    else if (arg === '--token-admin-noperm') options.tokens.adminNoperm = take()
    else if (arg === '--open-key') options.openKey = take()
    else if (arg === '--json') {
      options.json = true
      index += 1
    } else index += 1
  }
  return options
}

function loadSpec(specPath) {
  const absolute = path.resolve(specPath)
  if (!fs.existsSync(absolute)) throw new Error(`契约文件不存在: ${absolute}`)
  const document = yaml.load(fs.readFileSync(absolute, 'utf8'))
  if (!document?.paths) throw new Error('契约缺少 paths')
  const operations = []
  for (const [specPath, item] of Object.entries(document.paths)) {
    for (const method of METHODS) {
      const operation = item?.[method]
      if (!operation || typeof operation !== 'object') continue
      const hasIdempotency = (operation.parameters ?? []).some(
        (parameter) => parameter?.$ref?.endsWith('/IdempotencyKeyRequired'),
      )
      operations.push({
        operationId: operation.operationId ?? `${method}:${specPath}`,
        method: method.toUpperCase(),
        path: specPath,
        scope: specPath.split('/')[3] ?? 'site',
        idempotent: hasIdempotency,
        security: operation.security ?? [],
      })
    }
  }
  return operations
}

function substitutePath(specPath) {
  return specPath.replace(/\{[^}]+\}/g, '1')
}

function openAuthHeaders(open, method, url) {
  const parsed = new URL(url)
  const timestamp = Math.floor(Date.now() / 1000)
  const nonce = randomUUID().replace(/-/g, '')
  const bodyDigest = createHash('sha256').update('').digest('hex')
  const canonical = [
    method.toUpperCase(),
    parsed.pathname,
    '',
    parsed.hostname.toLowerCase(),
    String(timestamp),
    nonce,
    bodyDigest,
  ].join('\n')
  const signature = createHmac('sha256', open.secret).update(canonical).digest('hex')
  return {
    Authorization: `CAIWU-HMAC-SHA256 api_id=${open.apiID}, timestamp=${timestamp}, nonce=${nonce}, signature=${signature}`,
  }
}

function resolveAuth(operation, options) {
  if (operation.scope === 'site') return { headers: {}, role: 'site' }
  if (operation.scope === 'open') {
    if (!options.openKey) return null
    const [apiID, secret] = options.openKey.split(':')
    if (!apiID || !secret) return null
    return { headers: {}, role: 'open', open: { apiID, secret } }
  }
  if (operation.scope === 'admin') {
    const token = options.tokens.admin
    if (!token) return null
    return { headers: { Authorization: `Bearer ${token}` }, role: 'admin' }
  }
  const token = options.tokens.client
  if (!token) return null
  return { headers: { Authorization: `Bearer ${token}` }, role: 'client' }
}

function shapeMismatches(body) {
  const mismatches = []
  if (!body || typeof body !== 'object') return ['body 不是对象']
  if (Number(body.code) !== 0) mismatches.push(`code=${body.code}`)
  if (!('data' in body)) mismatches.push('缺少 data')
  const data = body.data
  if (data && typeof data === 'object' && !Array.isArray(data)) {
    if ('list' in data && !Array.isArray(data.list)) mismatches.push('data.list 不是数组')
    if ('total' in data && !Number.isInteger(Number(data.total))) mismatches.push('data.total 不是整数')
    if ('page_size' in data && !Number.isInteger(Number(data.page_size))) mismatches.push('data.page_size 不是整数')
    for (const [key, value] of Object.entries(data)) {
      if (/(_cents|amount)$/.test(key) && value !== null && value !== undefined && !Number.isInteger(value)) {
        mismatches.push(`${key} 不是整数分`)
      }
      if (/(^id$|_id$)/.test(key) && value !== null && value !== undefined && typeof value !== 'string' && typeof value !== 'number') {
        mismatches.push(`${key} 既不是字符串也不是数字`)
      }
      if (/(_at|time|date)$/.test(key) && typeof value === 'string' && value.includes('T') && !value.endsWith('Z')) {
        mismatches.push(`${key} 不是 UTC ISO 8601`)
      }
    }
  }
  return mismatches
}

async function probeRead(operation, options) {
  const auth = resolveAuth(operation, options)
  if (!auth) {
    return { operationId: operation.operationId, status: 'skipped', reason: '缺少角色令牌' }
  }
  const url = `${options.base.replace(/\/+$/, '')}${substitutePath(operation.path)}`
  const headers = { Accept: 'application/json', ...auth.headers }
  if (auth.open) Object.assign(headers, openAuthHeaders(auth.open, 'GET', url))
  let response
  try {
    response = await fetch(url, {
      method: 'GET',
      headers,
      signal: AbortSignal.timeout(options.timeout),
    })
  } catch (error) {
    throw new Error(`网络不可达，探针中止: ${url} (${error.message})`)
  }
  let body = null
  const text = await response.text()
  try {
    body = text ? JSON.parse(text) : null
  } catch {
    body = null
  }
  const isNonJson = operation.path === '/metrics' || operation.path.endsWith('/metrics')
  const mismatches = response.ok && !isNonJson ? shapeMismatches(body) : []
  return {
    operationId: operation.operationId,
    method: 'GET',
    path: substitutePath(operation.path),
    role: auth.role,
    expectedStatus: 200,
    actualStatus: response.status,
    shapeOk: mismatches.length === 0,
    mismatches,
  }
}

async function probeNegative(operation, options) {
  const url = `${options.base.replace(/\/+$/, '')}${substitutePath(operation.path)}`
  const attempts = []
  if (operation.security.length > 0 && operation.scope !== 'site') {
    attempts.push({ label: 'missing-token', headers: {}, expected: [401] })
    if (operation.scope === 'client' && options.tokens.admin) {
      attempts.push({
        label: 'cross-scope-token',
        headers: { Authorization: `Bearer ${options.tokens.admin}` },
        expected: [401, 403],
      })
    }
    if (operation.idempotent && operation.scope === 'client' && options.tokens.client) {
      attempts.push({
        label: 'missing-idempotency-key',
        headers: { Authorization: `Bearer ${options.tokens.client}` },
        expected: [422],
      })
    }
  }
  const results = []
  for (const attempt of attempts) {
    let response
    try {
      response = await fetch(url, {
        method: operation.method,
        headers: { Accept: 'application/json', 'Content-Type': 'application/json', ...attempt.headers },
        body: WRITE_METHODS.has(operation.method) ? '{}' : undefined,
        signal: AbortSignal.timeout(options.timeout),
      })
    } catch (error) {
      throw new Error(`网络不可达，探针中止: ${url} (${error.message})`)
    }
    results.push({
      operationId: operation.operationId,
      method: operation.method,
      path: substitutePath(operation.path),
      attempt: attempt.label,
      expectedStatus: attempt.expected.join('|'),
      actualStatus: response.status,
      shapeOk: attempt.expected.includes(response.status),
      mismatches: attempt.expected.includes(response.status) ? [] : [`期望 ${attempt.expected.join('/')}，实际 ${response.status}`],
    })
  }
  return results
}

function isEmptyWrite(operation) {
  return WRITE_METHODS_WITH_IDEMPOTENCY.has(operation.method)
}

async function main() {
  const options = parseArgs(process.argv.slice(2))
  const operations = loadSpec(options.spec)
  const selected = operations.filter((operation) => {
    if (operation.operationId === 'clientPayInvoice') return options.mode !== 'full'
    if (options.mode === 'readonly') return READ_METHODS.has(operation.method)
    if (options.mode === 'negative') return isEmptyWrite(operation)
    return true
  })
  const results = []
  for (const operation of selected) {
    const isRead = READ_METHODS.has(operation.method)
    const isGateway = operation.operationId === 'clientPayInvoice'
    if (options.mode === 'readonly' && isRead) {
      results.push(await probeRead(operation, options))
    } else if (options.mode === 'negative' && !isRead) {
      const negative = await probeNegative(operation, options)
      results.push(...negative)
    } else if (options.mode === 'full') {
      if (isRead) results.push(await probeRead(operation, options))
      else results.push(...(await probeNegative(operation, options)))
    }
    if (isGateway && options.mode === 'full') {
      results.push({
        operationId: operation.operationId,
        status: 'restricted',
        reason: '网关/混合支付仅做负向探针，不发起真实扣款',
      })
    }
  }
  const mismatches = results.filter((item) => item.status !== 'skipped' && item.shapeOk === false)
  const report = {
    generatedAt: new Date().toISOString(),
    base: options.base,
    mode: options.mode,
    accounts: {
      site: true,
      client: Boolean(options.tokens.client),
      clientFund: Boolean(options.tokens.clientFund),
      admin: Boolean(options.tokens.admin),
      adminNoperm: Boolean(options.tokens.adminNoperm),
      open: Boolean(options.openKey),
    },
    total: results.length,
    mismatches,
    results,
  }
  if (options.out) {
    const absolute = path.resolve(options.out)
    fs.mkdirSync(path.dirname(absolute), { recursive: true })
    fs.writeFileSync(absolute, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
  }
  if (options.json) process.stdout.write(`${JSON.stringify(report, null, 2)}\n`)
  else console.log(`探针 ${report.total} 项；mismatch ${mismatches.length} 项`)
  if (mismatches.length > 0) process.exit(1)
}

main().catch((error) => {
  console.error(error.message)
  process.exit(2)
})