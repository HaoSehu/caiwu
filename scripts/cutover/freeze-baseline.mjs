#!/usr/bin/env node
import crypto from 'node:crypto'
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'

function parseArgs(argv) {
  const options = { calls: null, out: null, json: false }
  let index = 0
  while (index < argv.length) {
    const arg = argv[index]
    if (arg === '--calls') {
      options.calls = argv[index + 1]
      index += 2
    } else if (arg === '--out') {
      options.out = argv[index + 1]
      index += 2
    } else if (arg === '--json') {
      options.json = true
      index += 1
    } else index += 1
  }
  return options
}

function callKey(site, sequence) {
  const material = [site.root, site.file, site.legacyPath, site.httpMethod, sequence].join('|')
  return crypto.createHash('sha256').update(material).digest('hex').slice(0, 16)
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (!options.calls || !options.out) {
    console.error('用法: freeze-baseline.mjs --calls <callsites.json> --out <callsites.baseline.json>')
    process.exit(2)
  }
  const parsed = JSON.parse(fs.readFileSync(path.resolve(options.calls), 'utf8'))
  const sites = Array.isArray(parsed) ? parsed : parsed.sites
  if (!Array.isArray(sites) || sites.length === 0) {
    throw new Error('调用点文件缺少 sites 或为空，拒绝生成基线')
  }
  const sorted = [...sites].sort((left, right) => left.file.localeCompare(right.file)
    || left.legacyPath.localeCompare(right.legacyPath)
    || left.httpMethod.localeCompare(right.httpMethod)
    || left.line - right.line)
  const sequences = new Map()
  const entries = sorted.map((site) => {
    const group = `${site.file}|${site.legacyPath}|${site.httpMethod}`
    const sequence = sequences.get(group) ?? 0
    sequences.set(group, sequence + 1)
    return {
      callKey: callKey(site, sequence),
      file: site.file,
      baselineLine: site.line,
      legacyPath: site.legacyPath,
      httpMethod: site.httpMethod,
      domain: site.domain,
      callStyle: site.callStyle,
      endpointScope: site.domain,
    }
  })
  const keys = new Set(entries.map((entry) => entry.callKey))
  if (keys.size !== entries.length) {
    throw new Error(`callKey 不唯一：${entries.length} 条仅 ${keys.size} 个键`)
  }
  const report = {
    frozen: true,
    frozenAt: '2026-11-27',
    source: path.relative(process.cwd(), path.resolve(options.calls)).replace(/\\/g, '/'),
    total: entries.length,
    entries,
  }
  const absolute = path.resolve(options.out)
  fs.mkdirSync(path.dirname(absolute), { recursive: true })
  fs.writeFileSync(absolute, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
  if (options.json) process.stdout.write(`${JSON.stringify(report, null, 2)}\n`)
  else console.log(`冻结基线 ${entries.length} 条，callKey 唯一 ${keys.size}`)
}

main()