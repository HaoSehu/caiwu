#!/usr/bin/env node
import { spawnSync } from 'node:child_process'
import fs from 'node:fs'
import path from 'node:path'
import process from 'node:process'

const root = process.cwd()
const tmp = path.join(root, 'frontend-admin-v4', '.tmp')
fs.mkdirSync(tmp, { recursive: true })

const result = spawnSync(
  process.execPath,
  ['old_backend/scripts/build_frontends.mjs', '--target=admin'],
  {
    cwd: root,
    stdio: 'inherit',
    env: { ...process.env, TEMP: tmp, TMP: tmp },
  },
)

if (result.error) {
  console.error(result.error.message)
  process.exit(1)
}
process.exit(result.status ?? 1)