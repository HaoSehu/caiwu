<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 商品化短信模块基础表（12 张）。
 *
 * 与既有 message_logs 的分工：
 * - message_logs 继续只服务「平台自身通知」（验证码、工单提醒等），30 天在线归档；
 * - 本组表服务「对外售卖的短信」：一次请求一条主记录（sms_messages）+ N 条号码明细
 *   （sms_message_recipients），带计费字段、回执唯一键与租户索引，支撑 6 个月筛选。
 *
 * 设计约束：
 * - 只新增表，不改既有表；每张表 hasTable 守卫，可在半途升级的库上重跑；
 * - 号码列双份：recipient（可逆加密，导出/合规查看用）+ recipient_masked（落库生成）
 *   + recipient_hash（HMAC，所有筛选与防刷计数只走它，避免把全量号码变成可检索库）；
 * - 计费口径分列：consumed（上游计费条数，成本）与 billable_count（平台计费条数，售价）；
 * - 资源包扣减靠行锁 + 条件更新，流水表 sms_pack_transactions 只增，可随时重算对账。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_accounts')) {
            Schema::create('sms_accounts', function (Blueprint $table): void {
                $table->comment('租户短信账户，与 users 1:1；承载按量开通、观察期与租户级配置覆盖');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('租户用户主键');
                $table->string('status', 16)->default('active')->comment('账户状态：active 正常、suspended 停用');
                $table->boolean('payg_enabled')->default(false)->comment('是否开通按量计费（关=只能用资源包）');
                $table->string('billing_status', 16)->default('ok')->comment('计费状态：ok 正常、insufficient 欠费');
                $table->unsignedBigInteger('pricing_rule_id')->nullable()->comment('绑定的租户专属单价规则，空=用全局阶梯');
                $table->boolean('allow_channel_choice')->default(false)->comment('是否允许租户自选通道；默认关闭，避免绕开成本路由');
                $table->dateTime('observation_until')->nullable()->comment('智能检查观察期截止时间，首次开通时按全局值固化');
                $table->string('notify_email', 191)->default('')->comment('用量异常提醒收件邮箱，空=回落到账号邮箱');
                $table->unsignedInteger('anti_abuse_interval_seconds')->default(30)->comment('同一号码最小发送间隔（秒），0=不限');
                $table->unsignedSmallInteger('anti_abuse_phone_hour_limit')->default(5)->comment('同一号码每小时上限，0=不限');
                $table->unsignedSmallInteger('anti_abuse_phone_day_limit')->default(10)->comment('同一号码每天上限，0=不限');
                $table->unsignedInteger('anti_abuse_account_day_limit')->default(0)->comment('本账号每天发送上限，0=不限');
                $table->boolean('anti_abuse_enabled')->default(true)->comment('防刷总开关');
                $table->boolean('smart_check_enabled')->default(false)->comment('智能检查开关（告警型，不阻断发送）');
                $table->json('smart_check_overrides_json')->nullable()->comment('租户覆盖的智能检查阈值，null=全用平台默认');
                $table->timestamps();

                $table->unique('user_id', 'sms_accounts_user_unique');
                $table->index(['status', 'payg_enabled'], 'sms_accounts_status_payg_idx');
                $table->index('pricing_rule_id', 'sms_accounts_pricing_rule_idx');
            });
        }

        if (! Schema::hasTable('sms_pricing_rules')) {
            Schema::create('sms_pricing_rules', function (Blueprint $table): void {
                $table->comment('短信按量单价规则：全局阶梯与租户专属，发送时快照进账单批次');
                $table->id();
                $table->string('scope', 16)->comment('生效范围：global 全局、tenant 租户专属');
                $table->unsignedBigInteger('user_id')->nullable()->comment('scope=tenant 时的租户主键');
                $table->unsignedInteger('min_count')->default(0)->comment('阶梯起点（按月计费条数），用于阶梯命中');
                $table->unsignedInteger('unit_price_cents')->comment('每条单价（分）');
                $table->char('currency', 3)->default('CNY')->comment('币种');
                $table->dateTime('effective_from')->nullable()->comment('生效开始时间，空=立即');
                $table->dateTime('effective_to')->nullable()->comment('生效结束时间，空=长期');
                $table->boolean('status')->default(true)->comment('启用状态');
                $table->timestamps();

                $table->index(['scope', 'user_id', 'status'], 'sms_pricing_scope_user_status_idx');
                $table->index(['scope', 'min_count'], 'sms_pricing_scope_min_idx');
            });
        }

        if (! Schema::hasTable('sms_package_skus')) {
            Schema::create('sms_package_skus', function (Blueprint $table): void {
                $table->comment('资源包货架：绑定 product_type=sms 的商品，复用优惠券/会员折扣/账单展示');
                $table->id();
                // 可空：管理端补录/演示货架项可以不绑商品；一旦绑定就有唯一约束，
                // 防止同一商品被配成两个互相竞争的包。MySQL 唯一索引允许多个 NULL。
                $table->unsignedBigInteger('product_id')->nullable()->comment('绑定的商品主键（product_type=sms），管理端补录可为空');
                $table->string('code', 32)->comment('货架编码，对外稳定标识');
                $table->string('name', 100)->comment('展示名称');
                $table->unsignedInteger('count')->comment('包含发送条数');
                $table->unsignedInteger('valid_days')->comment('有效期天数（自发放起算）');
                $table->boolean('status')->default(true)->comment('上下架状态');
                $table->unsignedInteger('sort_order')->default(0)->comment('排序值，越小越前');
                $table->string('description', 500)->default('')->comment('货架说明');
                $table->timestamps();

                $table->unique('product_id', 'sms_package_skus_product_unique');
                $table->unique('code', 'sms_package_skus_code_unique');
                $table->index(['status', 'sort_order'], 'sms_package_skus_status_sort_idx');
            });
        }

        if (! Schema::hasTable('sms_resource_packs')) {
            Schema::create('sms_resource_packs', function (Blueprint $table): void {
                $table->comment('租户资源包实例：剩余条数按 FEFO 扣减，过期后剩余冻结不可用');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('所属租户');
                $table->string('package_no', 40)->comment('资源包编号，对外展示与对账');
                $table->unsignedBigInteger('sku_id')->nullable()->comment('来源货架项，管理端发放可为空');
                $table->unsignedBigInteger('invoice_id')->nullable()->comment('购买来源账单，管理端发放为空');
                $table->string('source', 24)->default('purchase')->comment('来源：purchase 购买、admin_grant 赠予、compensation 补偿');
                $table->string('name_snapshot', 100)->default('')->comment('发放时的名称快照，改价改名不影响存量');
                $table->unsignedInteger('total_count')->comment('总条数');
                $table->unsignedInteger('used_count')->default(0)->comment('已消耗条数');
                $table->unsignedInteger('remaining_count')->comment('剩余条数 = total - used（过期后归零）');
                $table->unsignedInteger('unit_price_cents')->default(0)->comment('购买时折算单价（分），仅供成本核算');
                $table->string('status', 16)->default('active')->comment('状态：active 有效、expired 已过期、depleted 已耗尽');
                $table->dateTime('effective_at')->comment('生效时间');
                $table->dateTime('expires_at')->comment('过期时间');
                $table->string('remark', 255)->default('')->comment('备注（管理端发放原因等）');
                $table->timestamps();

                $table->unique('package_no', 'sms_resource_packs_no_unique');
                $table->index(['user_id', 'status', 'expires_at'], 'sms_resource_packs_user_status_exp_idx');
                $table->index('invoice_id', 'sms_resource_packs_invoice_idx');
            });
        }

        if (! Schema::hasTable('sms_pack_transactions')) {
            Schema::create('sms_pack_transactions', function (Blueprint $table): void {
                $table->comment('资源包只增流水：发放/消耗/恢复/过期/调整，可在任意时刻重算剩余对账');
                $table->id();
                $table->unsignedBigInteger('pack_id')->comment('资源包主键');
                $table->unsignedBigInteger('user_id')->comment('所属租户（冗余，便于按租户查询）');
                $table->string('type', 24)->comment('类型：grant 发放、consume 消耗、restore 恢复、expire 过期、revoke 收回、adjust 调整');
                $table->integer('delta_count')->comment('变动条数，消耗为负、发放为正');
                $table->unsignedInteger('count_after')->comment('变动后剩余条数快照');
                $table->unsignedBigInteger('message_id')->nullable()->comment('来源发送批次（消耗/恢复时）');
                $table->string('operator_type', 16)->default('system')->comment('操作者类型：system、admin、client');
                $table->unsignedBigInteger('operator_id')->nullable()->comment('操作者主键');
                $table->string('remark', 255)->default('')->comment('备注');
                $table->dateTime('created_at')->comment('发生时间');

                $table->index(['pack_id', 'id'], 'sms_pack_tx_pack_id_idx');
                $table->index(['user_id', 'created_at'], 'sms_pack_tx_user_time_idx');
                $table->index(['message_id'], 'sms_pack_tx_message_idx');
            });
        }

        if (! Schema::hasTable('sms_signatures')) {
            Schema::create('sms_signatures', function (Blueprint $table): void {
                $table->comment('租户短信签名：状态机约束发送，只有 approved 且已回填上游签名 ID 才可用');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('所属租户');
                $table->string('name', 64)->comment('签名原文（可含【】〖〗）');
                $table->string('normalized_name', 64)->comment('归一化签名（去括号与空白），发送按它匹配');
                $table->string('status', 24)->default('draft')->comment('状态：draft 草稿、pending 审核中、approved 通过、rejected 驳回、offline 已下线');
                $table->string('remark', 255)->default('')->comment('申请备注');
                $table->string('reject_reason', 500)->default('')->comment('驳回原因');
                $table->string('provider_sign_id', 120)->default('')->comment('上游（运营商/短信平台）签名 ID，审核通过后回填');
                $table->string('provider_sign_name', 64)->default('')->comment('上游签名名称快照');
                $table->boolean('is_default')->default(false)->comment('是否该租户默认签名，发送未指定时使用');
                $table->unsignedInteger('usage_count')->default(0)->comment('累计使用条数，仅用于展示');
                $table->dateTime('submitted_at')->nullable()->comment('最近一次提交审核时间');
                $table->unsignedBigInteger('reviewed_by')->nullable()->comment('审核管理员主键');
                $table->dateTime('reviewed_at')->nullable()->comment('审核时间');
                $table->timestamps();

                $table->unique(['user_id', 'normalized_name'], 'sms_signatures_user_name_unique');
                $table->index(['user_id', 'status'], 'sms_signatures_user_status_idx');
                $table->index(['status', 'submitted_at'], 'sms_signatures_status_submitted_idx');
            });
        }

        if (! Schema::hasTable('sms_channels')) {
            Schema::create('sms_channels', function (Blueprint $table): void {
                $table->comment('平台可用发信通道，对应上游 channel_id；provider_key 指向一个售卖上游（upstream 域）');
                $table->id();
                $table->string('code', 32)->comment('通道编码，平台内唯一');
                $table->string('name', 64)->comment('通道展示名称');
                $table->string('provider_key', 64)->comment('售卖上游 key（upstream 域插件，如 mcloud）');
                $table->integer('provider_channel_id')->default(0)->comment('上游通道 ID（参考文档 channel_id），0=由上游选默认');
                $table->boolean('status')->default(true)->comment('启用状态');
                $table->unsignedSmallInteger('priority')->default(100)->comment('路由优先级，越小越优先');
                $table->unsignedSmallInteger('weight')->default(100)->comment('同优先级分流权重');
                $table->unsignedInteger('price_cents_per_segment')->default(0)->comment('成本单价（分/条），仅成本核算');
                $table->unsignedInteger('daily_cap')->default(0)->comment('单日条数上限，0=不限');
                $table->json('supports_regions_json')->nullable()->comment('支持地区列表，null=不限制');
                $table->dateTime('last_health_at')->nullable()->comment('最近一次健康检查/测试发送时间');
                $table->timestamps();

                $table->unique('code', 'sms_channels_code_unique');
                $table->index(['status', 'priority'], 'sms_channels_status_priority_idx');
                $table->index('provider_key', 'sms_channels_provider_idx');
            });
        }

        if (! Schema::hasTable('sms_channel_routes')) {
            Schema::create('sms_channel_routes', function (Blueprint $table): void {
                $table->comment('通道路由规则：租户专线 → 租户规则 → 全局规则 → 驱动默认');
                $table->id();
                $table->unsignedBigInteger('user_id')->nullable()->comment('生效租户，null=全局规则');
                $table->unsignedBigInteger('channel_id')->comment('命中的通道');
                $table->unsignedSmallInteger('priority')->default(100)->comment('匹配优先级，越小越先');
                $table->string('match_type', 24)->default('all')->comment('匹配方式：all、phone_prefix、signature');
                $table->string('match_value', 128)->default('')->comment('匹配值（前缀或签名归一化名）');
                $table->boolean('status')->default(true)->comment('启用状态');
                $table->timestamps();

                $table->index(['status', 'priority'], 'sms_channel_routes_status_priority_idx');
                $table->index(['user_id', 'status'], 'sms_channel_routes_user_status_idx');
                $table->index('channel_id', 'sms_channel_routes_channel_idx');
            });
        }

        if (! Schema::hasTable('sms_messages')) {
            Schema::create('sms_messages', function (Blueprint $table): void {
                $table->comment('短信发送批次（一次请求一条）：请求快照、计费结果与状态机');
                $table->id();
                $table->string('message_id', 24)->comment('平台批次号 SMS+YYMMDD+8 位序列，对外唯一');
                $table->unsignedBigInteger('user_id')->comment('发起租户');
                $table->unsignedBigInteger('api_key_id')->nullable()->comment('开放 API 调用时的密钥主键，控制台为 null');
                $table->string('source', 16)->default('console_test')->comment('来源：console_test 在线测试、open_api 开放接口');
                $table->string('idempotency_key', 128)->default('')->comment('客户端幂等键；(user_id,idempotency_key) 唯一');
                $table->char('request_hash', 64)->default('')->comment('请求内容摘要，同键异内容判 409');
                $table->unsignedBigInteger('signature_id')->nullable()->comment('使用的签名主键');
                $table->string('signature_name_snapshot', 64)->default('')->comment('签名原文快照');
                $table->unsignedBigInteger('channel_id')->nullable()->comment('使用的平台通道主键，空=驱动默认');
                $table->string('channel_name_snapshot', 64)->default('')->comment('通道名称快照');
                $table->string('provider_message_id', 120)->default('')->comment('上游回执号，与平台 message_id 分开存');
                $table->string('template_code', 32)->default('')->comment('使用的平台业务模板码，空=正文直发');
                $table->mediumText('content_rendered')->comment('渲染后的正文（已替换变量）');
                $table->json('request_snapshot_json')->nullable()->comment('脱敏后的原始请求快照（掩码号码/变量/通道等）');
                $table->unsignedInteger('total_count')->default(0)->comment('去重后号码数');
                $table->unsignedInteger('success_count')->default(0)->comment('受理成功号码数');
                $table->unsignedInteger('failed_count')->default(0)->comment('发送失败号码数');
                $table->unsignedInteger('blocked_count')->default(0)->comment('被拦截号码数（平台防刷/额度/上游风控）');
                $table->unsignedInteger('consumed_count')->default(0)->comment('上游计费条数（长短信按 per_count 累加），成本口径');
                $table->unsignedInteger('billable_count')->default(0)->comment('平台计费条数（=受理成功条数），售价口径');
                $table->unsignedInteger('package_consumed')->default(0)->comment('本次由资源包抵扣的条数');
                $table->unsignedInteger('unit_price_cents')->default(0)->comment('结算时单价快照（分/条）');
                $table->unsignedInteger('balance_cost_cents')->default(0)->comment('本次从余额扣除金额（分）');
                $table->string('status', 16)->default('pending')->comment('批次状态：pending、partial、success、failed、blocked、unknown');
                $table->string('settlement_status', 16)->default('none')->comment('结算状态：none、settled、released、failed');
                $table->unsignedSmallInteger('error_code')->default(0)->comment('请求级错误业务码，0=无');
                $table->string('error_message', 500)->default('')->comment('请求级错误文案');
                $table->string('ip_address', 45)->default('')->comment('发起方 IP（开放 API 排障用）');
                $table->string('trace_id', 64)->default('')->comment('链路追踪号');
                $table->dateTime('finished_at')->nullable()->comment('批次结束时间');
                $table->timestamps();

                $table->unique('message_id', 'sms_messages_message_id_unique');
                $table->unique(['user_id', 'idempotency_key'], 'sms_messages_user_idem_unique');
                $table->index(['user_id', 'created_at'], 'sms_messages_user_time_idx');
                $table->index(['user_id', 'status', 'created_at'], 'sms_messages_user_status_time_idx');
                $table->index(['api_key_id', 'created_at'], 'sms_messages_api_key_time_idx');
                $table->index(['signature_id', 'created_at'], 'sms_messages_signature_time_idx');
                $table->index('provider_message_id', 'sms_messages_provider_msg_idx');
            });
        }

        if (! Schema::hasTable('sms_message_recipients')) {
            Schema::create('sms_message_recipients', function (Blueprint $table): void {
                $table->comment('短信号码级明细：逐号状态、拦截原因与计费条数，防刷与智能检查的共同数据基础');
                $table->id();
                $table->unsignedBigInteger('batch_id')->comment('所属批次 sms_messages.id');
                $table->string('message_id', 24)->comment('批次号冗余，便于按对外号查询');
                $table->unsignedInteger('seq')->default(0)->comment('批次内序号，保持请求号码顺序');
                $table->string('recipient', 255)->default('')->comment('号码（可逆加密），仅供导出与合规查看');
                $table->string('recipient_masked', 32)->default('')->comment('掩码号码 138****1234，列表默认展示');
                $table->char('recipient_hash', 64)->default('')->comment('号码 HMAC，所有筛选与防刷计数只走此列');
                $table->string('status', 16)->default('pending')->comment('状态：pending、success、failed、blocked');
                $table->string('blocked_by', 24)->default('')->comment('拦截方：空=未拦截、anti_abuse 防刷、quota 额度、provider 上游风控');
                $table->string('reason_code', 48)->default('')->comment('原因码，如 abuse_interval、quota_exhausted、recipient_invalid');
                $table->string('reason_text', 255)->default('')->comment('原因文案（面向用户）');
                $table->string('provider_code', 32)->default('')->comment('上游返回码');
                $table->unsignedSmallInteger('billable_count')->default(0)->comment('该号码计费条数（成功才 >0）');
                $table->dateTime('created_at')->comment('创建时间');

                $table->index(['batch_id', 'seq'], 'sms_recipients_batch_seq_idx');
                $table->index(['message_id'], 'sms_recipients_message_id_idx');
                $table->index(['batch_id', 'status'], 'sms_recipients_batch_status_idx');
                $table->index(['recipient_hash', 'created_at'], 'sms_recipients_hash_time_idx');
                // 智能检查「同一号码高频」按 (hash, 时间窗) 聚合，走上面这条即可；
                // 不再给明文号码建索引：那等于把全量号码建成可检索库。
            });
        }

        if (! Schema::hasTable('sms_payg_charges')) {
            Schema::create('sms_payg_charges', function (Blueprint $table): void {
                $table->comment('短信按量扣费账：一次批次一条，关联台账行，便于对账与冲正');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('扣费租户');
                $table->unsignedBigInteger('batch_id')->comment('来源批次 sms_messages.id');
                $table->string('message_id', 24)->default('')->comment('批次号冗余');
                $table->unsignedInteger('quantity')->comment('按量计费条数');
                $table->unsignedInteger('unit_price_cents')->comment('单价快照（分/条）');
                $table->unsignedInteger('amount_cents')->comment('扣款金额（分）');
                $table->string('status', 16)->default('charged')->comment('状态：charged 已扣、refunded 已退、waived 免收、failed 失败');
                $table->unsignedBigInteger('ledger_entry_id')->nullable()->comment('对应 finance_ledger_entries.id');
                $table->dateTime('created_at')->comment('创建时间');

                $table->unique('batch_id', 'sms_payg_charges_batch_unique');
                $table->index(['user_id', 'created_at'], 'sms_payg_charges_user_time_idx');
                $table->index('status', 'sms_payg_charges_status_idx');
            });
        }

        if (! Schema::hasTable('sms_guard_events')) {
            Schema::create('sms_guard_events', function (Blueprint $table): void {
                $table->comment('防刷命中记录：解释「这个号码为什么被拦」，也是智能检查额度规则的输入');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('所属租户');
                $table->unsignedBigInteger('batch_id')->nullable()->comment('来源批次，未产生批次时为空');
                $table->string('scope', 16)->default('phone')->comment('判定维度：phone 单号码、account 账号');
                $table->string('rule_code', 48)->comment('规则码：abuse_interval、abuse_phone_hour、abuse_phone_day、abuse_account_day');
                $table->char('recipient_hash', 64)->default('')->comment('号码 HMAC，账号级规则为空');
                $table->string('recipient_masked', 32)->default('')->comment('掩码号码');
                $table->unsignedInteger('limit_value')->default(0)->comment('命中时的规则上限');
                $table->unsignedInteger('current_value')->default(0)->comment('命中时的实际值');
                $table->dateTime('hit_at')->comment('命中时间');

                $table->index(['user_id', 'hit_at'], 'sms_guard_events_user_time_idx');
                $table->index(['user_id', 'rule_code', 'hit_at'], 'sms_guard_events_user_rule_time_idx');
                $table->index(['batch_id'], 'sms_guard_events_batch_idx');
            });
        }

        if (! Schema::hasTable('sms_anomaly_events')) {
            Schema::create('sms_anomaly_events', function (Blueprint $table): void {
                $table->comment('智能检查触发记录：只告警不阻断；观察期内写 suppressed，未绑定邮箱写 no_channel');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('所属租户');
                $table->string('rule_code', 32)->comment('规则：hourly_surge、recipient_surge、phone_frequency、quota_blocked');
                $table->dateTime('window_start')->comment('判定窗口开始');
                $table->dateTime('window_end')->comment('判定窗口结束');
                $table->unsignedInteger('metric_value')->default(0)->comment('实际观测值');
                $table->unsignedInteger('threshold')->default(0)->comment('触发阈值');
                $table->unsignedInteger('baseline_value')->default(0)->comment('基线值（如 7 天同小时均值）');
                $table->string('status', 20)->default('triggered')->comment('状态：triggered 已触发、suppressed 观察期内抑制、alerted 已发信、no_channel 无邮箱');
                $table->dateTime('email_sent_at')->nullable()->comment('告警邮件发送时间');
                $table->json('detail_json')->nullable()->comment('判定明细（样本量、窗口内批次等）');
                $table->dateTime('created_at')->comment('创建时间');

                // 同一租户同一规则同一窗口只判一次：定时任务重跑幂等的唯一依据
                $table->unique(['user_id', 'rule_code', 'window_start'], 'sms_anomaly_events_dedupe_unique');
                $table->index(['user_id', 'created_at'], 'sms_anomaly_events_user_time_idx');
                $table->index(['rule_code', 'created_at'], 'sms_anomaly_events_rule_time_idx');
            });
        }
    }

    public function down(): void
    {
        foreach ([
            'sms_anomaly_events',
            'sms_guard_events',
            'sms_payg_charges',
            'sms_message_recipients',
            'sms_messages',
            'sms_channel_routes',
            'sms_channels',
            'sms_signatures',
            'sms_pack_transactions',
            'sms_resource_packs',
            'sms_package_skus',
            'sms_pricing_rules',
            'sms_accounts',
        ] as $table) {
            Schema::dropIfExists($table);
        }
    }
};
