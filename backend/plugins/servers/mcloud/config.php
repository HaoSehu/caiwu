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
 * 也不再实现验证码动作——那些是 sms 域驱动的职责。
 *
 * 模板能力是售卖链路自己的：`sms.fetch_templates`（GET /sms/templates）与
 * `sms.apply_template`（POST /sms/templates），与 `sms.templates.*`（平台通知模板）不是同一套。
 */
return [
    'info' => [
        'domain' => 'upstream',
        'slug' => 'mcloud',
        'key' => 'mcloud',
        'name' => 'MC 云短信（售卖）',
        'version' => '2.1.0',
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
            'content' => '本插件对接 MC 云短信开放 API（api.freescdn.com），作为对外售卖短信的上游货源。在 MC 云控制台右上角获取 UID，在「访问控制 → API 密钥」创建 API Key。签名与发信通道由平台「短信 → 签名 / 通道」按租户与通道下发，本插件不保存默认值。平台通知短信请使用「短信发送」分类下的插件，两者可同时启用。',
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
    ],
];
