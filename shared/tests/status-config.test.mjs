/**
 * 台账事件类型映射一致性测试（shared/statusConfig.ts 的 FINANCE_LEDGER_EVENT_MAP）
 * 运行: node --experimental-strip-types ./tests/status-config.test.mjs
 *
 * 该映射的键集必须与后端 App\Constants\FinanceLedgerEventType::labels() 一一对应：
 * 后端定义了而这里缺失的事件，流水页会退化成「未知」，且会遮蔽后端下发的 display.badge。
 * 本测试只钉住「已登记的键 + 方向语义」，不复制后端全部文案（文案由后端下发为准）。
 */
import assert from 'node:assert/strict'

import { ACCOUNT_TRANSACTION_EVENT_MAP } from '../statusConfig.ts'

// 1. 短信按量扣费：方向必须是支出（out），否则流水页把它渲染成入账
{
  const entry = ACCOUNT_TRANSACTION_EVENT_MAP.sms_fee

  assert.ok(entry, 'ACCOUNT_TRANSACTION_EVENT_MAP 缺少 sms_fee，短信扣费会显示为「未知」')
  assert.equal(entry.direction, 'out', 'sms_fee 是扣款，方向必须为 out')
  assert.equal(entry.label, '短信费用', 'sms_fee 文案必须与后端 FinanceLedgerEventType::labels() 一致')
  assert.equal(entry.tagType, 'danger', '扣款类沿用 danger 标签样式')
}

// 2. 既有事件不受影响：抽查两条代表项，防止整块被误改
{
  assert.equal(ACCOUNT_TRANSACTION_EVENT_MAP.invoice_payment.direction, 'out')
  assert.equal(ACCOUNT_TRANSACTION_EVENT_MAP.invoice_refund.direction, 'in')
  assert.equal(ACCOUNT_TRANSACTION_EVENT_MAP.verification_fee.direction, 'out')
}

console.log('statusConfig: sms_fee 映射校验通过')
