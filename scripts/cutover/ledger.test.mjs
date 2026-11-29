import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import crypto from 'node:crypto'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

import { matchCall } from './check-frontend-contract.mjs'

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..')
const LEDGER = path.join(ROOT, 'scripts/cutover/cutover-ledger.mjs')
const SCAN = path.join(ROOT, 'scripts/cutover/scan-legacy-calls.mjs')

function tempDir() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'cutover-ledger-'))
}

function writeJson(dir, name, value) {
  const file = path.join(dir, name)
  fs.writeFileSync(file, `${JSON.stringify(value, null, 2)}\n`, 'utf8')
  return file
}

function callKey(site, sequence = 0) {
  return crypto.createHash('sha256')
    .update([site.root, site.file, site.legacyPath, site.httpMethod, sequence].join('|'))
    .digest('hex')
    .slice(0, 16)
}

function site(overrides = {}) {
  return {
    root: 'frontend-user-v4-console/src',
    file: 'src/a.ts',
    legacyPath: '/v2/client/a',
    httpMethod: 'GET',
    line: 1,
    domain: 'client',
    callStyle: 'axios',
    ...overrides,
  }
}

function entry(siteValue, sequence = 0) {
  return {
    callKey: callKey(siteValue, sequence),
    file: siteValue.file,
    baselineLine: siteValue.line,
    legacyPath: siteValue.legacyPath,
    httpMethod: siteValue.httpMethod,
    domain: siteValue.domain,
    endpointScope: siteValue.domain,
  }
}

function head() {
  const result = spawnSync('git', ['rev-parse', 'HEAD'], { cwd: ROOT, encoding: 'utf8' })
  return result.stdout.trim()
}

function runLedger(options = {}) {
  const dir = tempDir()
  const baselineSite = options.baselineSite ?? site()
  const baseline = {
    frozen: true,
    frozenAt: '2026-11-27',
    entries: options.entries ?? [entry(baselineSite)],
  }
  const current = { sites: options.currentSites ?? [baselineSite] }
  const contract = {
    summary: { hit: 0, legacyMatched: 0 },
    head: options.contractHead ?? head(),
  }
  const baselineFile = writeJson(dir, 'baseline.json', baseline)
  const currentFile = writeJson(dir, 'current.json', current)
  const contractFile = writeJson(dir, 'contract.json', contract)
  const outFile = path.join(dir, 'ledger.json')
  const args = [LEDGER, '--baseline', baselineFile, '--current', currentFile, '--contract', contractFile, '--out', outFile]
  if (options.probe) args.push('--probe', writeJson(dir, 'probe.json', options.probe))
  if (options.previous) args.push('--previous', writeJson(dir, 'previous.json', options.previous))
  const result = spawnSync(process.execPath, args, { cwd: ROOT, encoding: 'utf8' })
  const report = fs.existsSync(outFile) ? JSON.parse(fs.readFileSync(outFile, 'utf8')) : null

  if (!report && result.status !== 0) {
    throw new Error(`ledger failed (${result.status}): ${result.stderr || result.stdout}`)
  }
  return { result, report }
}

test('H-1: untouched calls derive migrated=0 from baseline minus current', () => {
  const { result, report } = runLedger()
  assert.equal(result.status, 0)
  assert.equal(report.totals.migrated, 0)
  assert.equal(report.divergence.derivedMigrated, 0)
  assert.equal(report.totals.migrated, report.divergence.derivedMigrated)
  assert.equal(report.records[0].state, '未开始')
})

test('H-1: removing a call from current scan raises migrated and self-proves divergence', () => {
  const { result, report } = runLedger({ currentSites: [] })
  assert.equal(result.status, 0)
  assert.equal(report.totals.migrated, 1)
  assert.equal(report.divergence.derivedMigrated, 1)
  assert.equal(report.records[0].state, '已改写')
})

test('H-5: probe unavailable caps state at 已改写', () => {
  const { result, report } = runLedger({ currentSites: [] })
  assert.equal(result.status, 0)
  assert.equal(report.divergence.probeAvailable, false)
  assert.equal(report.records[0].state, '已改写')
})

test('H-6: contract head mismatch exits 2', () => {
  const { result, report } = runLedger({ contractHead: 'deadbeef' })
  assert.equal(result.status, 2)
  assert.ok(report.problems.some((problem) => problem.startsWith('H-6')))
})

test('H-3: a previously migrated call reappearing is a regression and exits 2', () => {
  const baselineSite = site()
  const { result, report } = runLedger({
    previous: { records: [{ callKey: callKey(baselineSite), state: '已改写' }] },
  })
  assert.equal(result.status, 2)
  assert.equal(report.regressionKeys.length, 1)
  assert.equal(report.records[0].state, '未开始')
})

test('H-1/H-2: two baselines with one remaining derives migrated=1', () => {
  const first = site()
  const second = site({ file: 'src/b.ts', legacyPath: '/v2/client/b' })
  const { result, report } = runLedger({
    entries: [entry(first), entry(second)],
    currentSites: [first],
  })
  assert.equal(result.status, 0)
  assert.equal(report.totals.migrated, 1)
  assert.equal(report.totals.blocked, 1)
  assert.equal(report.domains.client.migrated, 1)
})

test('a baseline without frozen marker is rejected', () => {
  const dir = tempDir()
  const baselineFile = writeJson(dir, 'baseline.json', { entries: [] })
  const currentFile = writeJson(dir, 'current.json', { sites: [] })
  const contractFile = writeJson(dir, 'contract.json', { summary: {}, head: head() })
  const result = spawnSync(process.execPath, [
    LEDGER, '--baseline', baselineFile, '--current', currentFile, '--contract', contractFile,
  ], { cwd: ROOT, encoding: 'utf8' })
  assert.notEqual(result.status, 0)
})

test('scan finds /v2 in a dist artifact and fails on hit', () => {
  const dir = tempDir()
  fs.writeFileSync(path.join(dir, 'old.js'), 'fetch("/v2/site/home")\n', 'utf8')
  const outFile = path.join(dir, 'scan.json')
  const result = spawnSync(process.execPath, [
    SCAN, '--roots', dir, '--include-origins', '--fail-on-hit', '--out', outFile,
  ], { cwd: ROOT, encoding: 'utf8' })
  assert.equal(result.status, 1)
  const report = JSON.parse(fs.readFileSync(outFile, 'utf8'))
  assert.equal(report.total, 1)
})

test('scan flags the legacy 8000 origin even without /v2', () => {
  const dir = tempDir()
  fs.writeFileSync(path.join(dir, 'bundle.js'), 'const api = "http://127.0.0.1:8000/api"\n', 'utf8')
  const outFile = path.join(dir, 'scan.json')
  const result = spawnSync(process.execPath, [
    SCAN, '--roots', dir, '--include-origins', '--fail-on-hit', '--out', outFile,
  ], { cwd: ROOT, encoding: 'utf8' })
  assert.equal(result.status, 1)
  const report = JSON.parse(fs.readFileSync(outFile, 'utf8'))
  assert.equal(report.originTotal, 1)
})

test('scan includes nested dist only with --include-dist', () => {
  const dir = tempDir()
  fs.mkdirSync(path.join(dir, 'dist'), { recursive: true })
  fs.writeFileSync(path.join(dir, 'app.js'), 'export const ok = true\n', 'utf8')
  fs.writeFileSync(path.join(dir, 'dist', 'old.js'), 'fetch("/v2/client/x")\n', 'utf8')
  const withoutDist = spawnSync(process.execPath, [SCAN, '--roots', dir, '--fail-on-hit'], { cwd: ROOT })
  assert.equal(withoutDist.status, 0)
  const withDist = spawnSync(process.execPath, [SCAN, '--roots', dir, '--include-dist', '--fail-on-hit'], { cwd: ROOT })
  assert.equal(withDist.status, 1)
})

test('unknown path falls into fuzzy only when the tail segment matches', () => {
  const operations = [{
    operationId: 'adminListLogs',
    method: 'GET',
    path: '/api/v1/admin/logs/{channel}',
    normalized: '/admin/logs/{channel}',
    xImplemented: true,
    scope: 'auth',
  }]

  const match = matchCall({ httpMethod: 'GET', legacyPath: '/v2/other/logs/{channel}' }, operations)
  assert.equal(match.result, 'fuzzy')
})