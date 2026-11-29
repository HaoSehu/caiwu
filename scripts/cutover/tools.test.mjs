import assert from 'node:assert/strict'
import { test } from 'node:test'

import {
  loadOperations,
  matchCall,
  normalizePath,
  paramsOf,
  pathShape,
  sourcePrefixOf,
} from './check-frontend-contract.mjs'

test('normalizePath strips /api/v1 and /v2 prefixes and keeps param names', () => {
  assert.equal(normalizePath('/api/v1/client/services/{id}/'), '/client/services/{id}')
  assert.equal(normalizePath('/v2/client/services/123'), '/client/services/123')
  assert.equal(normalizePath('/v2/site/notices?page=1'), '/site/notices')
})

test('normalizePath lowercases path and parameter names', () => {
  assert.equal(normalizePath('/API/v1/Admin/Users/{userId}'), '/admin/users/{userid}')
  assert.equal(normalizePath('/v2/Admin/Users/42'), '/admin/users/42')
})

test('sourcePrefixOf distinguishes legacy, v1 and other paths', () => {
  assert.equal(sourcePrefixOf('/v2/client/x'), 'legacy')
  assert.equal(sourcePrefixOf('/api/v2/client/x'), 'legacy')
  assert.equal(sourcePrefixOf('/api/v1/client/x'), 'v1')
  assert.equal(sourcePrefixOf('/client/x'), 'other')
})

test('pathShape and paramsOf keep parameter position but drop names', () => {
  assert.equal(pathShape('/admin/logs/{channel}'), '/admin/logs/{}')
  assert.deepEqual(paramsOf('/admin/logs/{channel}'), ['{channel}'])
  assert.notDeepEqual(paramsOf('/admin/logs/{id}'), paramsOf('/admin/logs/{channel}'))
})

test('loadOperations rejects a missing spec instead of passing silently', () => {
  assert.throws(() => loadOperations('./does-not-exist.yaml'), /契约文件不存在/)
})

test('matchCall returns a v1 hit for the same method and path shape', () => {
  const operations = [{
    operationId: 'clientGetService',
    method: 'GET',
    path: '/api/v1/client/services/{id}',
    normalized: '/client/services/{id}',
    xImplemented: true,
    scope: 'auth',
  }]
  const match = matchCall({ httpMethod: 'GET', legacyPath: '/api/v1/client/services/{id}' }, operations)
  assert.equal(match.result, 'hit')
  assert.equal(match.operation.operationId, 'clientGetService')
})

test('matchCall classifies a legacy path as legacyMatched, never as hit', () => {
  const operations = [{
    operationId: 'clientGetService',
    method: 'GET',
    path: '/api/v1/client/services/{id}',
    normalized: '/client/services/{id}',
    xImplemented: true,
    scope: 'auth',
  }]
  const match = matchCall({ httpMethod: 'GET', legacyPath: '/v2/client/services/{id}' }, operations)
  assert.equal(match.result, 'legacyMatched')
  assert.equal(match.operation.operationId, 'clientGetService')
  assert.equal(match.paramMismatch, false)
})

test('matchCall flags a method mismatch instead of guessing', () => {
  const operations = [{
    operationId: 'adminDeleteUser',
    method: 'DELETE',
    path: '/api/v1/admin/users/{id}',
    normalized: '/admin/users/{id}',
    xImplemented: true,
    scope: 'auth',
  }]
  const match = matchCall({ httpMethod: 'GET', legacyPath: '/v2/admin/users/{id}' }, operations)
  assert.equal(match.result, 'method-mismatch')
  assert.equal(match.operation, null)
})

test('matchCall flags a parameter-name mismatch (id vs channel)', () => {
  const operations = [{
    operationId: 'adminListLogs',
    method: 'GET',
    path: '/api/v1/admin/logs/{channel}',
    normalized: '/admin/logs/{channel}',
    xImplemented: true,
    scope: 'auth',
  }]
  const match = matchCall({ httpMethod: 'GET', legacyPath: '/v2/admin/logs/{id}' }, operations)
  assert.equal(match.result, 'paramMismatch')
  assert.equal(match.operation.operationId, 'adminListLogs')
  assert.equal(match.paramMismatch, true)
})