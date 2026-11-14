/**
 * ============================================================
 *  IDC 财务系统 —— 全局状态颜色 & 映射配置
 * ============================================================
 *  多个前端共用此文件
 *  引入方式：import { ORDER_STATUS_MAP, getStatusLabel, ... } from '@caiwu/shared/statusConfig'
 *  注意：ORDER_STATUS / PAYMENT_STATUS 等「原始值枚举」已降级为本文件内部常量，
 *  不再对外导出；调用方一律通过对应的 *_MAP 与 getStatusLabel/getStatusTagType 取值。
 *
 *  颜色体系说明：
 *  ┌──────────┬────────────┬───────────────────────────────┐
 *  │  语义     │  色值       │  用途                          │
 *  ├──────────┼────────────┼───────────────────────────────┤
 *  │ warning  │ #E6A23C    │ 待支付/待付款 — 需要行动        │
 *  │ blue     │ #409EFF    │ 已支付/已付款 — 流程中          │
 *  │ primary  │ #409EFF    │ 开通中 — 处理中(带呼吸动画)     │
 *  │ success  │ #67C23A    │ 运行中/已完成 — 正向完结        │
 *  │ info     │ #909399    │ 已关闭/已删除 — 终态            │
 *  │ danger   │ #F56C6C    │ 已退款 — 资金逆向              │
 *  │ purple   │ #8B5CF6    │ 已冻结/已暂停 — 异常锁定        │
 *  └──────────┴────────────┴───────────────────────────────┘
 *
 *  tagType 字段为 UI 框架无关的语义值，各前端自行映射到组件属性：
 *  - TDesign 端：通过 toTagTypeMap() 直接用作 t-tag theme；purple 需 StatusTag 附加自定义 class
 * ============================================================
 */

export interface StatusConfig {
  label: string;
  color?: string;
  tagType?: string;
  pulse?: boolean;
  direction?: string;
  [key: string]: unknown;
}

export type StatusMap = Record<string | number, StatusConfig>;

/**
 * 访问器参数类型。调用方常持有来自 props、接口或局部字面量的宽松映射，
 * 而这些函数只做运行时查表并对缺失项返回兜底配置，因此入参保持宽松。
 */
type StatusMapInput = Record<string | number, unknown>;

// ===================== 颜色常量 =====================

const STATUS_COLORS: Record<string, string> = {
  warning: "#E6A23C", // 待支付
  blue: "#409EFF", // 已支付 / 开通中
  success: "#67C23A", // 运行中 / 已完成
  info: "#909399", // 已关闭 / 已删除
  danger: "#F56C6C", // 已退款
  purple: "#8B5CF6", // 已冻结 / 已暂停
};

// ===================== 购买状态（历史订单状态） =====================
// 4 态：待支付 / 已支付 / 已取消 / 已退款。

const ORDER_STATUS: Record<string, number> = {
  PENDING: 0, // 待支付
  PAID: 1, // 已支付
  CANCELLED: 4, // 已取消
  REFUNDED: 5, // 已退款
};

export const ORDER_STATUS_MAP: StatusMap = {
  [ORDER_STATUS.PENDING]: {
    label: "待支付",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [ORDER_STATUS.PAID]: {
    label: "已支付",
    color: STATUS_COLORS.blue,
    tagType: "primary",
  },
  [ORDER_STATUS.CANCELLED]: {
    label: "已取消",
    color: STATUS_COLORS.info,
    tagType: "info",
  },
  [ORDER_STATUS.REFUNDED]: {
    label: "已退款",
    color: STATUS_COLORS.danger,
    tagType: "danger",
  },
};

// 订单状态筛选选项（4 态）
export const ORDER_STATUS_FILTER_OPTIONS: Array<{
  value: string | number;
  label: string;
}> = [
  { value: ORDER_STATUS.PENDING, label: "待支付" },
  { value: ORDER_STATUS.PAID, label: "已支付" },
  { value: ORDER_STATUS.CANCELLED, label: "已取消" },
  { value: ORDER_STATUS.REFUNDED, label: "已退款" },
];

// 购买类型（历史订单类型）
export const ORDER_TYPE_MAP: Record<string, string> = {
  new: "新购",
  renew: "续费",
  upgrade: "附加配置",
};

// 账单类型
export const INVOICE_TYPE_MAP: Record<string, string> = {
  new: "新购",
  normal: "新购",
  renew: "续费",
  recharge: "充值",
  upgrade: "附加配置",
  deduction: "扣款",
  refund: "退款",
  referral_credit: "推荐奖励账单",
  manual: "手工账单",
};

// ===================== 账单/发票状态 =====================
// 库内 4 态：待支付 / 已支付 / 已取消 / 已退款，与订单同构；
// PARTIAL_PAID(2) 为后端派生展示态（0 < paid_amount < amount），不落库。

export const INVOICE_STATUS: Record<string, number> = {
  UNPAID: 0, // 待支付
  PAID: 1, // 已支付
  PARTIAL_PAID: 2, // 部分已付（派生展示态，不落库）
  CANCELLED: 4, // 已取消
  REFUNDED: 5, // 已退款
};

export const INVOICE_STATUS_MAP: StatusMap = {
  [INVOICE_STATUS.UNPAID]: {
    label: "待支付",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [INVOICE_STATUS.PAID]: {
    label: "已支付",
    color: STATUS_COLORS.blue,
    tagType: "primary",
  },
  [INVOICE_STATUS.PARTIAL_PAID]: {
    label: "部分已付",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [INVOICE_STATUS.CANCELLED]: {
    label: "已取消",
    color: STATUS_COLORS.info,
    tagType: "info",
  },
  [INVOICE_STATUS.REFUNDED]: {
    label: "已退款",
    color: STATUS_COLORS.danger,
    tagType: "danger",
  },
};

// ===================== 退款状态（派生态，不落库） =====================
// 后端 RefundStatus 派生：NONE/PARTIAL/FULL。部分退款时账单/订单仍 PAID，
// 前端用独立 danger 标签展示，不占用 status 槽位（值域铁律 0/1/4/5）。

export const REFUND_STATUS: Record<string, number> = {
  NONE: 0, // 未退款
  PARTIAL: 1, // 部分退款
  FULL: 2, // 已全额退款
};


// ===================== 第三方支付状态 =====================
// 4 态：待支付 / 已支付 / 已取消 / 已退款，与订单同构。

const PAYMENT_STATUS: Record<string, number> = {
  PENDING: 0, // 待支付
  SUCCESS: 1, // 已支付
  CANCELLED: 4, // 已取消
  REFUNDED: 5, // 已退款
};

export const PAYMENT_STATUS_MAP: StatusMap = {
  [PAYMENT_STATUS.PENDING]: {
    label: "待支付",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [PAYMENT_STATUS.SUCCESS]: {
    label: "已支付",
    color: STATUS_COLORS.blue,
    tagType: "primary",
  },
  [PAYMENT_STATUS.CANCELLED]: {
    label: "已取消",
    color: STATUS_COLORS.info,
    tagType: "info",
  },
  [PAYMENT_STATUS.REFUNDED]: {
    label: "已退款",
    color: STATUS_COLORS.danger,
    tagType: "danger",
  },
};

// ===================== 补录线下收款方式 =====================
// 管理员补录账单/订单时登记系统外收款渠道；仅作审计记录：
// Payment.gateway 固定为 manual，此值写入 Payment.callback_raw.payment_gateway，不影响对账口径。

export const MANUAL_PAYMENT_METHOD_MAP: StatusMap = {
  bank_transfer: { label: "银行转账" },
  cash: { label: "现金" },
  alipay: { label: "支付宝" },
  wechat: { label: "微信" },
  other: { label: "其他" },
};

// ===================== 服务/产品实例状态 =====================
// 五态：开通中 / 运行中 / 已暂停 / 已删除 / 异常。
// 生命周期：到期不再单独成态——到期暂停归"已暂停"(suspended_reason=expired)，
// 宽限期后归"已删除"；上游 fraud/未知非空状态归"异常"。

export const SERVICE_STATUS: Record<string, number> = {
  PENDING: 0, // 开通中
  ACTIVE: 1, // 运行中
  SUSPENDED: 2, // 已暂停
  TERMINATED: 3, // 已删除
  ABNORMAL: 4, // 异常
};

export const SERVICE_STATUS_MAP: StatusMap = {
  [SERVICE_STATUS.PENDING]: {
    label: "开通中",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [SERVICE_STATUS.ACTIVE]: {
    label: "运行中",
    color: STATUS_COLORS.success,
    tagType: "success",
  },
  [SERVICE_STATUS.SUSPENDED]: {
    label: "已暂停",
    color: STATUS_COLORS.purple,
    tagType: "purple",
  },
  [SERVICE_STATUS.TERMINATED]: {
    label: "已删除",
    color: STATUS_COLORS.info,
    tagType: "info",
  },
  [SERVICE_STATUS.ABNORMAL]: {
    label: "异常",
    color: STATUS_COLORS.danger,
    tagType: "danger",
  },
};

// ===================== 工单状态 =====================

const TICKET_STATUS: Record<string, number> = {
  OPEN: 0, // 开启（待处理）
  USER_REPLY: 1, // 客户回复
  STAFF_REPLY: 2, // 员工回复
  CLOSED: 3, // 已关闭
};

export const TICKET_STATUS_MAP: StatusMap = {
  [TICKET_STATUS.OPEN]: {
    label: "开启",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [TICKET_STATUS.USER_REPLY]: {
    // 待处理类语义色统一为 warning（docs/DESIGN.md §4.2），与管理端、控制台口径一致
    label: "客户回复",
    color: STATUS_COLORS.warning,
    tagType: "warning",
  },
  [TICKET_STATUS.STAFF_REPLY]: {
    label: "员工回复",
    color: STATUS_COLORS.success,
    tagType: "success",
  },
  [TICKET_STATUS.CLOSED]: {
    label: "已关闭",
    color: STATUS_COLORS.info,
    tagType: "info",
  },
};

// ===================== 邮件/通知状态 =====================

// ===================== 佣金奖励状态 =====================

const REWARD_STATUS: Record<string, number> = {
  FROZEN: 0, // 冻结中
  RELEASED: 1, // 已释放
  REVOKED: 2, // 已撤销
};

export const REWARD_STATUS_MAP: StatusMap = {
  [REWARD_STATUS.FROZEN]: {
    label: "冻结中",
    color: STATUS_COLORS.purple,
    tagType: "purple",
  },
  [REWARD_STATUS.RELEASED]: {
    label: "已释放",
    color: STATUS_COLORS.success,
    tagType: "success",
  },
  [REWARD_STATUS.REVOKED]: {
    label: "已回退",
    color: STATUS_COLORS.info,
    tagType: "info",
  },
};

// ===================== 交易流水类型 =====================

// 键集与文案必须与后端 App\Constants\FinanceLedgerEventType::labels() 一一对应，
// 后端定义了而这里缺失的事件在流水页会退化成「未知」，且会遮蔽后端下发的 display.badge。
const FINANCE_LEDGER_EVENT_MAP: StatusMap = {
  invoice_payment: { label: "账单支付", tagType: "danger", direction: "out" },
  invoice_refund: { label: "账单退款", tagType: "success", direction: "in" },
  recharge: { label: "充值到账", tagType: "success", direction: "in" },
  manual_recharge: { label: "手动充值", tagType: "success", direction: "in" },
  manual_deduction: { label: "手动扣款", tagType: "danger", direction: "out" },
  referral_credit_cash: { label: "奖励转余额", tagType: "success", direction: "in" },
  system_adjustment: { label: "系统调账", tagType: "info", direction: "in" },
  verification_fee: { label: "实名认证费用", tagType: "danger", direction: "out" },
  // 短信按量扣费：资源包不足时从余额扣的部分；购买资源包走 invoice_payment，不在此条。
  sms_fee: { label: "短信费用", tagType: "danger", direction: "out" },
  // 文案与方向对齐后端 FinanceLedgerEventType::labels()/direction()：
  // 存量校准由财务内核切换与账本重建补记，开户初始余额由管理员建号写入，两者都是正向入账。
  calibration: { label: "存量校准", tagType: "info", direction: "in" },
  initial_balance: { label: "开户初始余额", tagType: "success", direction: "in" },
};

// ===================== 交易流水类型 =====================
export const ACCOUNT_TRANSACTION_EVENT_MAP: StatusMap = {
  ...FINANCE_LEDGER_EVENT_MAP,
  consume: { label: "消费", tagType: "danger", direction: "out" },
  refund: { label: "退款", tagType: "success", direction: "in" },
  adjust: { label: "调账", tagType: "info", direction: "in" },
  reward_frozen: { label: "奖励冻结", tagType: "warning", direction: "in" },
  reward_released: { label: "奖励释放", tagType: "success", direction: "in" },
  // 文案与后端 FinanceLedgerEventType::labels() 对齐（后端为「奖励反转」）
  reward_reversed: { label: "奖励反转", tagType: "danger", direction: "out" },
  withdraw_apply: { label: "提现申请", tagType: "warning", direction: "out" },
  withdraw_approved: {
    label: "提现通过",
    tagType: "success",
    direction: "out",
  },
  withdraw_rejected: { label: "提现驳回", tagType: "danger", direction: "in" },
  referral_withdraw_approved: {
    label: "提现通过",
    tagType: "success",
    direction: "out",
  },
};

// ===================== 推荐提现状态 =====================
// 值域与文案必须与后端 App\Models\ReferralWithdrawal::STATUS_LABELS 一致：
// 0 待处理 / 1 已通过 / 2 已拒绝 / 3 已打款 / 4 打款失败（失败时金额已退回可提余额）。
// 缺失映射会让用户端把 3/4 直接显示成裸数字。
export const WITHDRAWAL_STATUS_MAP: StatusMap = {
  0: { label: "待处理", color: STATUS_COLORS.warning, tagType: "warning" },
  1: { label: "已通过", color: STATUS_COLORS.success, tagType: "success" },
  2: { label: "已拒绝", color: STATUS_COLORS.danger, tagType: "danger" },
  3: { label: "已打款", color: STATUS_COLORS.success, tagType: "success" },
  4: { label: "打款失败", color: STATUS_COLORS.danger, tagType: "danger" },
};

// ===================== 通用工具函数 =====================

/**
 * 获取状态配置项
 * @param {object} statusMap - 状态映射对象（如 ORDER_STATUS_MAP）
 * @param {number|string} status - 状态值
 * @returns {{ label: string, color: string, tagType: string, pulse?: boolean }}
 */
export function getStatusConfig(
  statusMap: StatusMapInput,
  status: string | number,
): StatusConfig {
  return (
    (statusMap[status] as StatusConfig | undefined) || {
      label: "未知",
      color: STATUS_COLORS.info,
      tagType: "info",
    }
  );
}

/**
 * 获取状态标签文本
 */
export function getStatusLabel(
  statusMap: StatusMapInput,
  status: string | number,
): string {
  return getStatusConfig(statusMap, status).label;
}

/**
 * 获取 tagType 语义值
 */
export function getStatusTagType(
  statusMap: StatusMapInput,
  status: string | number,
): string {
  return getStatusConfig(statusMap, status).tagType as string;
}

// ===================== TDesign 适配函数 =====================

// TDesign Tag 支持的 theme 取值
const VALID_TD_THEMES = new Set([
  "primary",
  "success",
  "warning",
  "danger",
  "default",
]);

/**
 * 将通用 tagType 转为 TDesign t-tag 可接受的 theme
 * - 空字符串 / info / purple 等非 TDesign 语义值统一回落为 'default'（灰）
 * - primary/success/warning/danger/default 原样返回
 * 管理端与本仓库的 shared StatusTag 都通过本函数映射，避免各自维护一份表。
 */
export function resolveTdTagTheme(tagType: string): string {
  if (!tagType) {
    return "default";
  }

  return VALID_TD_THEMES.has(tagType) ? tagType : "default";
}

// ===================== 通用转换函数 =====================

/**
 * 将状态映射转换为选择器选项数组
 * @param {object} statusMap - 状态映射对象
 * @param {boolean} includeAll - 是否包含"全部"选项
 * @returns {Array<{ label: string, value: number|string }>}
 */
export function toSelectOptions(
  statusMap: StatusMapInput,
  includeAll = true,
): Array<{ label: string; value: string | number }> {
  const options: Array<{ label: string; value: string | number }> =
    Object.entries(statusMap).map(([value, config]) => ({
      label: (config as StatusConfig).label,
      value: isNaN(Number(value)) ? value : Number(value),
    }));
  if (includeAll) {
    options.unshift({ label: "全部", value: "" });
  }
  return options;
}

/**
 * 生成 { 0: '待付款', 1: '已付款', ... } 扁平映射
 */
export function toLabelMap(statusMap: StatusMapInput): Record<string, string> {
  const map: Record<string, string> = {};
  for (const [key, config] of Object.entries(statusMap)) {
    map[key] = (config as StatusConfig).label;
  }
  return map;
}

/**
 * 生成 { 0: 'warning', 1: 'success', ... } 的 tagType 映射
 */
export function toTagTypeMap(
  statusMap: StatusMapInput,
): Record<string, string> {
  const map: Record<string, string> = {};
  for (const [key, config] of Object.entries(statusMap)) {
    map[key] = (config as StatusConfig).tagType as string;
  }
  return map;
}
