import { ACCOUNT_TRANSACTION_EVENT_MAP, getStatusLabel } from '@caiwu/shared/statusConfig';
import type { PrimaryTableCol } from 'tdesign-vue-next';

import type { ServiceLedgerEntry } from '@/domains/finance/serviceLedger';

export const securityColumns: PrimaryTableCol[] = [
  { colKey: 'direction_label', title: '方向' },
  { colKey: 'protocol_label', title: '协议' },
  { colKey: 'port', title: '端口' },
  { colKey: 'ip', title: '来源' },
  { colKey: 'description', title: '说明' },
  // P-13：列宽统一用 rem 字符串（数字会被 TDesign 当 px，与全站令牌体系不一致）
  { colKey: 'operation', title: '操作', width: '6rem' },
];

export const natColumns: PrimaryTableCol[] = [
  { colKey: 'name', title: '名称' },
  { colKey: 'external_address', title: '公网地址' },
  { colKey: 'internal_port', title: '内网端口' },
  { colKey: 'protocol_label', title: '协议' },
  // P-13：列宽统一用 rem 字符串（数字会被 TDesign 当 px，与全站令牌体系不一致）
  { colKey: 'operation', title: '操作', width: '6rem' },
];

export const logColumns: PrimaryTableCol[] = [
  { colKey: 'created_at', title: '操作时间', minWidth: '10rem' },
  { colKey: 'action_label', title: '操作' },
  { colKey: 'summary', title: '操作详情', minWidth: '18rem' },
  { colKey: 'actor_name', title: '操作人' },
  { colKey: 'ip_address', title: 'IP 地址' },
];

export const financeColumns: PrimaryTableCol[] = [
  { colKey: 'createdAt', title: '发生时间', minWidth: '10rem' },
  { colKey: 'event_type', title: '账单类型', minWidth: '8rem' },
  { colKey: 'amount', title: '金额', minWidth: '7rem', align: 'right' },
  { colKey: 'summary', title: '说明', minWidth: '16rem' },
  { colKey: 'invoice_no', title: '关联账单', minWidth: '10rem' },
];

/** 入账绿、出账红；金额为 0 的行按普通文本（服务流水不应出现 0，但别把它染成绿色）。 */
export function resolveFinanceTagTheme(entry: ServiceLedgerEntry) {
  if (entry.changeCents > 0) return 'success';
  if (entry.changeCents < 0) return 'danger';
  return 'default';
}

export function resolveFinanceEventLabel(eventType: unknown) {
  const normalized = String(eventType || '').trim();
  return normalized ? getStatusLabel(ACCOUNT_TRANSACTION_EVENT_MAP, normalized) : '';
}

/**
 * 标签文案：优先用事件类型的中文名；后端新增了本地映射表还没有的事件时退化成原始类型，
 * 不能显示成「未知」——那会把一条正常流水说成脏数据。
 */
export function resolveFinanceBusinessLabel(entry: ServiceLedgerEntry) {
  const eventType = String(entry.eventType || '').trim();
  if (!eventType) return '--';
  const label = resolveFinanceEventLabel(eventType);
  return label === '未知' ? eventType : label;
}
