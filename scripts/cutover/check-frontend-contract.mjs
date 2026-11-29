#!/usr/bin/env node
import { execSync } from 'node:child_process'
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'
import { pathToFileURL } from 'node:url'
import yaml from 'js-yaml'

const METHODS = ['get', 'post', 'put', 'patch', 'delete', 'head', 'options']

function parseArgs(argv) {
  const options = {
    spec: 'backend/api/openapi.yaml',
    calls: null,
    out: null,
    failOnMiss: false,
    strictParams: true,
    json: false,
  }
  let index = 0
  while (index < argv.length) {
    const arg = argv[index]
    if (arg === '--spec') {
      options.spec = argv[index + 1]
      index += 2
    } else if (arg === '--calls') {
      options.calls = argv[index + 1]
      index += 2
    } else if (arg === '--out') {
      options.out = argv[index + 1]
      index += 2
    } else if (arg === '--fail-on-miss') {
      options.failOnMiss = true
      index += 1
    } else if (arg === '--no-strict-params') {
      options.strictParams = false
      index += 1
    } else if (arg === '--json') {
      options.json = true
      index += 1
    } else {
      index += 1
    }
  }
  return options
}

function normalizePath(raw) {
  const lowered = String(raw).toLowerCase()
  const withoutSpecPrefix = lowered.replace(/^\/api\/v1(?=\/|$)/, '')
  const withoutLegacyPrefix = withoutSpecPrefix.replace(/^\/v2(?=\/|$)/, '')
  const withoutQuery = withoutLegacyPrefix.split('?')[0].split('#')[0]
  const withoutTrailing = withoutQuery.replace(/\/+$/, '')
  return withoutTrailing.replace(/\{[^}]+\}/g, (match) => match.toLowerCase())
}

function sourcePrefixOf(raw) {
  const lowered = String(raw).toLowerCase()
  if (/^\/api\/v2(?=\/|$)/.test(lowered) || /^\/v2(?=\/|$)/.test(lowered)) return 'legacy'
  if (/^\/api\/v1(?=\/|$)/.test(lowered)) return 'v1'
  return 'other'
}

function pathShape(normalized) {
  return String(normalized).replace(/\{[^}]+\}/g, '{}')
}

function paramsOf(normalized) {
  return (String(normalized).match(/\{[^}]+\}/g) ?? []).sort()
}

function loadOperations(specPath) {
  const absolute = path.resolve(specPath)
  if (!fs.existsSync(absolute)) {
    throw new Error(`契约文件不存在: ${absolute}`)
  }
  let document
  try {
    document = yaml.load(fs.readFileSync(absolute, 'utf8'))
  } catch (error) {
    throw new Error(`契约解析失败: ${error.message}`)
  }
  if (!document || typeof document !== 'object' || !document.paths) {
    throw new Error('契约缺少 paths，拒绝静默通过')
  }
  const operations = []
  for (const [specPath, item] of Object.entries(document.paths)) {
    for (const method of METHODS) {
      const operation = item?.[method]
      if (!operation || typeof operation !== 'object') continue
      operations.push({
        operationId: operation.operationId ?? `${method}:${specPath}`,
        method: method.toUpperCase(),
        path: specPath,
        normalized: normalizePath(specPath),
        xImplemented: operation['x-implemented'] !== false,
        scope: Array.isArray(operation.security) && operation.security.length > 0 ? 'auth' : 'public',
      })
    }
  }
  return operations
}

function loadCalls(callsPath) {
  const absolute = path.resolve(callsPath)
  if (!fs.existsSync(absolute)) {
    throw new Error(`调用点文件不存在: ${absolute}`)
  }
  const parsed = JSON.parse(fs.readFileSync(absolute, 'utf8'))
  const sites = Array.isArray(parsed) ? parsed : parsed.sites
  if (!Array.isArray(sites)) {
    throw new Error('调用点文件缺少 sites 数组')
  }
  return sites
}

function currentHead() {
  try {
    return execSync('git rev-parse HEAD', { encoding: 'utf8' }).trim()
  } catch {
    return null
  }
}

function matchCall(site, operations) {
  const legacyPath = site.legacyPath
  const normalized = normalizePath(legacyPath)
  const sourcePrefix = sourcePrefixOf(legacyPath)
  const method = String(site.httpMethod || 'GET').toUpperCase()
  const shape = pathShape(normalized)
  const params = paramsOf(normalized)

  const exact = operations.filter((operation) => operation.normalized === normalized)
  if (exact.length > 0) {
    const sameMethod = exact.find((operation) => operation.method === method)
    if (sameMethod) {
      if (sourcePrefix === 'legacy') {
        return { result: 'legacyMatched', sourcePrefix, operation: sameMethod, candidates: exact, paramMismatch: false }
      }
      return { result: 'hit', sourcePrefix, operation: sameMethod, candidates: exact, paramMismatch: false }
    }
    return { result: 'method-mismatch', sourcePrefix, operation: null, candidates: exact, paramMismatch: false }
  }

  const shapeMatches = operations.filter((operation) => pathShape(operation.normalized) === shape
    && operation.method === method)
  if (shapeMatches.length > 0) {
    const sameParams = shapeMatches.find((operation) => paramsOf(operation.normalized).join(',') === params.join(','))
    if (sameParams) {
      if (sourcePrefix === 'legacy') {
        return { result: 'legacyMatched', sourcePrefix, operation: sameParams, candidates: shapeMatches, paramMismatch: false }
      }
      return { result: 'hit', sourcePrefix, operation: sameParams, candidates: shapeMatches, paramMismatch: false }
    }
    return { result: 'paramMismatch', sourcePrefix, operation: shapeMatches[0], candidates: shapeMatches, paramMismatch: true }
  }

  const segments = normalized.split('/').filter(Boolean)
  const tail = segments[segments.length - 1]
  const fuzzy = operations.filter((operation) => {
    const operationSegments = operation.normalized.split('/').filter(Boolean)
    if (operationSegments.length !== segments.length) return false
    return operationSegments[operationSegments.length - 1] === tail
  })
  if (fuzzy.length > 0) {
    return { result: 'fuzzy', sourcePrefix, operation: null, candidates: fuzzy, paramMismatch: false }
  }
  return { result: 'miss', sourcePrefix, operation: null, candidates: [], paramMismatch: false }
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (!options.calls) {
    console.error('用法: check-frontend-contract.mjs --spec <openapi.yaml> --calls <callsites.json> [--out <file>] [--fail-on-miss]')
    process.exit(2)
  }
  const operations = loadOperations(options.spec)
  const sites = loadCalls(options.calls)
  const hits = []
  const legacyMatched = []
  const misses = []
  const methodMismatches = []
  const paramMismatches = []
  const fuzzy = []
  const used = new Set()
  for (const site of sites) {
    const match = matchCall(site, operations)
    const base = {
      file: site.file,
      line: site.line,
      method: site.httpMethod,
      legacyPath: site.legacyPath,
      sourcePrefix: match.sourcePrefix,
    }
    if (match.result === 'hit') {
      used.add(match.operation.operationId)
      hits.push({
        ...base,
        operationId: match.operation.operationId,
        targetPath: match.operation.path,
      })
      continue
    }
    if (match.result === 'legacyMatched') {
      if (match.operation) used.add(match.operation.operationId)
      const record = {
        ...base,
        operationId: match.operation?.operationId ?? null,
        targetPath: match.operation?.path ?? null,
        paramMismatch: match.paramMismatch,
        candidates: match.candidates.map((candidate) => ({
          operationId: candidate.operationId,
          method: candidate.method,
          path: candidate.path,
        })),
      }
      legacyMatched.push(record)
      if (match.paramMismatch) paramMismatches.push(record)
      continue
    }
    const record = {
      ...base,
      candidates: match.candidates.map((candidate) => ({
        operationId: candidate.operationId,
        method: candidate.method,
        path: candidate.path,
      })),
    }
    if (match.result === 'method-mismatch') methodMismatches.push(record)
    else if (match.result === 'paramMismatch') paramMismatches.push(record)
    else if (match.result === 'fuzzy') fuzzy.push(record)
    else misses.push(record)
  }
  const unused = operations
    .filter((operation) => !used.has(operation.operationId))
    .map((operation) => ({ operationId: operation.operationId, method: operation.method, path: operation.path }))
  const report = {
    generatedAt: new Date().toISOString(),
    head: currentHead(),
    spec: options.spec,
    calls: options.calls,
    summary: {
      total: sites.length,
      hit: hits.length,
      legacyMatched: legacyMatched.length,
      miss: misses.length,
      methodMismatch: methodMismatches.length,
      paramMismatch: paramMismatches.length,
      fuzzy: fuzzy.length,
      contractUnused: unused.length,
      contractOperations: operations.length,
      notImplemented: operations.filter((operation) => !operation.xImplemented).length,
    },
    hits,
    legacyMatched,
    misses,
    methodMismatches,
    paramMismatches,
    fuzzy,
    unused,
  }
  if (options.out) {
    const absolute = path.resolve(options.out)
    fs.mkdirSync(path.dirname(absolute), { recursive: true })
    fs.writeFileSync(absolute, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
  }
  if (options.json) {
    process.stdout.write(`${JSON.stringify(report, null, 2)}\n`)
  } else {
    const { summary } = report
    console.log(`调用点 ${summary.total}；v1 命中 ${summary.hit}；旧路径可映射 ${summary.legacyMatched}；未命中 ${summary.miss}；方法不符 ${summary.methodMismatch}；占位符不符 ${summary.paramMismatch}；模糊 ${summary.fuzzy}`)
    console.log(`契约操作 ${summary.contractOperations}；未被前端使用 ${summary.contractUnused}`)
  }
  if (options.failOnMiss && (misses.length > 0 || methodMismatches.length > 0 || paramMismatches.length > 0 || fuzzy.length > 0)) {
    process.exit(1)
  }
}

export { normalizePath, sourcePrefixOf, pathShape, paramsOf, loadOperations, matchCall }

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main()
}