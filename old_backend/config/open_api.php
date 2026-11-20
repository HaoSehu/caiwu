<?php

declare(strict_types=1);

/*
 * 用户开放 API（API ID + API Key）配置。
 *
 * 面向客户的自动化脚本/财务系统/自有面板，通过 HMAC-SHA256 签名调用查询与实例运维接口。
 * 与现有会话级 Sanctum Token 链路完全独立：这里只读配置，不改动 sanctum.php 的任何行为。
 */

return [
    /*
     * 调用记录保留天数：api_call_logs 超期由 open-api:prune-call-logs 清理。
     * 与 API 文档页承诺的「最近 90 天调用记录」保持一致，改动前需同步文档。
     */
    'retention_days' => 90,

    /*
     * 单用户密钥数量上限（对齐腾讯云口径：单账号最多 2 个）。
     * 超限在 ApiKeyService 里抛 BusinessException(42200)，不由数据库唯一索引兜底。
     */
    'max_keys_per_user' => 2,

    /*
     * 每密钥每分钟请求上限的默认值与服务端硬上限。
     * 密钥自填的 rate_limit_per_minute 会被夹到 max_rate_limit，防止单密钥打满上游。
     */
    'default_rate_limit' => 60,
    'max_rate_limit' => 600,

    /*
     * 签名时间戳允许偏差（秒）与 nonce 存活期（秒）。
     * nonce 存活期必须大于偏差的两倍，否则攻击者可在时间窗内换一个时间戳重放同一 nonce。
     */
    'timestamp_skew' => 300,
    'nonce_ttl' => 600,

    /*
     * scope 目录：创建密钥时按「只读」「读写」两档模板勾选，展开为下列集合。
     * key:read 只授予「查询自己的调用记录」（GET /call-logs），不含其他资源。
     */
    'scopes' => [
        'service:read' => '实例信息查询',
        'service:operate' => '实例开机/关机/重启/重置密码/重装系统',
        'network:read' => '安全组与端口转发查询',
        'network:write' => '安全组与端口转发变更',
        'billing:read' => '账单/订单/流水查询',
        'key:read' => '本密钥调用记录查询',
        // 短信拆成读/发两条：发送是「花钱的写操作」，必须能被单独授予与单独审计；
        // 只读档只发 sms:read，读写档才带 sms:send（见 StoreApiKeyRequest::SCOPES_BY_MODE）。
        'sms:send' => '短信发送',
        'sms:read' => '短信发送记录/签名/资源包/余量查询',
    ],

    /*
     * 凭证前缀：API ID 对外公开可查，API Key 只在创建响应里出现一次。
     * 前缀变更会让客户端已保存的凭证格式校验失效，属破坏性改动。
     */
    'api_id_prefix' => 'AKID',
    'secret_prefix' => 'sk_live_',
];
