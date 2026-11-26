// ─── Dashboard ────────────────────────────────────────────────
import type { PagedListParams } from '../types';

/** 区间指标。金额一律**整数分**（Go 侧 `*_cents`），展示层按元格式化。 */
export interface DashboardPeriod {
  income_cents?: number;
  new_users?: number;
  new_invoices?: number;
}

export interface DashboardStats {
  /** 今日（服务端时区切分） */
  today?: DashboardPeriod;
  /** 昨日同口径数据，用于指标卡环比 */
  yesterday?: DashboardPeriod;
  /** 本月累计 */
  month?: DashboardPeriod;
  counts?: {
    active_services?: number;
    total_invoices?: number;
    total_users?: number;
  };
  /** 待办中心：需人工介入的处理项 */
  todos?: {
    unpaid_invoices?: number;
    open_tickets?: number;
    pending_verifications?: number;
    pending_withdrawals?: number;
  };
  /** 服务与资源概览 */
  services?: {
    total?: number;
    expiring_soon?: number;
  };
}

export interface MonthlyRevenue {
  month_label?: string;
  revenue_by_product?: Array<{
    label?: string;
    /** 整数分 */
    amount_cents?: number;
    count?: number;
  }>;
  daily_revenue?: Array<{
    date?: string;
    day?: number;
    /** 整数分 */
    amount_cents?: number;
    count?: number;
    /** 当日新增用户数，与收入同轴展示 */
    new_users?: number;
  }>;
}

// ─── Invoice ──────────────────────────────────────────────────
export interface InvoiceListParams extends PagedListParams {
  type?: string;
  status?: string | number;
  start_date?: string;
  end_date?: string;
}

export interface InvoiceRecord {
  id?: number | string;
  invoice_no?: string;
  order_no?: string;
  type?: string;
  type_label?: string;
  amount?: number | string;
  // 折扣分列：discount=优惠券减免，member_discount_amount=会员折扣
  discount?: number | string;
  member_discount_amount?: number | string;
  member_discount_snapshot?: Record<string, unknown> | null;
  config_pricing_snapshot?: Record<string, unknown> | null;
  coupon_code?: string;
  coupon_name?: string;
  /** 计费周期英文键（monthly / quarterly / semiannually / annually …），账单为空时后端已回落订单 */
  billing_cycle?: string;
  paid_amount?: number | string;
  status?: number | string;
  // 退款投影（唯一通道=退回余额；refund_status 为派生态 0/1/2）
  refund_amount?: number | string;
  refundable_amount?: number | string;
  refund_method?: string;
  refunded_at?: string | null;
  refund_status?: number;
  refund_status_label?: string;
  is_partially_refunded?: boolean;
  /** 退款到余额能力（唯一通道）：需账单有支付单、状态 PAID、可退额 > 0 */
  can_refund_to_balance?: boolean;
  /** 可退额（服务端累计口径的轻量近似，提交以服务端守卫为准） */
  refundable_amount_for_balance?: number | string;
  refunds?: Record<string, unknown>[];
  created_at?: string;
  paid_at?: string | null;
  /** 结束时间：已支付=支付完成时间；已取消=账单过期日期；已退款=退款时间；待支付为空 */
  finished_at?: string | null;
  due_date?: string | null;
  user?: Record<string, unknown>;
  order?: Record<string, unknown> | null;
  product?: Record<string, unknown> | null;
  product_display_name?: string;
  product_spec_display?: string;
  combined_display_name?: string;
  summary?: Record<string, unknown>;
  payment_summary?: Record<string, unknown>;
  scene?: Record<string, unknown>;
  payments?: Record<string, unknown>[];
  items?: Record<string, unknown>[];
  logs?: Record<string, unknown>[];
  [key: string]: unknown;
}

export interface InvoiceDetailResponse extends InvoiceRecord {
  invoice?: InvoiceRecord;
  payments?: Record<string, unknown>[];
  items?: Record<string, unknown>[];
  logs?: Record<string, unknown>[];
}

// ─── Order ────────────────────────────────────────────────────
export interface OrderListParams extends PagedListParams {
  type?: string;
  upgrade_kind?: string;
  status?: string | number;
  start_date?: string;
  end_date?: string;
}

export interface OrderRecord {
  id: number | string;
  order_no?: string;
  user_id?: number | string;
  user?: Record<string, unknown>;
  product_name?: string;
  product_full_path?: string;
  service?: Record<string, unknown> | null;
  service_snapshot?: Record<string, unknown> | null;
  type?: string;
  type_label?: string;
  upgrade_kind?: string;
  upgrade_kind_label?: string;
  upgrade_target_label?: string;
  upgrade_mode?: string;
  amount?: number | string;
  // 折扣分列：discount=优惠券减免，member_discount_amount=会员折扣
  discount?: number | string;
  member_discount_amount?: number | string;
  member_discount_snapshot?: Record<string, unknown> | null;
  coupon_code?: string;
  /** 已支付入账金额：订单页唯一金额口径，三页同源（优惠金额展示规范 §2.1） */
  paid_amount?: number | string;
  paid_at?: string | null;
  /** 计费周期英文键（monthly / quarterly / semiannually / annually …），由下单时的商品周期写入 */
  billing_cycle?: string;
  quantity?: number | string;
  status?: number | string;
  // 退款投影（订单侧与账单同值，由 TradeLifecycleService 同步写）
  refund_amount?: number | string;
  refunded_at?: string | null;
  refund_status?: number;
  invoice?: Record<string, unknown> | null;
  created_at?: string;
  /** 结束时间：已支付=支付完成时间；已取消=账单过期日期；已退款=退款时间；待支付为空 */
  finished_at?: string | null;
  [key: string]: unknown;
}

// ─── Finance Menu ─────────────────────────────────────────────
export interface RechargeListParams extends PagedListParams {
  status?: string | number;
  start_date?: string;
  end_date?: string;
}

export interface RechargeRecord {
  id: number | string;
  payment_no?: string;
  invoice_no?: string;
  invoice_id?: number | string | null;
  gateway?: string;
  gateway_label?: string;
  plugin_name?: string;
  channel_name?: string;
  trade_no?: string;
  user?: Record<string, unknown>;
  payment?: Record<string, unknown> | null;
  invoice?: Record<string, unknown> | null;
  order?: Record<string, unknown> | null;
  amount?: number | string;
  paid_amount?: number | string;
  status?: number | string;
  created_at?: string;
  paid_at?: string | null;
  /** 结束时间：已支付=支付完成时间；已取消=账单过期日期；已退款=退款时间；待支付为空 */
  finished_at?: string | null;
  [key: string]: unknown;
}

export interface NewCustomerSummaryParams {
  start_date: string;
  end_date: string;
}

export interface NewCustomerDailyRecord {
  date: string;
  new_customers?: number | string;
  new_orders?: number | string;
  completed_orders?: number | string;
  new_tickets?: number | string;
  ticket_replies?: number | string;
  cancel_requests?: number | string;
  [key: string]: unknown;
}

export interface NewCustomerDailySummary {
  summary?: Record<string, number | string>;
  list?: NewCustomerDailyRecord[];
}

// ─── Settings ─────────────────────────────────────────────────
export interface SettingItem {
  key: string;
  value: string | number | boolean | null;
  is_secret?: boolean;
  has_value?: boolean;
  masked_value?: string | number | boolean | null;
}

export interface NotificationTemplateItem {
  channel: 'email' | 'sms';
  code: string;
  name: string;
  description: string;
  audience: 'user' | 'admin';
  subject?: string | null;
  content: string;
  provider_template_id?: string;
  is_enabled?: boolean;
  variables: string[];
  provider_variables?: string[];
  setting_keys?: Record<string, string>;
  /** 被插件接管的字段（插件优先，管理端只读）：subject / content / provider_template_id */
  overridden_fields?: string[];
}

export type MessageAudience = 'customer' | 'admin';

export interface MessageSceneVariable {
  key: string;
  label: string;
}

export interface MessageSceneMetadata {
  code: string;
  name: string;
  description: string;
  channels: string[];
  variables: MessageSceneVariable[];
}

export interface MessageChannelConfiguration {
  enabled: boolean;
  channel_id?: number;
  channel_revision?: number;
  title?: string;
  body?: string;
  template_id?: string;
  variables?: string;
}

export interface MessageRecipientPolicy {
  mode: 'founder' | 'departments' | 'roles' | 'members';
  ids: number[];
}

export interface MessageRecipientGroup {
  id: string;
  name: string;
  kind: 'customer' | 'admin' | 'robot';
  enabled: boolean;
  recipients: MessageRecipientPolicy;
  configurations: Record<string, MessageChannelConfiguration>;
}

export interface MessageSceneRow {
  code: string;
  name: string;
  description: string;
  purpose: 'notification' | 'verification' | 'system';
  revision: number;
  metadata: Partial<Record<MessageAudience, MessageSceneMetadata>>;
  channels: Record<string, boolean>;
  /** 该场景实际挂载了模板、且未被插件锁定的渠道；不在其中的渠道无法发送，开关应禁用且不可操作 */
  sendable_channels: string[];
  /** 被插件能力锁定的渠道 => 锁定原因（如「当前短信插件不支持业务通知类消息」） */
  locked_channels: Record<string, string>;
  enabled: boolean;
}

export interface MessageSceneTemplateRef {
  channel: string;
  code: string;
  name: string;
  is_enabled: boolean;
}

export interface MessageSceneDetail {
  code: string;
  name: string;
  description: string;
  purpose: 'notification' | 'verification' | 'system';
  revisions: Partial<Record<MessageAudience, number>>;
  metadata: Partial<Record<MessageAudience, MessageSceneMetadata>>;
  groups: MessageRecipientGroup[];
  group_templates: Record<string, MessageRecipientGroup>;
  channel_options: Record<string, Array<{ id: number; name: string; available: boolean }>>;
  recipient_options: Record<string, Array<{ id: number; name: string }>>;
  templates: MessageSceneTemplateRef[];
}

export interface MessageSceneListResponse {
  data: MessageSceneRow[];
  audience: MessageAudience;
}

export interface NotificationTemplateTestSendPayload {
  channel: 'email' | 'sms';
  code: string;
  recipient: string;
}

export interface NotificationTemplateTestSendResult {
  recipient: string;
  status: 'success' | 'failed';
  message: string;
  error?: string | null;
}

export interface NotificationTemplateTestSendResponse {
  channel: 'email' | 'sms';
  code: string;
  template_name: string;
  status: 'success' | 'partial_failed' | 'failed';
  total: number;
  success_count: number;
  failed_count: number;
  results: NotificationTemplateTestSendResult[];
}

export interface ScheduleOverview {
  environment?: Record<string, unknown>;
  tasks?: Record<string, unknown>[];
  recent_logs?: Record<string, unknown>[];
}

export interface QueueJobListParams {
  queue: 'pending' | 'failed';
  page?: number;
  page_size?: number;
}

export interface QueueJobItem {
  id: number;
  kind: 'pending' | 'failed';
  queue?: string;
  display_name?: string;
  state?: string;
  attempts?: number;
  max_tries?: number | null;
  uuid?: string;
  available_at?: string | null;
  reserved_at?: string | null;
  created_at?: string | null;
  failed_at?: string | null;
  exception?: string | null;
}

// ─── Logs ─────────────────────────────────────────────────────
export interface LogListParams {
  page?: number;
  page_size?: number;
  include_summary?: boolean;
  keyword?: string;
  actor_keyword?: string;
  description_keyword?: string;
  ip_address?: string;
  start_date?: string;
  end_date?: string;
  level?: string;
  task_key?: string;
  method?: string;
  module?: string;
  user_type?: string;
  status?: string | number;
  phone?: string;
  email?: string;
  gateway?: string;
  gateway_key?: string;
  driver_key?: string;
  plugin_id?: string | number;
  trace_id?: string;
  action?: string;
  result_status?: string;
  actor_type?: string;
  subject_type?: string;
}

export interface PaginatedList<T extends Record<string, unknown> = Record<string, unknown>> {
  list?: T[];
  total?: number;
  page?: number;
  page_size?: number;
  summary?: Record<string, unknown>;
}

export interface LogCleanupPayload {
  type: string;
  keep_days: number;
  confirm_text?: string;
  /** true 只预览截止时间与待删行数，不执行删除 */
  dry_run?: boolean;
}

// ─── Content ──────────────────────────────────────────────────
export interface ContentListParams {
  content_type?: string;
  keyword?: string;
  category_id?: number | string;
  status?: number | string;
  is_pinned?: number | string;
  page?: number;
  page_size?: number;
}

export interface ContentCategoryRecord {
  id: number | string;
  name?: string;
  /** 内容类型（notice / help）。Go 的分类列表返回全部类型，前端按此本地筛选。 */
  kind?: string;
  slug?: string | null;
  description?: string | null;
  status?: number | string;
  sort_order?: number | string;
  articles_count?: number | string;
  [key: string]: unknown;
}

export interface ContentCategoryPayload {
  content_type: string;
  name: string;
  slug: string | null;
  description: string | null;
  status: number;
  sort_order: number;
}

export interface ContentArticleRecord {
  id: number | string;
  title?: string;
  category_id?: number | string | null;
  category_name?: string;
  content_category?: ContentCategoryRecord | null;
  slug?: string | null;
  summary?: string | null;
  excerpt?: string | null;
  content?: string;
  keywords?: string | null;
  status?: number | string;
  status_label?: string;
  is_pinned?: number | string;
  is_recommended?: number | string;
  cover_image?: string | null;
  sort_order?: number | string;
  publish_at?: string | null;
  view_count?: number | string;
  operator?: string | null;
  remark?: string | null;
  created_at?: string | null;
  updated_at?: string | null;
  [key: string]: unknown;
}

/**
 * 内容文章写入体：与 Go `internal/content/http.go` 的 `articleWriteRequest` 对齐。
 *
 * 差异要点（Go 侧用 `DisallowUnknownFields`，多一个字段就 422）：
 * - 内容类型键是 `kind`（notice / help），不是 `content_type`；
 * - 布尔字段是 boolean，不是 0/1；
 * - **没有** `status`：创建一律为草稿，上线走 `publish` 端点；
 * - **没有** `require_reread`：响应里是 `require_reread_at`。
 */
export interface ContentArticlePayload {
  kind: string;
  /** Go 侧是字符串 ID（十进制字符串，前端不得转 Number） */
  category_id: string | null;
  title: string;
  slug: string;
  summary: string | null;
  content: string;
  keywords: string | null;
  is_pinned: boolean;
  is_recommended: boolean;
  cover_image: string | null;
  sort_order: number;
  publish_at: string | null;
  operator: string | null;
  remark: string | null;
}

/** 内容文章状态：Go 的 `ArticleStatus` 是字符串枚举。 */
export type ContentArticleStatus = 'draft' | 'published' | 'offline';

// ─── Media ────────────────────────────────────────────────────
export interface MediaFileRecord {
  id?: number | string;
  filename?: string;
  url?: string;
  path?: string;
  mime_type?: string;
  type?: string;
  size?: number;
  group?: string;
  created_at?: string;
  width?: number;
  height?: number;
  /** 当前所在存储区（渠道 slug，如 local/ftp/qiniu）；旧数据可能缺失 */
  disk?: string;
  [key: string]: unknown;
}

/** 可用媒体存储区（GET /v2/admin/media-storage-drivers 返回的 data.drivers 元素） */
export interface MediaStorageDriver {
  slug?: string;
  name?: string;
  [key: string]: unknown;
}

/** 转存进度快照（GET /v2/admin/media-migrations/{batchId}） */
export interface MediaMigrationProgress {
  id?: number | string;
  direction?: string;
  driver?: string;
  delete_source?: boolean;
  status?: string;
  total?: number;
  done?: number;
  failed?: number;
  skipped?: number;
  failures?: Array<{ media_file_id?: number | string; stage?: string; message?: string }>;
  started_at?: string;
  finished_at?: string | null;
  error?: string | null;
  [key: string]: unknown;
}

export interface MediaReindexResult {
  created?: number;
  skipped?: number;
  total?: number;
  unrecognized?: string[];
}

// ─── Site Hero ────────────────────────────────────────────────
export interface HomeHeroSlide {
  rail_title?: string;
  title?: string;
  desc?: string;
  primary_text?: string;
  primary_path?: string;
  secondary_text?: string;
  secondary_path?: string;
  video?: string;
  [key: string]: unknown;
}

export interface HomeHeroFeature {
  kicker?: string;
  title?: string;
  desc?: string;
  path?: string;
  [key: string]: unknown;
}

export interface HomeHeroPayload {
  slides?: HomeHeroSlide[];
  features?: HomeHeroFeature[];
  defaults?: {
    slides?: HomeHeroSlide[];
    features?: HomeHeroFeature[];
  };
  options?: {
    shape?: string[];
    ribbon_type?: string[];
    videos?: MediaFileRecord[];
  };
  [key: string]: unknown;
}

// ─── Spec Catalog ─────────────────────────────────────────────
export interface ProductBindingRecord {
  product_id?: number;
  display_name?: string;
  product_display_name?: string;
  custom_display_name?: string;
  cpu_memory_display?: string;
  cpu_memory_slug_display?: string;
  product_spec_display?: string;
  combined_display_name?: string;
  category_full_name?: string;
  primary_price?: {
    cycle?: string;
    amount?: string;
  };
  status?: number;
  /**
   * 商品所属产品类型标识（来自一级分组的 service_type_code），可选。
   * 仅当从产品绑定树派生时填充（如流量包分组），其它消费方可忽略。
   */
  product_type?: string;
  first_product_group_id?: number | null;
  first_product_group_name?: string | null;
  second_product_group_id?: number | null;
  second_product_group_name?: string | null;
  third_product_group_id?: number | null;
  third_product_group_name?: string | null;
  effective_product_group_id?: number;
  effective_product_group_level?: number;
}

export interface CouponProductGroupListParams {
  page?: number;
  page_size?: number;
  keyword?: string;
  status?: number | string;
}

export interface CouponProductGroupChildrenParams extends CouponProductGroupListParams {
  level: 1 | 2;
}

export interface CouponProductGroupProductsParams extends CouponProductGroupListParams {
  level: 1 | 2 | 3;
}

export interface CouponProductGroupRecord {
  id: number;
  node_key?: string;
  node_type?: string;
  name?: string;
  label?: string;
  parent_id?: number | null;
  parent_level?: number | null;
  level: 1 | 2 | 3;
  service_type_code?: string;
  service_type_label?: string;
  first_product_group_id?: number | null;
  first_product_group_name?: string | null;
  second_product_group_id?: number | null;
  second_product_group_name?: string | null;
  third_product_group_id?: number | null;
  third_product_group_name?: string | null;
  effective_product_group_id?: number | null;
  effective_product_group_level?: number | null;
  group_path?: string;
  children_count?: number;
  products_count?: number;
  direct_products_count?: number;
  has_children?: boolean;
  has_products?: boolean;
  status?: number;
  sort_order?: number;
}

export interface CouponProductRecord extends ProductBindingRecord {
  id: number;
  product_id: number;
  node_type?: 'product';
  label?: string;
  leaf?: boolean;
  disabled?: boolean;
  name?: string;
  product_type?: string;
  service_type_code?: string;
  service_type_label?: string;
  group_path?: string;
  effective_product_group_full_name?: string;
  updated_at?: string | null;
}

export interface InstanceSpecRecord {
  id: string | number;
  value?: string;
  text?: string;
  name?: string;
  alias?: string;
  status?: string;
  sort_order?: number;
  bindings?: ProductBindingRecord[];
  binding_ids?: number[];
  [key: string]: unknown;
}

export interface CpuModelRecord {
  id: string | number;
  value?: string;
  name?: string;
  base_frequency?: string;
  turbo_frequency?: string;
  sort_order?: number;
  bindings?: ProductBindingRecord[];
  binding_ids?: number[];
  [key: string]: unknown;
}

export interface CpuModelGroupRecord {
  id: string | number;
  value?: string;
  name?: string;
  sort_order?: number;
  model_count?: number;
  models?: CpuModelRecord[];
  [key: string]: unknown;
}

// ─── Coupon ───────────────────────────────────────────────────
export interface CouponListParams {
  keyword?: string;
  status?: string | number;
  discount_type?: string;
  discount_scope?: string;
  distribution_type?: string;
  page?: number;
  page_size?: number;
}

export interface CouponRecord {
  id: number | string;
  name?: string;
  description?: string | null;
  remark?: string | null;
  distribution_type?: string;
  distribution_type_label?: string;
  coupon_campaign_name?: string | null;
  discount_scope?: string;
  discount_scope_label?: string;
  discount_type?: string;
  discount_type_label?: string;
  discount_value?: number | string;
  discount_value_raw?: number | string;
  discount_label?: string;
  min_amount?: number | string;
  min_amount_raw?: number | string;
  max_discount_amount?: number | string | null;
  max_discount_amount_raw?: number | string | null;
  billing_cycles?: string[];
  billing_cycle_text?: string;
  product_ids?: number[];
  product_scope_text?: string;
  requires_product_ids?: number[];
  first_order_only?: boolean | number;
  only_old_client?: boolean | number;
  is_discount?: boolean | number;
  user_ids?: number[];
  used_count?: number | string;
  total_usage_limit?: number | string | null;
  per_user_limit?: number | string | null;
  remaining_stock?: number | string | null;
  status?: number | string;
  display_status?: string;
  display_status_label?: string;
  display_status_reason?: string;
  validity_text?: string;
  starts_at?: string | null;
  expires_at?: string | null;
  sort_order?: number | string;
  can_update?: boolean;
  can_delete?: boolean;
  lock_reason?: string | null;
  locked_fields?: string[];
  delete_reason?: string | null;
  updated_at?: string;
  [key: string]: unknown;
}

export interface CouponPayload {
  name: string;
  description: string | null;
  distribution_type: string;
  discount_scope: string;
  discount_type: string;
  discount_value: number;
  min_amount: number;
  max_discount_amount: number | null;
  billing_cycles: string[];
  product_ids: number[];
  requires_product_ids: number[];
  first_order_only: boolean;
  only_old_client: boolean;
  is_discount: boolean;
  user_ids: number[];
  total_usage_limit: number | null;
  per_user_limit: number | null;
  status: number;
  sort_order: number;
  starts_at: string | null;
  expires_at: string | null;
  remark: string | null;
}

export interface CouponCampaignListParams {
  keyword?: string;
  status?: string | number;
  page?: number;
  page_size?: number;
}

export interface CouponCampaignRecord {
  id: number | string;
  name?: string;
  description?: string | null;
  remark?: string | null;
  weekdays?: number[];
  trigger_time?: string;
  schedule_text?: string;
  next_run_at?: string | null;
  issue_quantity?: number | string;
  valid_duration_hours?: number | string | null;
  discount_type?: string;
  discount_type_label?: string;
  discount_scope?: string;
  discount_scope_label?: string;
  discount_value?: number | string;
  discount_value_raw?: number | string;
  discount_label?: string;
  min_amount?: number | string;
  min_amount_raw?: number | string;
  max_discount_amount?: number | string | null;
  max_discount_amount_raw?: number | string | null;
  billing_cycles?: string[];
  billing_cycle_text?: string;
  product_ids?: number[];
  product_scope_text?: string;
  requires_product_ids?: number[];
  first_order_only?: boolean | number;
  only_old_client?: boolean | number;
  is_discount?: boolean | number;
  per_user_limit?: number | string | null;
  status?: number | string;
  display_status?: string;
  display_status_label?: string;
  last_dispatched_at?: string | null;
  last_coupon_name?: string | null;
  last_coupon_code?: string | null;
  generated_coupon_count?: number | string;
  sort_order?: number | string;
  can_update?: boolean;
  can_delete?: boolean;
  lock_reason?: string | null;
  updated_at?: string;
  [key: string]: unknown;
}

export interface CouponCampaignPayload {
  name: string;
  description: string | null;
  weekdays: number[];
  trigger_time: string | null;
  issue_quantity: number;
  valid_duration_hours: number | null;
  discount_type: string;
  discount_scope: string;
  discount_value: number;
  min_amount: number;
  max_discount_amount: number | null;
  billing_cycles: string[];
  product_ids: number[];
  requires_product_ids: number[];
  first_order_only: boolean;
  only_old_client: boolean;
  is_discount: boolean;
  per_user_limit: number | null;
  status: number;
  sort_order: number;
  remark: string | null;
}

// ─── Referral ─────────────────────────────────────────────────
export interface ReferralListParams {
  keyword?: string;
  status?: string | number;
  page?: number;
  page_size?: number;
}

export interface ReferralOverview {
  summary?: Record<string, unknown>;
  top_referrers?: Array<Record<string, unknown>>;
}

export interface ReferralRewardRecord {
  id: number | string;
  referrer?: Record<string, unknown> | null;
  referred_user?: Record<string, unknown> | null;
  order?: Record<string, unknown> | null;
  product?: Record<string, unknown> | null;
  order_amount?: number | string;
  reward_rate?: number | string;
  reward_amount?: number | string;
  status?: number | string;
  rewarded_at?: string | null;
  available_at?: string | null;
  released_at?: string | null;
  remark?: string | null;
  [key: string]: unknown;
}

export interface ReferralWithdrawalRecord {
  id: number | string;
  user?: Record<string, unknown> | null;
  amount?: number | string;
  method?: string;
  account_name?: string | null;
  account_no?: string | null;
  status?: number | string;
  /** 打款流水号：仅「已打款」有值 */
  payment_no?: string | null;
  paid_at?: string | null;
  operator?: string | null;
  remark?: string | null;
  created_at?: string | null;
  processed_at?: string | null;
  [key: string]: unknown;
}

export interface ReferralWithdrawalPayload {
  remark?: string;
}

// ─── Ticket ───────────────────────────────────────────────────
export interface TicketListParams {
  keyword?: string;
  status?: string | number;
  priority?: string | number;
  department?: string;
  page?: number;
  page_size?: number;
}

export interface TicketRecord {
  id: number | string;
  subject?: string;
  status?: number | string;
  priority?: number | string;
  department?: string;
  content?: string;
  attachments?: TicketAttachment[];
  attachment_urls?: Array<string | TicketAttachment>;
  user_id?: number | string;
  user?: Record<string, unknown>;
  assignee?: Record<string, unknown>;
  updated_at?: string;
  created_at?: string;
}

export interface TicketAttachment {
  id?: number | string;
  name?: string;
  path?: string;
  url?: string | null;
  deleted?: boolean;
  type?: string;
  [key: string]: unknown;
}

export interface TicketReply {
  id: number | string;
  ticket_id?: number | string;
  user_id?: number | string;
  content?: string;
  is_staff?: boolean | number;
  sender_name?: string;
  attachments?: TicketAttachment[];
  attachment_urls?: Array<string | TicketAttachment>;
  recalled?: boolean;
  recalled_at?: string | null;
  quote?: {
    id?: number | string;
    sender_name?: string;
    content?: string;
    recalled?: boolean;
  } | null;
  created_at?: string;
}

export interface TicketDetail extends TicketRecord {
  content?: string;
  close_reason?: string | null;
  close_reason_label?: string | null;
  service_id?: number | string | null;
  assignee_id?: number | string | null;
  service?: {
    id?: number | string;
    name?: string;
    display_name?: string;
    product_name?: string;
    expires_at?: string;
    connection?: {
      dedicated_ip?: string;
      internal_ip?: string;
      username?: string;
      password?: string;
      has_password?: boolean;
      port?: number | string;
    };
    specs?: Array<{ label?: string; name?: string; value?: unknown; text?: unknown }>;
    [key: string]: unknown;
  } | null;
  replies?: TicketReply[];
}

export interface TicketAdminUser {
  id: number | string;
  username?: string;
  nickname?: string;
  email?: string;
}

// ─── Verification ─────────────────────────────────────────────
export interface VerificationListParams {
  keyword?: string;
  verification_status?: number | string;
  is_verified?: number | string;
  page?: number;
  page_size?: number;
}

export interface VerificationRecord {
  id: number | string;
  display_name?: string;
  email?: string;
  phone?: string;
  real_name?: string;
  id_card?: string;
  id_card_masked?: string;
  verification_status?: number | string;
  verification_message?: string;
  verification_certify_id?: string;
  verification_method_label?: string;
  verification_type_label?: string;
  document_type_label?: string;
  identity_region_label?: string;
  created_at?: string;
  updated_at?: string;
  verified_at?: string;
  submitted_at?: string;
}

// ─── Member Level ─────────────────────────────────────────────
export interface MemberLevelRecord {
  id: number | string;
  name?: string;
  status?: number | string;
  remark?: string | null;
  created_at?: string | null;
  updated_at?: string | null;
  [key: string]: unknown;
}

export interface MemberLevelPayload {
  name: string;
  status: number;
  remark: string | null;
}

// ─── Promotion Ambassador ─────────────────────────────────────────────
export interface PromotionAmbassadorRecord {
  id: number | string;
  name?: string;
  reward_rate?: number | string;
  renewal_reward_rate?: number | string;
  status?: number | string;
  remark?: string | null;
  created_at?: string | null;
  updated_at?: string | null;
  [key: string]: unknown;
}

export interface PromotionAmbassadorPayload {
  name: string;
  reward_rate: number;
  renewal_reward_rate: number;
  status: number;
  remark: string | null;
}

/** 等级 × 营销组 折扣矩阵中的单条规则 */
export interface MemberLevelGroupDiscountRule {
  /** 1=百分比（折后保留，90=九折） 2=固定金额减免 */
  discount_type: 1 | 2 | number;
  discount_value: number | string;
}

/** 等级折扣矩阵编辑页一次拉齐的数据 */
export interface MemberLevelGroupDiscountMatrix {
  member_level: {
    id: number | string;
    name?: string;
    status?: number | string;
  };
  groups: Array<{
    id: number | string;
    name: string;
    sort_order?: number | string;
    product_count?: number | null;
    discount: MemberLevelGroupDiscountRule | null;
  }>;
}

export interface MarketingProductGroupRecord {
  id: number | string;
  name: string;
  sort_order?: number | string;
  product_count?: number | null;
  product_ids?: Array<number | string>;
  created_at?: string | null;
  updated_at?: string | null;
}

export interface MarketingProductGroupPayload {
  name: string;
  sort_order?: number;
}
