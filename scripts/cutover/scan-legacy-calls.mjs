#!/usr/bin/env node
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'

const FILE_EXTENSIONS = new Set(['.ts', '.tsx', '.js', '.jsx', '.mjs', '.cjs', '.vue', '.html', '.css', '.json', '.svg'])
const SKIP_DIRECTORIES = new Set(['node_modules', 'dist', 'coverage', '.git', '.output'])
const ORIGIN_PATTERNS = [/127\.0\.0\.1:8000/, /(^|[^\d]):8000([^\d]|$)/, /api\.coyjs\.cn\/api\/v2/]

function parseArgs(argv) {
  const options = {
    roots: [],
    includeHtml: false,
    includeDist: false,
    includeOrigins: false,
    out: null,
    failOnHit: false,
    json: false,
    config: null,
  }
  let index = 0
  while (index < argv.length) {
    const arg = argv[index]
    if (arg === '--roots') {
      index += 1
      while (index < argv.length && !argv[index].startsWith('--')) {
        options.roots.push(argv[index])
        index += 1
      }
      continue
    }
    if (arg === '--include-html') {
      options.includeHtml = true
      index += 1
      continue
    }
    if (arg === '--include-dist') {
      options.includeDist = true
      index += 1
      continue
    }
    if (arg === '--include-origins') {
      options.includeOrigins = true
      index += 1
      continue
    }
    if (arg === '--out') {
      options.out = argv[index + 1] ?? null
      index += 2
      continue
    }
    if (arg === '--config') {
      options.config = argv[index + 1] ?? null
      index += 2
      continue
    }
    if (arg === '--fail-on-hit') {
      options.failOnHit = true
      index += 1
      continue
    }
    if (arg === '--json') {
      options.json = true
      index += 1
      continue
    }
    index += 1
  }
  return options
}

function loadConfig(configPath) {
  if (!configPath) return { whitelist: [], keepHtmlInCallCount: false }
  const absolute = path.resolve(configPath)
  if (!fs.existsSync(absolute)) {
    throw new Error(`扫描配置不存在: ${absolute}`)
  }
  return JSON.parse(fs.readFileSync(absolute, 'utf8'))
}

function walkFiles(root, includeHtml, includeDist, files) {
  if (!fs.existsSync(root)) {
    throw new Error(`扫描根目录不存在: ${root}`)
  }
  const stat = fs.statSync(root)
  if (stat.isFile()) {
    files.push(root)
    return
  }
  for (const entry of fs.readdirSync(root, { withFileTypes: true })) {
    if (entry.isDirectory()) {
      if (SKIP_DIRECTORIES.has(entry.name) && !(includeDist && entry.name === 'dist')) continue
      walkFiles(path.join(root, entry.name), includeHtml, includeDist, files)
      continue
    }
    const extension = path.extname(entry.name)
    if (!FILE_EXTENSIONS.has(extension)) continue
    if (extension === '.html' && !includeHtml) continue
    files.push(path.join(root, entry.name))
  }
}

function findLineCommentStart(line) {
  for (let index = 0; index < line.length - 1; index += 1) {
    if (line[index] !== '/' || line[index + 1] !== '/') continue
    if (index > 0 && line[index - 1] === ':') continue
    return index
  }
  return -1
}

function stripComments(line, state) {
  let output = ''
  let index = 0
  while (index < line.length) {
    if (state.blockEnd) {
      const end = line.indexOf(state.blockEnd, index)
      if (end === -1) return output
      index = end + state.blockEnd.length
      state.blockEnd = null
      continue
    }
    const blockStart = line.indexOf('/*', index)
    const htmlStart = line.indexOf('<!--', index)
    const lineStart = findLineCommentStart(line.slice(index))
    const candidates = []
    if (blockStart !== -1) candidates.push({ type: 'block', at: blockStart, end: '*/' })
    if (htmlStart !== -1) candidates.push({ type: 'html', at: htmlStart, end: '-->' })
    if (lineStart !== -1) candidates.push({ type: 'line', at: index + lineStart, end: null })
    if (candidates.length === 0) {
      output += line.slice(index)
      return output
    }
    candidates.sort((left, right) => left.at - right.at)
    const first = candidates[0]
    output += line.slice(index, first.at)
    if (first.type === 'line') return output
    const end = line.indexOf(first.end, first.at + (first.type === 'html' ? 4 : 2))
    if (end === -1) {
      state.blockEnd = first.end
      return output
    }
    index = end + first.end.length
  }
  return output
}

function inferMethod(code, lines, lineNumber) {
  const sameLine = [
    [/request\.post\s*\(/, 'POST'],
    [/request\.put\s*\(/, 'PUT'],
    [/request\.patch\s*\(/, 'PATCH'],
    [/request\.delete\s*\(/, 'DELETE'],
    [/request\.get\s*\(/, 'GET'],
    [/postEnvelope\s*[<(]/, 'POST'],
    [/putEnvelope\s*[<(]/, 'PUT'],
    [/deleteEnvelope\s*[<(]/, 'DELETE'],
    [/getEnvelope\s*[<(]/, 'GET'],
    [/fetch\s*\(/, 'GET'],
  ]
  for (const [pattern, method] of sameLine) {
    if (pattern.test(code)) return method
  }
  for (let offset = 1; offset <= 3; offset += 1) {
    const previous = lines[lineNumber - 1 - offset] ?? ''
    for (const [pattern, method] of sameLine) {
      if (pattern.test(previous)) return method
    }
    const next = lines[lineNumber - 1 + offset] ?? ''
    for (const [pattern, method] of sameLine) {
      if (pattern.test(next)) return method
    }
  }
  return 'GET'
}

function inferCallStyle(code) {
  if (/fetch\s*\(/.test(code)) return 'fetch'
  if (/(?:get|post|put|patch|delete)Envelope\s*[<(]/.test(code)) return 'envelope'
  if (/request\.(?:get|post|put|patch|delete)\s*\(/.test(code)) return 'axios'
  return 'unknown'
}

function normalizeEndpoint(raw) {
  const withoutQuery = raw.split('?')[0].split('#')[0]
  const withoutTrailing = withoutQuery.replace(/\/+$/, '')
  return withoutTrailing.replace(/\$\{[^}]*\}/g, '{id}')
}

function extractEndpoint(code) {
  const match = code.match(/\/v2\/[A-Za-z0-9_\-/.{}$]*/)
  if (!match) return null
  return normalizeEndpoint(match[0])
}

function domainOf(endpoint) {
  const segments = endpoint.split('/').filter(Boolean)
  return segments[1] ?? 'unknown'
}

function scanFile(file, root) {
  const content = fs.readFileSync(file, 'utf8')
  const lines = content.split(/\r?\n/)
  const state = { blockEnd: null }
  const sites = []
  const excluded = []
  for (let index = 0; index < lines.length; index += 1) {
    const rawLine = lines[index]
    if (!rawLine.includes('/v2/')) {
      stripComments(rawLine, state)
      continue
    }
    const originalBlock = state.blockEnd
    const code = stripComments(rawLine, state)
    if (!code.includes('/v2/')) {
      excluded.push({
        file: path.relative(process.cwd(), file).replace(/\\/g, '/'),
        line: index + 1,
        reason: originalBlock || /^\s*(?:\*|\/\*|<!--)/.test(rawLine) ? 'comment' : 'inline-comment',
        raw: rawLine.trim(),
      })
      continue
    }
    const endpoint = extractEndpoint(code)
    if (!endpoint) continue
    sites.push({
      file: path.relative(process.cwd(), file).replace(/\\/g, '/'),
      line: index + 1,
      root: path.relative(process.cwd(), root).replace(/\\/g, '/'),
      httpMethod: inferMethod(code, lines, index + 1),
      legacyPath: endpoint,
      callStyle: inferCallStyle(code),
      domain: domainOf(endpoint),
      operationId: null,
      batch: null,
      status: '未开始',
    })
  }
  return { sites, excluded }
}

function main() {
  const options = parseArgs(process.argv.slice(2))
  if (options.roots.length === 0) {
    console.error('用法: scan-legacy-calls.mjs --roots <dir...> [--include-html] [--out <file>] [--fail-on-hit]')
    process.exit(2)
  }
  const config = loadConfig(options.config)
  const whitelist = new Set(config.whitelist ?? [])
  const files = []
  const skippedRoots = []
  for (const root of options.roots) {
    if (!fs.existsSync(root)) {
      skippedRoots.push(root)
      continue
    }
    walkFiles(root, options.includeHtml, options.includeDist, files)
  }
  const originHits = []
  if (options.includeOrigins) {
    for (const file of files) {
      const lines = fs.readFileSync(file, 'utf8').split(/\r?\n/)
      for (let index = 0; index < lines.length; index += 1) {
        const line = lines[index]
        const pattern = ORIGIN_PATTERNS.find((candidate) => candidate.test(line))
        if (!pattern) continue
        originHits.push({
          file: path.relative(process.cwd(), file).replace(/\\/g, '/'),
          line: index + 1,
          pattern: String(pattern),
          raw: line.trim().slice(0, 200),
        })
      }
    }
  }
  const allSites = []
  const allExcluded = []
  for (const file of files) {
    const root = options.roots.find((candidate) => path.resolve(file).startsWith(path.resolve(candidate))) ?? options.roots[0]
    const result = scanFile(file, root)
    for (const site of result.sites) {
      if (whitelist.has(`${site.file}:${site.line}`)) continue
      allSites.push(site)
    }
    allExcluded.push(...result.excluded)
  }
  allSites.sort((left, right) => left.file.localeCompare(right.file) || left.line - right.line)
  const byRoot = {}
  for (const site of allSites) {
    byRoot[site.root] = (byRoot[site.root] ?? 0) + 1
  }
  const report = {
    generatedAt: new Date().toISOString(),
    roots: options.roots,
    total: allSites.length,
    byRoot,
    excludedComments: allExcluded.length,
    originTotal: originHits.length,
    originHits,
    sites: allSites,
    excluded: allExcluded,
  }
  if (options.out) {
    const absolute = path.resolve(options.out)
    fs.mkdirSync(path.dirname(absolute), { recursive: true })
    fs.writeFileSync(absolute, `${JSON.stringify(report, null, 2)}\n`, 'utf8')
  }
  if (options.json) {
    process.stdout.write(`${JSON.stringify(report, null, 2)}\n`)
  } else {
    console.log(`有效调用点 ${report.total}；注释排除 ${report.excludedComments}`)
    for (const [root, count] of Object.entries(byRoot)) {
      console.log(`  ${root}: ${count}`)
    }
  }
  if (options.failOnHit && allSites.length + originHits.length > 0) {
    process.exit(1)
  }
}

main()