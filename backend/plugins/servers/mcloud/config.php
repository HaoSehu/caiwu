<?php

declare(strict_types=1);

use App\Services\Upstream\Contracts\ProvidesSmsSending;
use Caiwu\Plugins\Servers\Mccloud\MccloudPlugin;

/**
 * MC 云短信（售卖）插件清单。
 *
 * 定位：**短信售卖业务的上游货源**，不是平台自身的短信通知驱动。
 * - 售卖发送（`SmsSendService`）按通道 `provider_key` 从 upstream 域解析到本插件；
 * - 平台通知短信（验证码、工单提醒）走 `plugins/sms/*`（如 stay33），两者互不代替；
 * - 因此本插件与 stay33 可以同时启用，且启用本插件不会改变平台通知走哪家。
 *
 * 这是破坏性重构后的契约：不再声明 `driver_binding`（sms_driver），
 * 也不再实现验证码/运营商模板动作——那些是 sms 域驱动的职责。
 */
return [
    'info' => [
        'domain' => 'upstream',
        'slug' => 'mcloud',
        'key' => 'mcloud',
        'name' => 'MC 云短信（售卖）',
        'version' => '2.0.0',
        'entry' => MccloudPlugin::class,
        // 只有声明本能力，售卖链路才会把本插件当成可用的短信上游。
        'capabilities' => [ProvidesSmsSending::class],
        // 宿主兼容性要求：core 取 system_installation.app_version，未声明视为不限版本。
        // 与其它 upstream 插件保持同一口径，便于统一审计。
        'extra' => [
            'requires' => [
                'core' => '>=1.0.0',
            ],
        ],
    ],
    'config' => [
        'credential_notice' => [
            'title' => '配置说明',
            'type' => 'notice',
            'theme' => 'warning',
            'content' => '本插件对接 MC 云短信开放 API（api.freescdn.com），作为对外售卖短信的上游货源。在 MC 云控制台右上角获取 UID，在「访问控制 → API 密钥」创建 API Key。签名需先在上游审核通过；发信通道 ID 可在控制台通道列表查看。平台通知短信请使用「短信发送」分类下的插件，两者可同时启用。',
        ],
        'uid' => [
            'title' => '账号 UID',
            'type' => 'text',
            'value' => '',
            'required' => true,
            'placeholder' => '请输入 MC 云账号 UID',
            'description' => '控制台右上角显示的 UID（数字 ID 或用户 UUID），不是登录用户名。',
        ],
        'api_key' => [
            'title' => 'API 密钥',
            'type' => 'password',
            'value' => '',
            'required' => true,
            'secret' => true,
            'placeholder' => '请输入 MC 云 API 密钥',
            'description' => '在「访问控制 → API 密钥」创建。已配置时不会明文回显，留空表示不修改。',
        ],
        'sign_name' => [
            'title' => '默认短信签名',
            'type' => 'text',
            'value' => '',
            'required' => false,
            'placeholder' => '请输入签名名称，不含【】',
            'description' => '通过官方 signature 参数下发，无需写进短信正文。售卖模块的签名以租户签名为准，这里是兜底默认值。',
        ],
        'channel' => [
            'title' => '默认发信通道',
            'type' => 'number',
            'value' => '',
            'required' => false,
            'min' => 0,
            'step' => 1,
            'placeholder' => '可留空',
            'description' => 'MC 云发信通道 ID（channel_id）。售卖批次会以平台通道的 provider_channel_id 为准，这里仅作兜底。',
        ],
        'batch_divider' => [
            'title' => '批量发送',
            'type' => 'divider',
        ],
        // 默认关闭：上游是否返回可定位到号码的逐号明细未经本机验证。
        // 关闭时售卖链路逐号调用，结果 100% 精确；打开后按片发送并对
        // 无法对齐的号码标 uncertain，由售卖侧决定记账口径。
        'batch_enabled' => [
            'title' => '启用批量发送',
            'type' => 'switch',
            'value' => false,
            'required' => false,
            'description' => '默认关闭：逐号发送结果最精确。开启后按片请求上游，无法定位到号码的部分会标记为不确定。',
        ],
        'batch_chunk_size' => [
            'title' => '批量每片号码数',
            'type' => 'number',
            'value' => 100,
            'required' => false,
            'min' => 1,
            'max' => 1000,
            'step' => 1,
            'description' => '仅在批量发送开启时生效。建议 100：既能减少请求数，又能控制单片失败的影响范围。',
        ],
        'endpoint_divider' => [
            'title' => '高级',
            'type' => 'divider',
        ],
        'api_endpoint' => [
            'title' => '发送端点',
            'type' => 'text',
            'value' => 'https://api.freescdn.com/api/v1/sms/send',
            'required' => false,
            'placeholder' => 'https://api.freescdn.com/api/v1/sms/send',
            'description' => '留空使用官方端点。签名/通道/余额等资源地址由该端点自动推导（去掉末尾 /send）。',
        ],
        'backup_endpoint' => [
            'title' => '备用端点',
            'type' => 'text',
            'value' => '',
            'required' => false,
            'placeholder' => '可留空',
            'description' => '仅在传输层失败（连接/超时/非 2xx）时切换；上游业务失败不重试，避免重复发送。',
        ],
        'ssl_verify' => [
            'title' => '校验 SSL 证书',
            'type' => 'switch',
            'value' => true,
            'required' => false,
            'description' => '本地联调可关闭；生产必须开启。',
        ],
        'ca_bundle' => [
            'title' => 'CA 证书路径',
            'type' => 'text',
            'value' => '',
            'required' => false,
            'placeholder' => '可留空',
            'description' => '留空使用系统证书链。',
        ],
        'timeout_seconds' => [
            'title' => '请求超时（秒）',
            'type' => 'number',
            'value' => 10,
            'required' => false,
            'min' => 1,
            'max' => 60,
            'step' => 1,
            'description' => '单次上游请求超时。批量发送按片计，整批耗时约为「片数 × 超时」。',
        ],
    ],
];
