<?php

declare(strict_types=1);

/*
 * 商品化短信（对外售卖的短信）配置。
 *
 * 与「平台自身通知短信」的区别：那部分配置在 config/integrations.php（插件绑定）
 * 与 settings 的 notification 分组；这里只放短信 SaaS 自己的业务参数。
 */
return [
    /*
     * 单次号码上限。前端与开放 API 的硬限制，服务层在 SmsSendService 里再断言一次。
     * 在线测试刻意压到 10：它是调试入口，误操作成本高（一键发错 1000 条无法撤回）。
     */
    'limits' => [
        'console_test_max_phones' => (int) env('SMS_CONSOLE_TEST_MAX_PHONES', 10),
        'open_api_max_phones' => (int) env('SMS_OPEN_API_MAX_PHONES', 1000),
    ],

    /*
     * 防刷默认值（行业口径）：同号 30 秒 1 条、1 小时 5 条、1 天 10 条；
     * 账号日上限默认 0=不限（由运营按租户开通）。0 在全部规则里都表示「不限制」。
     */
    'guard' => [
        'interval_ttl_seconds' => (int) env('SMS_GUARD_INTERVAL_TTL', 3600),
    ],

    /*
     * 智能检查（告警型）平台默认阈值。
     * threshold 是绝对下限，multiplier 是相对 7 天同小时均值的倍数；
     * 租户覆盖值只能收紧不能放宽到平台硬下限以下（见 SmsAnomalyService::resolvedRules）。
     */
    'smart_check' => [
        'rules' => [
            'hourly_surge' => ['threshold' => 100, 'multiplier' => 3],
            'recipient_surge' => ['threshold' => 50, 'multiplier' => 3],
            'phone_frequency' => ['threshold' => 4, 'multiplier' => 0],
            'quota_blocked' => ['threshold' => 1, 'multiplier' => 0],
        ],
        /*
         * 观察期默认天数：首次开通短信账户时固化成 sms_accounts.observation_until，
         * 之后管理端改这个值不追溯已开通租户（否则会突然开始或停止告警）。
         */
        'observation_days' => (int) env('SMS_SMART_CHECK_OBSERVATION_DAYS', 7),
        /*
         * 告警邮件模板码。留空时只发站内信——避免为了发告警而在
         * notification_templates 里硬塞一个未登记的场景（模板码有唯一性约束）。
         */
        'email_template_code' => env('SMS_SMART_CHECK_EMAIL_TEMPLATE', ''),
    ],

    /*
     * 数据保留：号码级明细在线保留天数，超期由 sms:prune-messages 归档删除。
     * 计费台账与资源包流水不删（走财务保留口径）。
     */
    'retention' => [
        'message_days' => (int) env('SMS_MESSAGE_RETENTION_DAYS', 180),
    ],

    /*
     * 签名提审上游：租户提交签名时直传哪家上游审核（upstream 域插件 key）。
     *
     * 默认 mcloud（MC 云）。留空或插件未启用时自动降级为平台人工审核，
     * 不会让签名链路报错——部署早期上游账号还没开通是常态。
     */
    'signature' => [
        'provider' => env('SMS_SIGNATURE_PROVIDER', 'mcloud'),
        // 批量同步单次处理上限：一次拉全量上游列表，逐条匹配，避免 N 次请求。
        'sync_limit' => (int) env('SMS_SIGNATURE_SYNC_LIMIT', 200),
        /*
         * 报备通道 ID：MC 云的签名申请表单是按通道配置的，不传时上游取「可用通道第一个」，
         * 默认通道一旦漂移，签名就会被别的通道表单校验拒掉（如通道 #1 只收网站签名）。
         * 平台当前只对接上游通道 #1，提审时显式下发；0 = 不传，交回上游默认。
         */
        'channel_id' => (int) env('SMS_SIGNATURE_CHANNEL_ID', 1),
        /*
         * 网站签名用的「站点地址」：通道 #1 的签名表单要求该字段，
         * 上游只从提交体的 values.url 读取。留空时签名仍按主体类型提交，
         * 落到需要站点地址的通道上会被上游拒（那时只能手工处理）。
         */
        'site_url' => trim((string) env('SMS_SIGNATURE_SITE_URL', '')),
        /*
         * 不需要「运营商审核」的上游：MC 云（售卖）自己完成运营商报备，
         * 平台侧对这类上游的签名只展示「无需运营商审核」，不再透出上游审核结论。
         * 不在名单里的上游（如自建通道 / 直连运营商）才走运营商审核状态机。
         */
        'no_carrier_review_providers' => ['mcloud'],
    ],
];
