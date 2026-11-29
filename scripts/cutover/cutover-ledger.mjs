#!/usr/bin/env node
import crypto from 'node:crypto'
import { execSync } from 'node:child_process'
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'

const STATES = ['未开始', '已改写', '已联调', '已验收', '已观察']
const STATE_RANK = new Map(STATES.map((state, index) => [state, index]))

function parseArgs(argv) {
  const options = {
    baseline: null,
    current: null,
    contract: null,
    probe: null,
    previous: null,
    out: null,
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
    if (arg === '--baseline') options.baseline = take()
    else if (arg === '--current') options.current = take()
    else if (arg === '--contract') options.contract = take()
    else if (arg === '--probe') options.probe = take()
    else if (arg === '--previous') options.previous = take()
    else if (arg === '--out') options.out = take()
    else if (arg === '--json') {
      options.json = true
      index += 1
    } else index += 1
  }
  return options
}

function readJson(file, label) {
  if (!file) return null
  const absolute = path.resolve(file)
  if (!fs.existsSync(absolute)) throw new Error(`${label}文件不存在: ${absolute}`)
  return JSON.parse(fs.readFileSync(absolute, 'utf8'))
}

function currentHead() {
  try {
    return execSync('git rev-parse HEAD', { encoding: 'utf8' }).trim()
  } catch {
    return null
  }
}

function callKey(site, sequence) {
  const material = [site.root, site.file, site.legacyPath, site.httpMethod, sequence].join('|')
  return crypto.createHash('sha256').update(material).digest('hex').slice(0, 16)
}

function buildCurrentKeys(sites) {
  const sorted = [...sites].sort((left, right) => left.file.localeCompare(right.file)
    || left.legacyPath.localeCompare(right.legacyPath)
    || left.httpMethod.localeCompare(right.httpMethod)
    || left.line - right.line)
  const sequences = new Map()
  const keys = new Set()
  for (const site of sorted) {
    const group = `${site.file}|${site.legacyPath}|${site.httpMethod}`
    const sequence = sequences.get(group) ?? 0
    sequences.set(group, sequence + 1)
    keys.add(callKey(site, sequence))
  }
  return keys
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (!options.baseline || !options.current) {
    console.error('用法: cutover-ledger.mjs --baseline <callsites.baseline.json> --current <callsites.json> --contract <contract-check.json> [--probe <probe.json>] [--previous <ledger.json>] [--out <file>]')
    process.exit(2)
  }
  const baseline = readJson(options.baseline, '冻结基线')
  if (!baseline?.frozen || !Array.isArray(baseline.entries)) {
    throw new Error('冻结基线缺少 frozen/entries，拒绝推导状态')
  }
  const current = readJson(options.current, '当前扫描')
  const currentSites = Array.isArray(current) ? current : current.sites
  if (!Array.isArray(currentSites)) throw new Error('当前扫描缺少 sites 数组')
  const contract = readJson(options.contract, '契约比对') ?? { summary: {}, hits: [], legacyMatched: [] }
  const probe = readJson(options.probe, '探针')
  const previous = readJson(options.previous, '上一版台账')

  const baselineEntries = baseline.entries
  const baselineKeys = new Set(baselineEntries.map((entry) => entry.callKey))
  if (baselineKeys.size !== baselineEntries.length) throw new Error('冻结基线 callKey 不唯一')

  const currentKeys = buildCurrentKeys(currentSites)
  const migratedKeys = [...baselineKeys].filter((key) => !currentKeys.has(key))
  const derivedMigrated = migratedKeys.length

  const probeAvailable = Boolean(probe?.generatedAt
    && Object.values(probe?.accounts ?? {}).some(Boolean)
    && Array.isArray(probe?.results)
    && probe.results.some((item) => item.actualStatus && item.shapeOk !== undefined))
  const unreachableDeclared = Array.isArray(probe?.results)
    ? probe.results.filter((item) => item.status === 'skipped' && item.reason === '缺少角色令牌').length
    : 0

  const previousStates = new Map()
  for (const record of previous?.records ?? []) {
    previousStates.set(record.callKey, record.state)
  }

  const blocked = baselineEntries.length - derivedMigrated
  const problems = []
  const regressionKeys = []
  const domainBuckets = {}
  const records = []

  for (const entry of baselineEntries) {
    const inCurrent = currentKeys.has(entry.callKey)
    let state = inCurrent ? '未开始' : '已改写'
    if (inCurrent && STATE_RANK.get(previousStates.get(entry.callKey) ?? '未开始') >= STATE_RANK.get('已改写')) {
      state = '未开始'
      regressionKeys.push(entry.callKey)
    }
    const bucket = (domainBuckets[entry.endpointScope] ??= {
      total: 0,
      migrated: 0,
      blocked: 0,
      states: Object.fromEntries(STATES.map((name) => [name, 0])),
    })
    bucket.total += 1
    if (!inCurrent) bucket.migrated += 1
    else bucket.blocked += 1
    bucket.states[state] += 1
    records.push({
      callKey: entry.callKey,
      domain: entry.endpointScope,
      file: entry.file,
      baselineLine: entry.baselineLine,
      legacyPath: entry.legacyPath,
      method: entry.httpMethod,
      state,
      inCurrent,
    })
  }

  const totals = {
    total: baselineEntries.length,
    migrated: records.filter((record) => STATE_RANK.get(record.state) >= STATE_RANK.get('已改写')).length,
    blocked,
    probeAvailable,
    unreachableDeclared,
  }

  if (derivedMigrated !== totals.migrated) problems.push('H-1：migrated 必须等于 |B| - |B∩C|')
  const upperBound = baselineEntries.length - currentKeys.size
  if (currentKeys.size > 0 && totals.migrated > upperBound) {
    problems.push('H-2：已改写及以上总数超过 |B|-|C|')
  }
  if (!probeAvailable && records.some((record) => STATE_RANK.get(record.state) > STATE_RANK.get('已改写'))) {
    problems.push('H-5：probeAvailable=false 时全表最高只能到已改写')
  }
  if ((contract.summary?.legacyMatched ?? 0) > 0 && records.some((record) => STATE_RANK.get(record.state) > STATE_RANK.get('已改写'))) {
    problems.push('H-4：legacyMatched 非空时不得产出已联调以上')
  }
  const head = currentHead()
  if (contract.head && head && contract.head !== head) {
    problems.push(`H-6：契约报告 head ${contract.head} 与当前 ${head} 不一致`)
  }

  const report = {
    generatedAt: new Date().toISOString(),
    head,
    baselineFrozenAt: baseline.frozenAt,
    states: STATES,
    totals,
    domains: domainBuckets,
    divergence: {
      baselineTotal: baselineEntries.length,
      currentHits: currentKeys.size,
      derivedMigrated,
      contractHits: contract.summary?.hit ?? 0,
      legacyContractHits: contract.summary?.legacyMatched ?? 0,
      regressionKeys,
      unreachableDeclared,
probeAvailable,
    },
    problems,
    regressionKeys,
    records,
  }
  if (options.out) {
    const absolute = path.resolve(options.out)
    fs.mkdirSync(path.dirname(absolute), { recursive: true })
    fs.writeFileSync(absolute, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
  }
  if (options.json) process.stdout.write(`${JSON.stringify(report, null, 2)}\n`)
  else {
    console.log(`基线 ${totals.total}；已改写 ${totals.migrated}；未开始 ${totals.blocked}；probeAvailable=${probeAvailable}`)
    for (const [domain, bucket] of Object.entries(domainBuckets)) {
      console.log(`  ${domain}: total=${bucket.total} migrated=${bucket.migrated} blocked=${bucket.blocked}`)
    }
    if (problems.length > 0) console.error(problems.join('\n'))
  }

  if (regressionKeys.length > 0 || problems.some((problem) => problem.startsWith('H-6'))) process.exit(2)
  if (problems.length > 0) process.exit(1)
}

main()