<?php

declare(strict_types=1);

namespace Caiwu\Plugins\Servers\Mccloud;

use Caiwu\Plugins\Servers\Mccloud\Lib\MccloudSmsService;

/**
 * MC 云短信售卖插件入口（upstream 域）。
 *
 * 平台通过 `execute(array $request): array` 调用，具体 action 分派在
 * {@see MccloudSmsService}。本类是售卖上游，只承接 `sms.send_message` 等
 * 售卖动作；平台通知短信（验证码）由 `plugins/sms/*` 负责。
 */
class MccloudPlugin extends MccloudSmsService {}
