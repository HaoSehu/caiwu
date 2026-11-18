-- billing 域建表：订单 / 账单 / 支付 / 充值 / 优惠券 / 账户流水
--
-- 取证来源（唯一结构真源）：
--   backend/database/schema/mysql-schema.sql
--     account_transactions:11 / coupon_campaigns:374 / coupons:414 / invoice_items:932
--     invoices:953 / orders:1359 / payment_callbacks:1427 / payments:1457
--     recharge_records:1654 / user_coupons:2778
-- 设计依据：docs/SCHEMA-DESIGN.md §3、docs/DOMAIN-MODEL.md §2.2、
--           docs/design/p1/BILLING-LIFECYCLE.md §2.3/§3.3/§9.2、docs/TABLE-MAP.md
--
-- 硬规则落实：
--   ① 金额一律 BIGINT 分（`*_cents`）；本文件无任何 DECIMAL/FLOAT 金额列。
--   ② 表名加域前缀，映射见 TABLE-MAP.md。旧 `orders` → `billing_orders`。
--   ③ 外键仅限域内；users/products/services/plugins 属其他域，只存 ID 不建 FK。
--   ④ 本域**无加密列**：已逐表核对旧库 10 张表的列名（grep encrypt/secret/token/
--      password 零命中），billing 不持有凭据或密钥。支付网关密钥、插件配置等
--      加密存储点属 plugin/upstream 域（`*_encrypted` / `configuration_encrypted`
--      / `secret_json`），终态载体为 `platform_secrets`（design/p1/ENCRYPTED-SECRETS.md）。
--      若后续在此域新增凭据列，必须命名 `*_encrypted`、注释标「加密存储」并指向
--      platform_secrets 方案；解密失败必须 fail-fast（P0 R-23）。
--   ⑤ 不写触发器（旧库实测无 SUPER 权限，见 000001 注释）。
--   ⑥ 软删只在旧库有时保留：仅 `billing_coupons` 有 `deleted_at`；
--      交易四表（orders/invoices/payments/invoice_items）不做软删
--      （SCHEMA-DESIGN §0 原则 7）。
--   ⑦ 无外键的被引用域孤儿行由应用层 + ETL 校验，不在本迁移兜底。
--   ⑧ 枚举类 CHECK 一律写成 `BINARY col IN (...)`：utf8mb4_unicode_ci 下
--      `'Flagged'` 与 `'flagged'` 相等，不加 BINARY 时大小写变体会绕过约束
--      （实测 8.0.29 可插入）。BINARY 不影响 NULL 语义（NULL 仍视为通过）。
--      **例外**：黑名单（`col NOT IN (...)`）必须保持大小写不敏感，加 BINARY 会
--      反向削弱约束（实测 'BALANCE' 可绕过 payments 边界）；见 ck_payment_gateway。
--   ⑨ 索引与唯一约束按旧库逐一保留（列序不变），每个 KEY 的 COMMENT 写明原索引名，
--      唯一键的原名写在相邻注释里。因列改名（due_date→due_at、trade_no→
--      gateway_trade_no、is_verified→signature_ok、payload_json→raw_payload）
--      或设计定稿而调整的，就地注明差异；旧库跨域 FK 的伴生索引一律保留为
--      普通 KEY（如 orders_product_id_idx、invoices_trace_id_idx），
--      域内 FK 也显式声明索引，便于 ETL 逐索引比对。
--
-- 金额口径（ETL 必读，违反必致账实不符）：
--   invoices.amount 在旧库是**折后应付价**，新 `amount_cents` 是**目录价**。
--   必须 gross-up：amount_cents = old.amount + old.discount + old.member_discount_amount；
--   payable_cents = old.amount。见 MIGRATION-MAP.md:74（B-1）与 review-P1-1 §3.8(a)。
--   `ck_invoice_amounts` 是兜底，不是换算器——换算错误会在这里报出来。
--   旧 invoices.type 的 `normal`（实测 749 行）必须归一为 `new`，否则违反
--   `ck_invoice_type`（MIGRATION-MAP.md:74，红队 P1 H3）。
--
-- 与 SCHEMA-DESIGN §3 的差异（逐条给证据，全部为「不丢旧库数据 / ETL 可执行」）：
--   1. `billing_orders`：采用设计的 `product_snapshot` 聚合列承载旧 7 个快照列
--      （product_spec / product_type / config / config_pricing / coupon /
--       member_discount / service），但**保留**旧库的金额与审计列
--      （discount/paid/refund/billing_cycle/quantity/coupon_id/user_coupon_id/
--       coupon_code/projection_type/remark/operator/trace_id）。
--      理由：DOMAIN-MODEL §2.2.1 说订单金额列「降级为快照」，不等于可以丢弃；
--      R-30 的退款判定依赖订单与账单的绑定痕迹。设计只给最小列集，不是丢弃依据。
--   2. `billing_invoices`：保留旧库的 `product_spec_snapshot` / `product_type_snapshot`
--      与退款血缘四列（refund_cents / refund_method / refund_trace_id / refunded_at）。
--      理由：review-P1-1 §3.8(b) 明确指出旧红字冲抵血缘无处安放；
--      finance_refunds 只有金额与原因，不含 method/trace，丢了无法回溯。
--   3. `billing_payments`：保留旧库插件快照列（plugin_id/plugin_key/plugin_name/
--      option_key/option_name）——DOMAIN-MODEL §2.2.5 要求「卸载插件后仍可追溯」；
--      `gateway_key` 改为可空、宽度 120，`gateway_trade_no` 宽度 128。
--      理由：旧库 gateway_key 声明 120 且历史行为空（PaymentChannelLabel.php:20-25
--      「这批历史行的 gateway_key 保持为空」），trade_no 声明 128；
--      按设计的 32/64 会让 ETL 截断或直接失败。CHECK 仍拦住 balance/manual/free。
--   4. 优惠券 `discount_value` 是**多态列**（fixed/override 存金额，percentage 存
--      折扣率 90=9 折），拆为 `discount_value_cents` + `discount_percent_bp`
--      （1 bp = 0.01%）。依据 CouponNormalizer.php:225,241。
--   5. `billing_invoices` 额外保留 `idx_fulfillment_pending`（R-25 超时扫描）
--      与 `idx_service_cycle_refund`（BILLING-LIFECYCLE §9.2 要求）。
--   6. `billing_account_transactions`：MIGRATION-MAP:53 判 REDESIGN（并入 finance 台账），
--      但去重裁决未完成。本批按 TABLE-MAP 保留独立表供 ETL 原样落库，
--      写入侧按 append-only 使用；去重后由后续迁移清理。
--
-- ETL 列改名对照（旧名 → 新名；除此之外没有隐藏的丢列）：
--   account_transactions : change_amount→change_cents, balance_after→balance_after_cents
--   coupon_campaigns     : discount_value→discount_value_cents / discount_percent_bp,
--                          min_amount→min_amount_cents,
--                          max_discount_amount→max_discount_amount_cents
--   coupons              : 同上四项
--   invoice_items        : unit_price→unit_price_cents,
--                          discount_amount→discount_amount_cents,
--                          line_amount→line_amount_cents
--   invoices             : amount→amount_cents（且需 gross-up）, discount→discount_cents,
--                          member_discount_amount→member_discount_cents,
--                          paid_amount→paid_cents, due_date(DATE)→due_at(DATETIME(3)),
--                          refund_amount→refund_cents
--   orders               : amount→amount_cents, discount→discount_cents,
--                          member_discount_amount→member_discount_cents,
--                          paid_amount→paid_cents, refund_amount→refund_cents,
--                          7 个 *_snapshot → product_snapshot（打包，见差异 1）
--   payment_callbacks    : payload_json→raw_payload, is_verified→signature_ok
--   payments             : trade_no→gateway_trade_no, amount→amount_cents
--   recharge_records     : amount→amount_cents
--   全表通用             : operator→operator_name（语义不变，仅避免与 SQL 保留字混淆）

-- ─────────────────────────────────────────────────────────────
-- 1. 发券活动（coupons 的反向 FK 在 §3 补）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_coupon_campaigns (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name                  VARCHAR(120) NOT NULL,
  description           VARCHAR(255) NULL,
  weekdays              JSON NULL COMMENT '生效星期集合',
  trigger_time          VARCHAR(8) NOT NULL COMMENT '触发时刻 HH:MM[:SS]',
  issue_quantity        INT UNSIGNED NOT NULL DEFAULT 1,
  valid_duration_hours  INT UNSIGNED NULL,
  discount_scope        VARCHAR(20) NOT NULL DEFAULT 'first_month'
                        COMMENT 'first_month/recurring/renew',
  discount_type         VARCHAR(20) NOT NULL COMMENT 'fixed/percentage/override',
  discount_value_cents  BIGINT NOT NULL DEFAULT 0
                        COMMENT 'fixed/override 的减免额（分）；percentage 时恒为 0',
  discount_percent_bp   INT UNSIGNED NULL
                        COMMENT 'percentage 的折扣率，基点（旧 90.00 → 9000）',
  min_amount_cents      BIGINT NOT NULL DEFAULT 0 COMMENT '使用门槛（分）',
  max_discount_amount_cents BIGINT NULL COMMENT '最高优惠封顶（分）',
  billing_cycles        JSON NULL,
  product_ids           JSON NULL,
  requires_product_ids  JSON NULL
                        COMMENT '前置持有条件：须持有任一指定产品的运行中服务',
  first_order_only      TINYINT(1) NOT NULL DEFAULT 0,
  only_old_client       TINYINT UNSIGNED NOT NULL DEFAULT 0
                        COMMENT '1=仅已有成交订单的用户；与首单券互斥',
  is_discount           TINYINT UNSIGNED NOT NULL DEFAULT 1
                        COMMENT '与会员折扣叠加：1=可叠加 0=互斥',
  per_user_limit        INT UNSIGNED NULL,
  status                TINYINT NOT NULL DEFAULT 1 COMMENT '0=禁用 1=启用',
  sort_order            INT UNSIGNED NOT NULL DEFAULT 0,
  last_dispatched_at    DATETIME(3) NULL,
  last_coupon_id        BIGINT UNSIGNED NULL COMMENT '最近一次发放的券 ID',
  remark                VARCHAR(255) NULL,
  operator_name         VARCHAR(100) NULL COMMENT '旧列名 operator，语义不变',
  trace_id              VARCHAR(64) NULL,
  created_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                        ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_status_sort (status, sort_order)
    COMMENT '原索引 coupon_campaigns_status_sort_idx',
  KEY idx_trigger_status (trigger_time, status)
    COMMENT '原索引 coupon_campaigns_trigger_status_idx',
  KEY idx_last_coupon (last_coupon_id)
    COMMENT '原索引 idx_stage2_coupon_campaigns_last_coupon_id',
  CONSTRAINT ck_campaign_status CHECK (status IN (0, 1)),
  CONSTRAINT ck_campaign_discount_type CHECK (BINARY discount_type IN ('fixed','percentage','override')),
  CONSTRAINT ck_campaign_discount_value CHECK (
    (discount_type = 'percentage' AND discount_value_cents = 0
       AND discount_percent_bp IS NOT NULL)
    OR (discount_type <> 'percentage' AND discount_percent_bp IS NULL
       AND discount_value_cents >= 0)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='发券活动：按星期与触发时刻周期性向会员发券';

-- ─────────────────────────────────────────────────────────────
-- 2. 优惠券主体（保留 deleted_at：旧 coupons 确有软删列）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_coupons (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  coupon_campaign_id    BIGINT UNSIGNED NULL,
  name                  VARCHAR(120) NOT NULL,
  code                  VARCHAR(50) NOT NULL,
  description           VARCHAR(255) NULL,
  distribution_type     VARCHAR(20) NOT NULL DEFAULT 'public' COMMENT 'public/private',
  discount_scope        VARCHAR(20) NOT NULL DEFAULT 'first_month'
                        COMMENT 'first_month/recurring/renew',
  discount_type         VARCHAR(20) NOT NULL COMMENT 'fixed/percentage/override',
  discount_value_cents  BIGINT NOT NULL DEFAULT 0
                        COMMENT 'fixed/override 的减免额（分）；percentage 时恒为 0',
  discount_percent_bp   INT UNSIGNED NULL
                        COMMENT 'percentage 的折扣率，基点（旧 90.00 → 9000）',
  min_amount_cents      BIGINT NOT NULL DEFAULT 0,
  max_discount_amount_cents BIGINT NULL,
  billing_cycles        JSON NULL,
  product_ids           JSON NULL,
  requires_product_ids  JSON NULL,
  first_order_only      TINYINT(1) NOT NULL DEFAULT 0,
  only_old_client       TINYINT UNSIGNED NOT NULL DEFAULT 0,
  is_discount           TINYINT UNSIGNED NOT NULL DEFAULT 1,
  total_usage_limit     INT UNSIGNED NULL,
  per_user_limit        INT UNSIGNED NULL,
  used_count            INT UNSIGNED NOT NULL DEFAULT 0,
  status                TINYINT NOT NULL DEFAULT 1 COMMENT '0=禁用 1=启用',
  sort_order            INT UNSIGNED NOT NULL DEFAULT 0,
  starts_at             DATETIME(3) NULL,
  expires_at            DATETIME(3) NULL,
  remark                VARCHAR(255) NULL,
  operator_name         VARCHAR(100) NULL COMMENT '旧列名 operator',
  trace_id              VARCHAR(64) NULL,
  created_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                        ON UPDATE CURRENT_TIMESTAMP(3),
  deleted_at            DATETIME(3) NULL COMMENT '软删；旧库已存在，保留',
  PRIMARY KEY (id),
  -- 旧唯一键 coupons_code_unique
  UNIQUE KEY uk_code (code),
  KEY idx_campaign_status (coupon_campaign_id, status)
    COMMENT '原索引 coupons_campaign_status_idx',
  KEY idx_status_sort (status, sort_order)
    COMMENT '原索引 coupons_status_sort_idx',
  KEY idx_status_expires (status, expires_at)
    COMMENT '原索引 coupons_status_expires_idx',
  KEY idx_deleted_status (deleted_at, status)
    COMMENT '原索引 coupons_deleted_status_idx',
  CONSTRAINT fk_coupon_campaign FOREIGN KEY (coupon_campaign_id)
    REFERENCES billing_coupon_campaigns (id) ON DELETE SET NULL,
  CONSTRAINT ck_coupon_status CHECK (status IN (0, 1)),
  CONSTRAINT ck_coupon_discount_type CHECK (BINARY discount_type IN ('fixed','percentage','override')),
  CONSTRAINT ck_coupon_discount_value CHECK (
    (discount_type = 'percentage' AND discount_value_cents = 0
       AND discount_percent_bp IS NOT NULL)
    OR (discount_type <> 'percentage' AND discount_percent_bp IS NULL
       AND discount_value_cents >= 0)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='优惠券主体：发放方式、门槛面额、适用范围与领取使用上限';

-- 反向 FK：活动指向「最近发出的券」。旧库是循环引用（dump 靠关闭 FK 检查导入），
-- 这里先建两表再补约束，保证 up.sql 顺序可执行。
ALTER TABLE billing_coupon_campaigns
  ADD CONSTRAINT fk_campaign_last_coupon FOREIGN KEY (last_coupon_id)
    REFERENCES billing_coupons (id) ON DELETE SET NULL;

-- ─────────────────────────────────────────────────────────────
-- 3. 用户持券
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_user_coupons (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  uid            VARCHAR(32) NULL COMMENT '对外券实例号',
  coupon_id      BIGINT UNSIGNED NOT NULL,
  user_id        BIGINT UNSIGNED NOT NULL COMMENT 'identity 域，不建 FK',
  receive_type   VARCHAR(20) NOT NULL DEFAULT 'claim'
                 COMMENT 'claim=手动领取 grant=系统直发',
  status         TINYINT NOT NULL DEFAULT 1 COMMENT '1=持有 2=已使用 3=已回收',
  claimed_at     DATETIME(3) NULL,
  used_at        DATETIME(3) NULL,
  revoked_at     DATETIME(3) NULL,
  reserved_until DATETIME(3) NULL COMMENT '下单占用截止时间',
  granted_at     DATETIME(3) NULL,
  last_used_at   DATETIME(3) NULL,
  remark         VARCHAR(255) NULL,
  operator_name  VARCHAR(100) NULL COMMENT '旧列名 operator',
  trace_id       VARCHAR(64) NULL,
  created_at     DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at     DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                 ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧唯一键 user_coupons_coupon_user_unique / user_coupons_uid_unique
  UNIQUE KEY uk_coupon_user (coupon_id, user_id),
  UNIQUE KEY uk_uid (uid),
  KEY idx_user_status (user_id, status)
    COMMENT '原索引 user_coupons_user_status_idx',
  KEY idx_coupon_status (coupon_id, status)
    COMMENT '原索引 user_coupons_coupon_status_idx',
  CONSTRAINT fk_user_coupon_coupon FOREIGN KEY (coupon_id)
    REFERENCES billing_coupons (id) ON DELETE RESTRICT,
  CONSTRAINT ck_user_coupon_status CHECK (status IN (1, 2, 3))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='用户持券：领取方式、持有/使用/回收状态与占用时间';

-- ─────────────────────────────────────────────────────────────
-- 4. 订单（购买契约；金额列为创建时快照，不参与资金还原）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_orders (
  id                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  order_no            VARCHAR(40) NOT NULL,
  user_id             BIGINT UNSIGNED NOT NULL COMMENT 'identity 域，不建 FK',
  product_id          BIGINT UNSIGNED NULL COMMENT 'catalog 域，不建 FK',
  -- 设计的聚合快照：ETL 把旧 product_spec_snapshot / product_type_snapshot /
  -- config_snapshot / config_pricing_snapshot / coupon_snapshot /
  -- member_discount_snapshot / service_snapshot 打包写入；全空时写 '{}'。
  product_snapshot    JSON NOT NULL COMMENT '下单时商品/配置/优惠/服务快照（聚合）',
  provision_plan_json JSON NULL COMMENT '下单冻结的履约计划（option/上游商品/主机名等）',
  type                VARCHAR(20) NOT NULL COMMENT 'new/renew/upgrade/downgrade',
  status              VARCHAR(16) NOT NULL DEFAULT 'pending'
                      COMMENT 'pending/paid/cancelled/refunded（旧 0/1/4/5）',
  currency            CHAR(3) NOT NULL DEFAULT 'CNY',
  amount_cents        BIGINT NOT NULL COMMENT '订单应收金额快照（分）',
  discount_cents      BIGINT NOT NULL DEFAULT 0 COMMENT '优惠券减免（分）',
  member_discount_cents BIGINT NOT NULL DEFAULT 0 COMMENT '会员折扣减免（分）',
  paid_cents          BIGINT NOT NULL DEFAULT 0 COMMENT '已支付入账（分，快照）',
  refund_cents        BIGINT NOT NULL DEFAULT 0 COMMENT '累计已退款（分，快照）',
  billing_cycle       VARCHAR(20) NULL
                      COMMENT 'monthly/quarterly/semiannually/annually/biennially/triennially/onetime',
  quantity            INT UNSIGNED NOT NULL DEFAULT 1,
  coupon_id           BIGINT UNSIGNED NULL COMMENT '券模板 ID 快照',
  user_coupon_id      BIGINT UNSIGNED NULL,
  coupon_code         VARCHAR(50) NULL,
  -- B-4：旧 orders 表**没有** requires_refund 列；权威列在 billing_invoices。
  service_id          BIGINT UNSIGNED NULL COMMENT 'provisioning 域，不建 FK',
  projection_type     VARCHAR(32) NOT NULL DEFAULT 'provisioning'
                      COMMENT '内部投影类型：provisioning=开通投影',
  paid_at             DATETIME(3) NULL,
  refunded_at         DATETIME(3) NULL COMMENT '最近一次退款标记时间',
  cancelled_at        DATETIME(3) NULL,
  remark              VARCHAR(255) NULL,
  operator_name       VARCHAR(50) NULL COMMENT '旧列名 operator',
  trace_id            VARCHAR(64) NULL,
  created_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                      ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧唯一键 orders_order_no_unique
  UNIQUE KEY uk_order_no (order_no),
  KEY idx_user_status (user_id, status, id)
    COMMENT '原索引 orders_user_status_id_idx',
  KEY idx_status_type_created (status, type, created_at, id)
    COMMENT '原索引 orders_status_type_created_at_idx',
  KEY idx_service_status (service_id, status, id)
    COMMENT '原索引 orders_service_status_id_idx',
  KEY idx_coupon (coupon_id) COMMENT '原索引 orders_coupon_id_idx',
  KEY idx_user_coupon (user_coupon_id) COMMENT '原索引 orders_user_coupon_id_idx',
  KEY idx_product (product_id) COMMENT '原索引 orders_product_id_idx',
  KEY idx_created (created_at) COMMENT '原索引 orders_created_at_idx',
  KEY idx_paid_at (paid_at)
    COMMENT '新增：按支付时间对账（旧库无此索引）',
  KEY idx_trace (trace_id) COMMENT '原索引 orders_trace_id_idx',
  KEY idx_projection_type (projection_type)
    COMMENT '原索引 orders_projection_type_idx',
  CONSTRAINT fk_order_coupon FOREIGN KEY (coupon_id)
    REFERENCES billing_coupons (id) ON DELETE SET NULL,
  CONSTRAINT fk_order_user_coupon FOREIGN KEY (user_coupon_id)
    REFERENCES billing_user_coupons (id) ON DELETE SET NULL,
  CONSTRAINT ck_order_status CHECK (BINARY status IN ('pending','paid','cancelled','refunded')),
  CONSTRAINT ck_order_type CHECK (BINARY type IN ('new','renew','upgrade','downgrade'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='订单 = 购买契约（不参与资金还原）';

-- ─────────────────────────────────────────────────────────────
-- 5. 账单（结算凭证；billing 域唯一资金真源）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_invoices (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  invoice_no            VARCHAR(40) NOT NULL,
  user_id               BIGINT UNSIGNED NOT NULL COMMENT 'identity 域，不建 FK',
  order_id              BIGINT UNSIGNED NULL,
  origin_invoice_id     BIGINT UNSIGNED NULL COMMENT '红字冲抵的原账单（负数账单专用）',
  product_id            BIGINT UNSIGNED NULL COMMENT 'catalog 域，不建 FK',
  product_spec_snapshot VARCHAR(255) NULL COMMENT '账单生成时商品规格展示快照',
  product_type_snapshot VARCHAR(100) NULL COMMENT '账单生成时商品类型快照',
  service_id            BIGINT UNSIGNED NULL COMMENT 'provisioning 域，不建 FK',
  type                  VARCHAR(24) NOT NULL
                        COMMENT 'new/renew/recharge/upgrade/deduction/refund/referral_credit/manual；ETL 须把旧 normal 归一为 new',
  status                VARCHAR(16) NOT NULL DEFAULT 'unpaid'
                        COMMENT 'unpaid/paid/cancelled/refunded（partially_paid 为派生，不落库）',
  currency              CHAR(3) NOT NULL DEFAULT 'CNY',
  billing_cycle         VARCHAR(30) NULL COMMENT 'monthly/quarterly/annually/onetime 等',
  quantity              INT UNSIGNED NOT NULL DEFAULT 1,
  amount_cents          BIGINT NOT NULL COMMENT '目录价（分）；ETL 须 gross-up',
  discount_cents        BIGINT NOT NULL DEFAULT 0 COMMENT '券减免（分）',
  member_discount_cents BIGINT NOT NULL DEFAULT 0 COMMENT '会员折扣减免（分）',
  payable_cents         BIGINT NOT NULL COMMENT '应付 = amount - discount - member_discount',
  paid_cents            BIGINT NOT NULL DEFAULT 0 COMMENT '已付投影（分）',
  coupon_id             BIGINT UNSIGNED NULL COMMENT '券模板 ID 快照',
  user_coupon_id        BIGINT UNSIGNED NULL,
  coupon_code           VARCHAR(100) NULL,
  config_snapshot       JSON NULL COMMENT '下单配置快照',
  config_pricing_snapshot JSON NULL COMMENT '配置项计价快照',
  coupon_snapshot       JSON NULL COMMENT '优惠券使用快照',
  member_discount_snapshot JSON NULL COMMENT '会员折扣命中快照',
  due_at                DATETIME(3) NULL COMMENT '付款期限（旧 due_date DATE）',
  paid_at               DATETIME(3) NULL,
  cancelled_at          DATETIME(3) NULL,
  -- 履约待办（R-25 / BILLING-LIFECYCLE §2.3）：与 requires_refund_state 正交，不可合并
  fulfillment_pending    TINYINT(1) NOT NULL DEFAULT 0 COMMENT '1=已付款但开通未完成',
  fulfillment_pending_at DATETIME(3) NULL COMMENT '供超时扫描',
  fulfillment_cleared_at DATETIME(3) NULL,
  -- B-4：requires_refund 权威列在 invoices（旧库 41 行 =1）。
  -- M2 定稿：flag 是「曾被打标」的审计痕迹，置 1 后不复位；
  -- 当前是否待处理由 requires_refund_state 表达（续费阻断用 state='flagged'）。
  requires_refund        TINYINT(1) NOT NULL DEFAULT 0 COMMENT '曾被打标（审计痕迹）',
  requires_refund_state  VARCHAR(16) NOT NULL DEFAULT 'none'
                         COMMENT 'none/flagged/in_progress/resolved/offset/cleared',
  requires_refund_at     DATETIME(3) NULL,
  requires_refund_cleared_at DATETIME(3) NULL,
  requires_refund_note   VARCHAR(500) NOT NULL DEFAULT ''
                         COMMENT '处理依据（退款单号/红字账单号）',
  -- 退款血缘（旧库四列；review-P1-1 §3.8(b) 要求保留，finance_refunds 不含 method/trace）
  refund_cents           BIGINT NOT NULL DEFAULT 0
                         COMMENT '累计已退款（分）；旧 invoices.refund_amount',
  refund_method          VARCHAR(32) NULL COMMENT '退款方式',
  refund_trace_id        VARCHAR(64) NULL COMMENT '退款链路追踪号',
  refunded_at            DATETIME(3) NULL,
  remark                VARCHAR(255) NULL,
  operator_name         VARCHAR(50) NULL COMMENT '旧列名 operator',
  trace_id              VARCHAR(64) NULL,
  created_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                        ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧唯一键 invoices_invoice_no_unique
  UNIQUE KEY uk_invoice_no (invoice_no),
  KEY idx_user_status (user_id, status, id)
    COMMENT '原索引 invoices_user_status_id_idx',
  KEY idx_order (order_id) COMMENT '原索引 invoices_order_id_idx',
  KEY idx_type_status (type, status)
    COMMENT '新增：admin 列表按类型+状态筛选（SCHEMA-DESIGN §5）',
  KEY idx_due (due_at, status)
    COMMENT '原索引 invoices_status_due_date_index，**列序有意反转**为 (due_at,status)：查询是 due_at < now() AND status=?，反转后最左列可走范围扫描（SCHEMA-DESIGN §5）',
  KEY idx_status_paid_at (status, paid_at)
    COMMENT '原索引 invoices_status_paid_at_idx',
  KEY idx_trace (trace_id) COMMENT '原索引 invoices_trace_id_idx',
  KEY idx_product (product_id) COMMENT '原索引 invoices_product_id_idx',
  KEY idx_user_status_created (user_id, status, created_at)
    COMMENT '原索引 invoices_user_status_created_idx',
  KEY idx_origin (origin_invoice_id)
    COMMENT '原索引 invoices_origin_invoice_id_foreign',
  KEY idx_coupon (coupon_id) COMMENT '原索引 idx_stage2_invoices_coupon_id',
  KEY idx_user_coupon (user_coupon_id)
    COMMENT '原索引 fk_invoices_user_coupon_id',
  KEY idx_created (created_at) COMMENT '原索引 invoices_created_at_idx',
  KEY idx_requires_refund (requires_refund_state, created_at)
    COMMENT '运营筛选待退款单（按状态；SCHEMA-DESIGN §5）',
  KEY idx_requires_refund_flag (requires_refund, id)
    COMMENT '旧库 invoices_requires_refund_idx 口径（布尔筛选，兼容期保留）',
  KEY idx_service_cycle_refund (service_id, type, billing_cycle, requires_refund_state)
    COMMENT '续费阻断判据（BILLING-LIFECYCLE §3.3/§9.2，新增）',
  KEY idx_fulfillment_pending (fulfillment_pending, fulfillment_pending_at)
    COMMENT '原索引 invoices_fulfillment_pending_idx（R-25 超时扫描）',
  KEY idx_service_status (service_id, status, id)
    COMMENT '原索引 invoices_service_status_id_idx',
  -- 旧库另有 invoices_service_id_idx (service_id) /*!80000 INVISIBLE */：
  -- 它是 idx_service_status 的最左前缀，MySQL 前缀可复用，故不再重复建。
  CONSTRAINT fk_invoice_order FOREIGN KEY (order_id)
    REFERENCES billing_orders (id) ON DELETE SET NULL,
  -- 旧库是 ON DELETE SET NULL，这里改 RESTRICT：MySQL 8.0 明确拒绝
  -- 「CHECK 引用的列同时参与 FK 的 referential action」（error 3823，已实测）。
  -- ck_origin_invoice 是 SCHEMA-DESIGN §3.2 的定稿约束（红字账单必须挂原单），
  -- 优先级高于一个永不触发的级联动作——账单本就不做软删/物理删。
  CONSTRAINT fk_invoice_origin FOREIGN KEY (origin_invoice_id)
    REFERENCES billing_invoices (id) ON DELETE RESTRICT,
  CONSTRAINT fk_invoice_coupon FOREIGN KEY (coupon_id)
    REFERENCES billing_coupons (id) ON DELETE SET NULL,
  CONSTRAINT fk_invoice_user_coupon FOREIGN KEY (user_coupon_id)
    REFERENCES billing_user_coupons (id) ON DELETE SET NULL,
  -- M2：flag 与 state 必须同向；flag 一旦置 1 由应用层保证不再回 0。
  CONSTRAINT ck_refund_state CHECK (
    (requires_refund_state = 'none' AND requires_refund = 0)
    OR (requires_refund_state <> 'none' AND requires_refund = 1)
  ),
  CONSTRAINT ck_refund_state_values CHECK (BINARY requires_refund_state IN (
    'none','flagged','in_progress','resolved','offset','cleared'
  )),
  -- B-2：红字账单（type=refund）金额为负，是唯一合法负值场景。
  -- 依据 AdminManualEntryV2Service.php:253「复用 refund 类型生成负数红字账单」。
  CONSTRAINT ck_invoice_amounts CHECK (
    payable_cents = amount_cents - discount_cents - member_discount_cents
    AND (
      (type <> 'refund' AND payable_cents >= 0 AND paid_cents BETWEEN 0 AND payable_cents)
      OR (type = 'refund' AND payable_cents <= 0)
    )
  ),
  CONSTRAINT ck_origin_invoice CHECK (
    (type = 'refund' AND origin_invoice_id IS NOT NULL)
    OR (type <> 'refund' AND origin_invoice_id IS NULL)
  ),
  CONSTRAINT ck_invoice_type CHECK (BINARY type IN (
    'new','renew','recharge','upgrade','deduction','refund','referral_credit','manual'
  )),
  CONSTRAINT ck_invoice_status CHECK (BINARY status IN ('unpaid','paid','cancelled','refunded'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='账单 = 结算凭证，billing 域唯一资金真源';

-- ─────────────────────────────────────────────────────────────
-- 6. 账单明细
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_invoice_items (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  invoice_id            BIGINT UNSIGNED NOT NULL,
  item_name             VARCHAR(200) NOT NULL,
  item_type             VARCHAR(30) NOT NULL DEFAULT 'normal'
                        COMMENT 'normal/config/addon/discount/refund 等',
  quantity              INT UNSIGNED NOT NULL DEFAULT 1,
  unit_price_cents      BIGINT NOT NULL DEFAULT 0 COMMENT '明细单价（分）',
  discount_amount_cents BIGINT NOT NULL DEFAULT 0 COMMENT '明细优惠（分）',
  line_amount_cents     BIGINT NOT NULL DEFAULT 0 COMMENT '明细小计（分）',
  meta_json             JSON NULL COMMENT '明细扩展快照',
  created_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                        ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_invoice (invoice_id)
    COMMENT '原索引 invoice_items_invoice_id_index',
  CONSTRAINT fk_item_invoice FOREIGN KEY (invoice_id)
    REFERENCES billing_invoices (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='账单明细：账单内每个收费项目及快照';

-- ─────────────────────────────────────────────────────────────
-- 7. 支付（只记真实第三方资金流入）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_payments (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  payment_no       VARCHAR(40) NOT NULL,
  user_id          BIGINT UNSIGNED NOT NULL COMMENT 'identity 域，不建 FK',
  invoice_id       BIGINT UNSIGNED NULL,
  order_id         BIGINT UNSIGNED NULL COMMENT '冗余，便于按订单查',
  plugin_id        BIGINT UNSIGNED NULL COMMENT 'plugin 域，不建 FK',
  plugin_key       VARCHAR(120) NULL COMMENT '插件标识快照',
  plugin_name      VARCHAR(120) NULL COMMENT '插件名称快照',
  -- 旧库宽度 120 且历史行可能为空（PaymentChannelLabel.php:20-25）；
  -- CHECK 只拦 balance/manual/free，新代码由应用层保证非空且属第三方清单。
  gateway_key      VARCHAR(120) NULL
                   COMMENT '仅第三方：alipay/yipay/wechat/stripe/alipay_f2f',
  payment_type     VARCHAR(32) NOT NULL DEFAULT ''
                   COMMENT '通道快照（同网关不同通道不复用，MixPaymentService:140）',
  option_key       VARCHAR(120) NULL COMMENT '下单所选通道标识快照',
  option_name      VARCHAR(120) NULL COMMENT '下单所选通道名称快照',
  amount_cents     BIGINT NOT NULL,
  currency         CHAR(3) NOT NULL DEFAULT 'CNY',
  status           VARCHAR(16) NOT NULL DEFAULT 'pending'
                   COMMENT 'pending/succeeded/cancelled/refunded（旧 0/1/4/5）',
  out_trade_no     VARCHAR(64) NULL COMMENT '我方订单号（给网关）',
  gateway_trade_no VARCHAR(128) NULL COMMENT '网关流水号（旧列 trade_no，宽度 128）',
  callback_raw     JSON NULL COMMENT '最近一次回调载荷；权威审计在 payment_callbacks',
  paid_at          DATETIME(3) NULL,
  remark           VARCHAR(255) NULL,
  operator_name    VARCHAR(50) NULL COMMENT '旧列名 operator',
  trace_id         VARCHAR(64) NULL,
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                   ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧唯一键 payments_payment_no_unique
  UNIQUE KEY uk_payment_no (payment_no),
  UNIQUE KEY uk_out_trade_no (out_trade_no)
    COMMENT '设计新增：给网关的我方单号必须唯一（SCHEMA-DESIGN §3.3）',
  -- 旧库 payments_plugin_trade_unique (plugin_id, gateway_key, trade_no)：
  -- 回调/重放靠它去重，必须保留（NULL 参与的唯一键允许多行，与旧库一致）。
  -- trade_no 已改名为 gateway_trade_no。
  UNIQUE KEY uk_plugin_trade (plugin_id, gateway_key, gateway_trade_no),
  KEY idx_invoice_status (invoice_id, status, id)
    COMMENT '原索引 payments_invoice_gateway_status_id_idx',
  KEY idx_gateway_status (gateway_key, status)
    COMMENT '新增：按渠道+状态对账（旧库无）',
  KEY idx_gateway_trade (gateway_key, gateway_trade_no)
    COMMENT '新增：回调按渠道流水号反查',
  KEY idx_gateway_trade_only (gateway_trade_no)
    COMMENT '原索引 payments_trade_no_index（trade_no → gateway_trade_no）',
  KEY idx_invoice_status_created (invoice_id, status, created_at, id)
    COMMENT '原索引 payments_invoice_status_created_at_idx',
  KEY idx_user_status_created (user_id, status, created_at)
    COMMENT '原索引 payments_user_status_created_idx',
  KEY idx_order_status (order_id, status)
    COMMENT '原索引 payments_order_status_idx',
  KEY idx_plugin_status_paid (plugin_id, status, paid_at)
    COMMENT '原索引 payments_plugin_status_paid_idx',
  KEY idx_status_paid_at (status, paid_at)
    COMMENT '原索引 payments_status_paid_at_idx',
  KEY idx_trace (trace_id) COMMENT '原索引 payments_trace_id_idx',
  KEY idx_created (created_at) COMMENT '新增：admin 按创建时间翻页',
  CONSTRAINT fk_payment_invoice FOREIGN KEY (invoice_id)
    REFERENCES billing_invoices (id) ON DELETE RESTRICT,
  CONSTRAINT fk_payment_order FOREIGN KEY (order_id)
    REFERENCES billing_orders (id) ON DELETE SET NULL,
  CONSTRAINT ck_payment_amount CHECK (amount_cents > 0),
  -- 支付边界：余额/手工/免费不是第三方资金流入，不得进 payments。
  -- 旧系统靠 PaymentBoundaryAuditService 事后审计，新系统前移到 schema。
  -- 注意：这里是**黑名单**，必须走 utf8mb4_unicode_ci 的大小写不敏感比较，
  -- 故**不能**加 BINARY——实测 `BINARY gateway_key NOT IN (...)` 会让
  -- 'BALANCE' / 'Manual' 绕过（P0 支付边界红线失效）。白名单式的枚举 CHECK
  -- 才用 BINARY（见 ck_order_status 等）。
  -- 残余限制：前导空格（' balance'）仍可绕过，由应用层归一化 + ETL 复核兜底；
  -- 这也是 review-P1-2 指出的「拼写未知值静默放行」风险，P3 如需强约束应改
  -- 为白名单 CHECK（gateway_key IN 第三方清单），届时旧数据的空值需先裁决。
  CONSTRAINT ck_payment_gateway CHECK (gateway_key NOT IN ('balance','manual','free')),
  CONSTRAINT ck_payment_status CHECK (
    BINARY status IN ('pending','succeeded','cancelled','refunded')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='支付 = 只记真实第三方资金流入（CHECK 强制）';

-- ─────────────────────────────────────────────────────────────
-- 8. 支付回调审计凭证（幂等唯一键沿用旧库契约）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_payment_callbacks (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  payment_id       BIGINT UNSIGNED NOT NULL,
  plugin_id        BIGINT UNSIGNED NULL COMMENT 'plugin 域，不建 FK',
  -- 旧库实际写入 notify/query/refund/payment 多种值（PaymentCallbackProjector:144,237），
  -- 故不加枚举 CHECK，避免把合法回调类型挡在门外。
  callback_type    VARCHAR(20) NOT NULL COMMENT 'notify/query/refund/payment 等',
  gateway_key      VARCHAR(120) NULL COMMENT '网关标识快照',
  gateway_trade_no VARCHAR(100) NULL COMMENT '第三方交易号',
  signature_ok     TINYINT(1) NOT NULL DEFAULT 0 COMMENT '验签结果：0未通过 1通过',
  raw_payload      JSON NULL COMMENT '回调原始载荷（旧 payload_json）',
  received_at      DATETIME(3) NULL COMMENT '收到回调时间',
  remark           VARCHAR(255) NULL,
  operator_name    VARCHAR(50) NULL COMMENT '旧列名 operator',
  trace_id         VARCHAR(64) NULL,
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                   ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧库 payment_callbacks_payment_type_unique；回调幂等依赖此键，必须保留。
  UNIQUE KEY uk_payment_type (payment_id, callback_type),
  KEY idx_verified_received (signature_ok, received_at)
    COMMENT '原索引 payment_callbacks_verified_received_idx（is_verified → signature_ok）',
  KEY idx_gateway_trade (gateway_trade_no)
    COMMENT '原索引 payment_callbacks_gateway_trade_no_idx',
  KEY idx_plugin_received (plugin_id, received_at)
    COMMENT '原索引 payment_callbacks_plugin_received_idx',
  KEY idx_gateway_key_received (gateway_key, received_at)
    COMMENT '原索引 payment_callbacks_gateway_key_idx',
  KEY idx_trace (trace_id)
    COMMENT '原索引 payment_callbacks_trace_id_idx',
  KEY idx_created (created_at)
    COMMENT '新增：按接收时间翻页（旧库无）',
  CONSTRAINT fk_callback_payment FOREIGN KEY (payment_id)
    REFERENCES billing_payments (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='支付回调审计凭证：第三方通知/查询/退款验签结果';

-- ─────────────────────────────────────────────────────────────
-- 9. 充值记录（payment ↔ finance 台账的桥接证据）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE billing_recharge_records (
  id                       BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  record_no                VARCHAR(40) NOT NULL,
  user_id                  BIGINT UNSIGNED NOT NULL COMMENT 'identity 域，不建 FK',
  order_id                 BIGINT UNSIGNED NULL,
  invoice_id               BIGINT UNSIGNED NULL,
  payment_id               BIGINT UNSIGNED NULL,
  -- 跨域引用只存 ID：finance 域的台账/退款主键（不建 FK）。
  account_transaction_id   BIGINT UNSIGNED NULL
                           COMMENT '关联 finance_ledger_entries.id（跨域）',
  refund_id                BIGINT UNSIGNED NULL
                           COMMENT '关联 finance_refunds.id（跨域）',
  origin_recharge_record_id BIGINT UNSIGNED NULL
                           COMMENT '退款红字充值指向被冲正的记录',
  scene                    VARCHAR(30) NOT NULL
                           COMMENT 'recharge/admin_recharge/refund 等',
  direction                VARCHAR(8) NOT NULL COMMENT 'in=入账 out=出账',
  amount_cents             BIGINT NOT NULL COMMENT '充值金额（分）',
  currency                 CHAR(3) NOT NULL DEFAULT 'CNY',
  entry_type               VARCHAR(30) NOT NULL
                           COMMENT 'third_party_payment/manual_recharge/account_recharge/refund_offset',
  remark                   VARCHAR(255) NULL,
  operator_type            VARCHAR(30) NULL COMMENT 'admin/member/client/system/legacy',
  operator_id              BIGINT UNSIGNED NULL COMMENT '空=系统自动',
  operator_name            VARCHAR(50) NULL,
  trace_id                 VARCHAR(64) NULL,
  created_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                           ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧唯一键 recharge_records_record_no_unique
  UNIQUE KEY uk_record_no (record_no),
  -- 一支付一充值、一台账行一充值：桥接幂等，沿用旧库唯一键
  -- （recharge_records_payment_id_unique / recharge_records_account_transaction_id_unique）。
  UNIQUE KEY uk_payment (payment_id),
  UNIQUE KEY uk_account_transaction (account_transaction_id),
  KEY idx_refund (refund_id)
    COMMENT '原索引 recharge_records_refund_id_foreign',
  KEY idx_invoice (invoice_id, id)
    COMMENT '原索引 recharge_records_invoice_id_id_index',
  KEY idx_order (order_id, id)
    COMMENT '原索引 recharge_records_order_id_id_index',
  KEY idx_origin (origin_recharge_record_id, id)
    COMMENT '原索引 recharge_records_origin_recharge_record_id_id_index',
  KEY idx_user_created (user_id, created_at)
    COMMENT '原索引 recharge_records_user_id_created_at_index',
  KEY idx_trace (trace_id)
    COMMENT '原索引 recharge_records_trace_id_index',
  CONSTRAINT fk_recharge_order FOREIGN KEY (order_id)
    REFERENCES billing_orders (id) ON DELETE SET NULL,
  CONSTRAINT fk_recharge_invoice FOREIGN KEY (invoice_id)
    REFERENCES billing_invoices (id) ON DELETE SET NULL,
  CONSTRAINT fk_recharge_payment FOREIGN KEY (payment_id)
    REFERENCES billing_payments (id) ON DELETE SET NULL,
  CONSTRAINT fk_recharge_origin FOREIGN KEY (origin_recharge_record_id)
    REFERENCES billing_recharge_records (id) ON DELETE SET NULL,
  CONSTRAINT ck_recharge_direction CHECK (BINARY direction IN ('in', 'out'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='充值记录：充值场景、方向、金额与关联订单/支付/台账流水';

-- ─────────────────────────────────────────────────────────────
-- 10. 账户流水（旧 account_transactions 的历史视图）
-- ─────────────────────────────────────────────────────────────
-- P0 R-14：与 finance_ledger_entries 双表并存，708 行需行级比对去重后再并入
-- finance 台账（MIGRATION-MAP.md:53）。去重裁决未完成，故本批保留独立表供 ETL
-- 原样落库。写入侧按 append-only 使用：不提供 UPDATE/DELETE（应用层约束，
-- 与 finance 台账同口径，不依赖 DB 触发器）；updated_at 仅为承载旧库时间戳。
CREATE TABLE billing_account_transactions (
  id                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id             BIGINT UNSIGNED NOT NULL COMMENT 'identity 域，不建 FK',
  account_type        VARCHAR(30) NOT NULL COMMENT 'cash/credit/referral 等',
  event_type          VARCHAR(30) NOT NULL
                      COMMENT 'recharge/consume/refund/adjust/reward_frozen/reward_released 等',
  change_cents        BIGINT NOT NULL DEFAULT 0 COMMENT '变动额（分，收入正/支出负）',
  currency            CHAR(3) NOT NULL DEFAULT 'CNY',
  balance_after_cents BIGINT NOT NULL DEFAULT 0 COMMENT '变动后余额（分）',
  source_type         VARCHAR(30) NULL COMMENT 'invoice/payment/referral_withdrawal 等',
  source_id           BIGINT UNSIGNED NULL,
  origin_type         VARCHAR(30) NULL COMMENT '原始触发对象类型（跨域追踪）',
  origin_id           BIGINT UNSIGNED NULL,
  remark              VARCHAR(255) NULL,
  operator_name       VARCHAR(50) NULL COMMENT '旧列名 operator，语义不变',
  trace_id            VARCHAR(64) NULL,
  created_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at          DATETIME(3) NULL
                      COMMENT '旧库列；append-only 表仅作历史时间戳保留，无 ON UPDATE',
  PRIMARY KEY (id),
  KEY idx_user_account_created (user_id, account_type, created_at, id)
    COMMENT '原索引 account_transactions_user_account_created_idx',
  KEY idx_user_event_created (user_id, event_type, created_at)
    COMMENT '原索引 account_transactions_user_event_created_idx',
  KEY idx_origin (origin_type, origin_id)
    COMMENT '原索引 account_transactions_origin_idx',
  KEY idx_trace (trace_id)
    COMMENT '原索引 account_transactions_trace_id_idx',
  KEY idx_created (created_at)
    COMMENT '原索引 account_transactions_created_at_idx',
  KEY idx_source (source_type, source_id)
    COMMENT '原索引 account_transactions_source_idx'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='账户流水（append-only 使用；与 finance 台账去重裁决见 R-14）';
