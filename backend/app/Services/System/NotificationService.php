<?php

namespace App\Services\System;

use App\Jobs\SendTemplateEmailJob;
use App\Models\MessageDeliveryAttempt;
use App\Models\MessageLog;
use App\Models\Setting;
use App\Models\User;
use App\Services\Integrations\Plugins\IntegrationDriverBindingResolver;
use App\Services\Mail\MailDriverManager;
use App\Services\Messaging\MessageDispatcher;
use App\Services\System\Concerns\InteractsWithMessageLogs;
use App\Support\AccountIdentifier;
use App\Support\EmailNotificationTemplateDefaults;
use App\Support\PublicUrl;
use App\Support\SiteConfigPayload;
use App\Support\UploadUrl;
use Illuminate\Support\Facades\Log;
use TijsVerkoyen\CssToInlineStyles\CssToInlineStyles;

class NotificationService
{
    use InteractsWithMessageLogs;

    /** 模板 100003「上次 IP」行无可供展示的历史 IP 时的兜底文案 */
    private const NO_PREVIOUS_IP_HINT = '无历史记录';

    public const TEMPLATE_EMAIL_CODE = '100001';

    public const TEMPLATE_REGISTRATION_SUCCESS = '100002';

    /** 登录提醒：与 TEMPLATE_LOGIN_FAILURE_ALERT / TEMPLATE_LOGIN_LOCATION_ALERT 共用数据库模板 100003 */
    public const TEMPLATE_LOGIN_ALERT = '100003';

    /** 账号绑定/安全提醒：与密码/手机/邮箱变更提醒共用数据库模板 100004 */
    public const TEMPLATE_ACCOUNT_BINDING_ALERT = '100004';

    /** 账号首次绑定成功（与短信 100048 同号） */
    public const TEMPLATE_ACCOUNT_BOUND = '100048';

    public const TEMPLATE_SERVICE_ACTIVATED = '100005';

    public const TEMPLATE_SERVICE_SUSPENDED = '100006';

    public const TEMPLATE_SERVICE_RESTORED = '100007';

    public const TEMPLATE_SERVICE_TERMINATED = '100008';

    /** 新订单待支付：与 TEMPLATE_INVOICE_NOTICE 共用数据库模板 100010 */
    public const TEMPLATE_CLIENT_ORDER_PENDING = '100010';

    public const TEMPLATE_INVOICE_NOTICE = '100010';

    public const TEMPLATE_INVOICE_PAYMENT_REMINDER = '100011';

    public const TEMPLATE_INVOICE_SECOND_PAYMENT_REMINDER = '100012';

    public const TEMPLATE_INVOICE_OVERDUE_REMINDER = '100013';

    public const TEMPLATE_AUTO_RENEW_UPCOMING = '100014';

    public const TEMPLATE_AUTO_RENEW_NOTICE = '100015';

    /** 付款成功通知：与 TEMPLATE_MANUAL_PAYMENT_CONFIRM 共用数据库模板 100016 */
    public const TEMPLATE_PAYMENT_SUCCESS = '100016';

    public const TEMPLATE_MANUAL_PAYMENT_CONFIRM = '100016';

    public const TEMPLATE_INVOICE_REFUND = '100017';

    public const TEMPLATE_SERVICE_RENEW_REMINDER = '100018';

    public const TEMPLATE_SERVICE_SECOND_RENEW_REMINDER = '100019';

    /** 管理员新订单通知（账单创建后提醒跟进开通/支付） */
    public const TEMPLATE_ADMIN_ORDER_CREATED = '100021';

    public const TEMPLATE_ADMIN_ORDER_PAID = '100022';

    public const TEMPLATE_TICKET_OPENED = '100023';

    public const TEMPLATE_TICKET_STAFF_REPLY = '100024';

    public const TEMPLATE_TICKET_AUTO_CLOSED = '100025';

    public const TEMPLATE_TICKET_CREATED = '100026';

    public const TEMPLATE_TICKET_CLIENT_REPLY = '100027';

    /** 工单待处理提醒（客服已回复、超时未跟进将自动关闭） */
    public const TEMPLATE_TICKET_PENDING_REMINDER = '100063';

    public const TEMPLATE_ADMIN_LOGIN_ALERT = '100028';

    public const TEMPLATE_SERVICE_UNSUSPEND_FAILED = '100029';

    public const TEMPLATE_SERVICE_TRANSFERRED = '100030';

    /** 实名认证通过（与短信 100044 同号） */
    public const TEMPLATE_REAL_NAME_APPROVED = '100044';

    public const TEMPLATE_LOGIN_FAILURE_ALERT = '100003';

    public const TEMPLATE_LOGIN_LOCATION_ALERT = '100003';

    public const TEMPLATE_PASSWORD_CHANGED_ALERT = '100004';

    public const TEMPLATE_PHONE_CHANGED_ALERT = '100004';

    public const TEMPLATE_EMAIL_CHANGED_ALERT = '100004';

    public function __construct(
        private readonly MailDriverManager $mailDriverManager,
        private ?IntegrationDriverBindingResolver $driverBindingResolver = null,
        private ?NotificationTemplateService $notificationTemplateService = null,
    ) {}

    public function sendEmail(
        string $to,
        string $subject,
        string $content,
        ?string $templateCode = null,
        ?string $deliveryKey = null,
        int $attemptNo = 1,
    ): void {
        if ($this->shouldSkipDisabledTemplate('email', $templateCode)) {
            return;
        }

        $attemptStartedAt = now();
        $attemptStart = microtime(true);
        $logContext = $this->createEmailLog($to, $subject, $content, $templateCode, $deliveryKey);

        try {
            if (! $this->channelSwitchEnabled('email_enabled')) {
                throw new \RuntimeException('邮件通知未启用');
            }

            $this->mailDriverManager->resolve()->sendHtml($to, $subject, $this->inlineEmailCss($content), [
                'template_code' => $templateCode,
            ]);

            $this->updateMessageLog($logContext, [
                'status' => 'success',
                'error_msg' => null,
                'sent_at' => now(),
            ]);

            $this->recordMessageAttempt(
                $logContext['id'],
                $attemptNo,
                MessageDeliveryAttempt::STATUS_SUCCESS,
                null,
                $this->elapsedMilliseconds($attemptStart),
                $attemptStartedAt,
            );
        } catch (\Throwable $exception) {
            $this->updateMessageLog($logContext, [
                'status' => 'failed',
                'error_msg' => $exception->getMessage(),
            ]);

            $this->recordMessageAttempt(
                $logContext['id'],
                $attemptNo,
                MessageDeliveryAttempt::STATUS_FAILED,
                $exception,
                $this->elapsedMilliseconds($attemptStart),
                $attemptStartedAt,
            );

            throw $exception;
        }
    }

    public function sendTemplateEmail(
        string $to,
        string $templateCode,
        array $params = [],
        ?string $deliveryKey = null,
        int $attemptNo = 1,
    ): void {
        $template = $this->notificationTemplates()->find('email', $templateCode);
        if (! is_array($template)) {
            throw new \RuntimeException('邮件模板不存在');
        }

        if (! $this->templatePayloadIsEnabled($template)) {
            return;
        }

        $subjectTemplate = (string) ($template['subject'] ?? '');
        $contentTemplate = (string) ($template['content'] ?? '');

        $siteName = $this->resolveSiteName();
        $renderParams = array_merge([
            'site_name' => $siteName,
            'site_logo' => $this->resolveSiteLogo(),
        ], $this->stringifyParams($params));

        $subject = $this->renderTemplateText($subjectTemplate, $renderParams);
        $subject = str_replace(["\r", "\n"], '', $subject);
        $content = $this->buildTemplateEmailHtml(
            $subject,
            $this->renderTemplateContent($contentTemplate, $renderParams)
        );

        $this->sendEmail($to, $subject, $content, $templateCode, $deliveryKey, $attemptNo);
    }

    private function notificationTemplates(): NotificationTemplateService
    {
        return $this->notificationTemplateService ??= app(NotificationTemplateService::class);
    }

    private function shouldSkipDisabledTemplate(string $channel, ?string $templateCode): bool
    {
        $templateCode = trim((string) $templateCode);
        if ($templateCode === '') {
            return false;
        }

        return ! $this->notificationTemplates()->isEnabled($channel, $templateCode);
    }

    /**
     * @param  array<string, mixed>  $template
     */
    private function templatePayloadIsEnabled(array $template): bool
    {
        return ! array_key_exists('is_enabled', $template) || (bool) $template['is_enabled'];
    }

    public function sendEmailCode(string $to, string $code): void
    {
        // 有效分钟数与验证码缓存 TTL、插件兜底正文共用单一来源。
        $this->sendTemplateEmail($to, self::TEMPLATE_EMAIL_CODE, [
            'code' => $code,
            'expire_minutes' => EmailNotificationTemplateDefaults::EMAIL_CODE_EXPIRE_MINUTES,
        ]);
    }

    public function sendLoginEmailAlertToAddress(
        string $email,
        string $displayName,
        string $loginAt,
        string $ip,
        ?string $userAgent = null,
        ?string $previousIp = null
    ): void {
        $email = trim($email);
        if ($email === '') {
            throw new \InvalidArgumentException('登录提醒邮箱不能为空');
        }

        $displayName = trim($displayName);
        if ($displayName === '') {
            $displayName = $email;
        }

        $params = [
            'display_name' => $displayName,
            'email' => $email,
            'login_at' => $loginAt,
            'ip' => $ip,
            'device' => $this->resolveUserAgentSummary($userAgent),
            'previous_ip' => trim((string) $previousIp) !== '' ? $previousIp : self::NO_PREVIOUS_IP_HINT,
        ];

        $this->sendTemplateEmail($email, self::TEMPLATE_LOGIN_ALERT, $params);
        $this->sendSceneSms($email, 'login_alert', self::TEMPLATE_LOGIN_ALERT, $params);
    }

    public function sendLoginFailureEmailAlertToAddress(
        string $email,
        string $displayName,
        string $account,
        string $attemptAt,
        string $ip,
        ?string $userAgent = null
    ): void {
        $email = trim($email);
        if ($email === '') {
            throw new \InvalidArgumentException('登录失败提醒邮箱不能为空');
        }

        $displayName = trim($displayName);
        if ($displayName === '') {
            $displayName = $email;
        }

        $params = [
            'display_name' => $displayName,
            'account' => trim($account),
            'attempt_at' => $attemptAt,
            'ip' => $ip,
            'device' => $this->resolveUserAgentSummary($userAgent),
            // 失败提醒复用模板 100003 的「上次 IP」行，失败场景无法可靠取到历史 IP，显式兜底避免空值
            'previous_ip' => self::NO_PREVIOUS_IP_HINT,
        ];

        $this->sendTemplateEmail($email, self::TEMPLATE_LOGIN_FAILURE_ALERT, $params);
        $this->sendSceneSms($email, 'login_alert', self::TEMPLATE_LOGIN_FAILURE_ALERT, $params);
    }

    public function sendLoginLocationEmailAlertToAddress(
        string $email,
        string $displayName,
        string $loginAt,
        string $ip,
        string $previousIp,
        ?string $userAgent = null
    ): void {
        $email = trim($email);
        if ($email === '') {
            throw new \InvalidArgumentException('异地登录提醒邮箱不能为空');
        }

        $displayName = trim($displayName);
        if ($displayName === '') {
            $displayName = $email;
        }

        $params = [
            'display_name' => $displayName,
            'email' => $email,
            'login_at' => $loginAt,
            'ip' => $ip,
            'previous_ip' => trim($previousIp) !== '' ? $previousIp : self::NO_PREVIOUS_IP_HINT,
            'device' => $this->resolveUserAgentSummary($userAgent),
        ];

        $this->sendTemplateEmail($email, self::TEMPLATE_LOGIN_LOCATION_ALERT, $params);
        $this->sendSceneSms($email, 'login_alert', self::TEMPLATE_LOGIN_LOCATION_ALERT, $params);
    }

    /**
     * 管理员登录提示（模板 100028）：经通知队列异步发送。
     * 与 client 侧提醒方法不同：管理员可能未配置邮箱（email 列可空），
     * 未配置时静默跳过，不抛异常——登录提醒不应使登录流程失败。
     */
    public function sendAdminLoginEmailAlertToAddress(
        string $email,
        string $displayName,
        string $account,
        string $ip,
        ?string $userAgent = null
    ): void {
        $email = trim($email);
        // 未配置或格式非法都静默跳过：登录提醒不应使登录流程失败，
        // 但把非法地址送进队列会让任务必然失败并堆在 failed_jobs。
        if (! AccountIdentifier::isValidEmail($email)) {
            return;
        }

        $account = trim($account);

        SendTemplateEmailJob::dispatch($email, self::TEMPLATE_ADMIN_LOGIN_ALERT, [
            'recipient_name' => trim($displayName) !== '' ? trim($displayName) : $account,
            'account' => $account,
            'login_at' => now()->format('Y-m-d H:i:s'),
            'ip' => $ip,
            'device' => $this->resolveUserAgentSummary($userAgent),
        ]);
    }

    public function sendPasswordChangedEmailAlertToAddress(
        string $email,
        string $displayName,
        string $changedAt,
        string $ip,
        ?string $userAgent = null
    ): void {
        $email = trim($email);
        if ($email === '') {
            throw new \InvalidArgumentException('密码变更提醒邮箱不能为空');
        }

        $displayName = trim($displayName);
        if ($displayName === '') {
            $displayName = $email;
        }

        $params = [
            'display_name' => $displayName,
            'bind_type' => '登录密码',
            'bind_account' => '已变更',
            'changed_at' => $changedAt,
            'ip' => $ip,
            'device' => $this->resolveUserAgentSummary($userAgent),
        ];

        $this->sendTemplateEmail($email, self::TEMPLATE_PASSWORD_CHANGED_ALERT, $params);
        $this->sendSceneSms($email, 'security_changed', self::TEMPLATE_PASSWORD_CHANGED_ALERT, $params);
    }

    public function sendPhoneChangedEmailAlertToAddress(
        string $email,
        string $displayName,
        string $oldPhone,
        string $newPhone,
        string $changedAt,
        string $ip,
        ?string $userAgent = null
    ): void {
        $email = trim($email);
        if ($email === '') {
            throw new \InvalidArgumentException('手机号变更提醒邮箱不能为空');
        }

        $displayName = trim($displayName);
        if ($displayName === '') {
            $displayName = $email;
        }

        $params = [
            'display_name' => $displayName,
            'bind_type' => '安全手机号',
            'bind_account' => trim($newPhone) !== '' ? $this->maskPhone($newPhone) : '未设置',
            'old_phone' => trim($oldPhone) !== '' ? $this->maskPhone($oldPhone) : '未设置',
            'new_phone' => trim($newPhone) !== '' ? $this->maskPhone($newPhone) : '未设置',
            'changed_at' => $changedAt,
            'ip' => $ip,
            'device' => $this->resolveUserAgentSummary($userAgent),
        ];

        $this->sendTemplateEmail($email, self::TEMPLATE_PHONE_CHANGED_ALERT, $params);
        $this->sendSceneSms($email, 'security_changed', self::TEMPLATE_PHONE_CHANGED_ALERT, $params);
    }

    public function sendEmailChangedEmailAlertToAddress(
        string $oldEmail,
        string $newEmail,
        string $displayName,
        string $changedAt,
        string $ip,
        ?string $userAgent = null
    ): void {
        $recipients = array_values(array_unique(array_filter([
            trim($oldEmail),
            trim($newEmail),
        ])));

        if ($recipients === []) {
            throw new \InvalidArgumentException('邮箱变更提醒邮箱不能为空');
        }

        $resolvedDisplayName = trim($displayName) !== '' ? trim($displayName) : ($recipients[0] ?? '');

        $params = [
            'display_name' => $resolvedDisplayName,
            'bind_type' => '安全邮箱',
            'bind_account' => trim($newEmail) !== '' ? $this->maskEmail($newEmail) : '未设置',
            'old_email' => trim($oldEmail) !== '' ? $this->maskEmail($oldEmail) : '未设置',
            'new_email' => trim($newEmail) !== '' ? $this->maskEmail($newEmail) : '未设置',
            'changed_at' => $changedAt,
            'ip' => $ip,
            'device' => $this->resolveUserAgentSummary($userAgent),
        ];

        foreach ($recipients as $recipient) {
            $this->sendTemplateEmail($recipient, self::TEMPLATE_EMAIL_CHANGED_ALERT, $params);
        }

        // 邮箱变更后账号主邮箱是新邮箱；找不到用户时回退旧邮箱，短信只发一次。
        $this->sendSceneSms(
            trim($newEmail) !== '' ? $newEmail : trim($oldEmail),
            'security_changed',
            self::TEMPLATE_EMAIL_CHANGED_ALERT,
            $params
        );
    }

    /**
     * 邮件提醒已由自身方法发送，这里只补该场景的短信渠道。
     *
     * 登录/安全提醒历史上是邮件专用方法，不经过 SendTemplateEmailJob；
     * 场景短信开关打开后需要同样触达短信。查找用户失败、手机号缺失或短信
     * 发送失败都只记录日志，不影响已经完成的邮件提醒。
     *
     * @param  array<string, mixed>  $params
     */
    private function sendSceneSms(string $email, string $scene, string $templateCode, array $params): void
    {
        $email = trim($email);
        if ($email === '') {
            return;
        }

        $user = User::query()->where('email', $email)->first(['id', 'phone']);
        if (! $user instanceof User) {
            return;
        }

        $mobile = trim((string) $user->phone);
        if ($mobile === '') {
            return;
        }

        try {
            app(MessageDispatcher::class)->sendNow(
                'notification.'.$scene.'.'.hash('sha256', $email.'|'.$scene.'|'.microtime(true).'|'.random_int(1, 999999)),
                $scene,
                'notification',
                0,
                [[
                    'audience' => 'customer',
                    'account_id' => (int) $user->id,
                    'target_key' => 'email:'.$email,
                    'email' => $email,
                    'mobile' => $mobile,
                    'name' => (string) ($params['display_name'] ?? $email),
                ]],
                $params,
                'customer',
                $templateCode,
                ['sms'],
            );
        } catch (\Throwable $exception) {
            Log::warning('[短信] 登录/安全提醒发送失败', [
                'scene' => $scene,
                'email' => $email,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    /**
     * message_logs 告警文案中的渠道名。
     */
    protected function messageChannelLabel(): string
    {
        return '邮件';
    }

    /**
     * 邮件模板布尔参数的 false 字面量为 '0'（短信侧为 ''，历史行为差异，保持各自输出）。
     */
    protected function stringifyBoolFalse(): string
    {
        return '0';
    }

    /**
     * @return array{id: int|null}
     */
    // 邮件日志明文保存完整正文，供管理端真实审计；管理员端不做脱敏（项目红线）
    private function createEmailLog(
        string $to,
        string $subject,
        string $content,
        ?string $templateCode,
        ?string $deliveryKey = null,
    ): array {
        $traceId = $this->notificationTraceId('email', $templateCode);
        $deliveryKey = trim((string) $deliveryKey);

        // 队列重试复用同一条逻辑消息：按 delivery_key 找回首次尝试创建的日志行，
        // 每次尝试单独落 message_delivery_attempts。
        if ($deliveryKey !== '') {
            $existing = MessageLog::query()
                ->where('channel', 'email')
                ->where('delivery_key', $deliveryKey)
                ->first();
            if ($existing instanceof MessageLog) {
                return [
                    'id' => (int) $existing->getKey(),
                ];
            }
        }

        try {
            $log = MessageLog::create(array_merge([
                'channel' => 'email',
                'recipient' => $to,
                'template_code' => $templateCode,
                'subject' => $subject,
                'content' => $content,
                'status' => 'pending',
                'origin_type' => 'email_send',
                'origin_id' => 0,
                'delivery_key' => $deliveryKey !== '' ? $deliveryKey : null,
            ], $this->mailAuditPayload($traceId)));

            return [
                'id' => (int) $log->getKey(),
            ];
        } catch (\Throwable $exception) {
            Log::warning('邮件日志写入失败，已跳过日志写入继续发送', [
                'recipient' => $to,
                'template_code' => $templateCode,
                'message' => $exception->getMessage(),
            ]);
        }

        return [
            'id' => null,
        ];
    }

    /**
     * @return array<string, mixed>
     */
    private function mailAuditPayload(string $traceId): array
    {
        $context = $this->driverBindingResolver()->mailContext();

        return [
            'plugin_id' => $context['plugin_id'],
            'driver_key' => $context['driver_key'],
            'trace_id' => $traceId,
        ];
    }

    private function driverBindingResolver(): IntegrationDriverBindingResolver
    {
        return $this->driverBindingResolver ??= app(IntegrationDriverBindingResolver::class);
    }

    private function resolveUserAgentSummary(?string $userAgent): string
    {
        $ua = mb_strtolower(trim((string) $userAgent));

        if ($ua === '') {
            return '未知设备';
        }

        $platform = match (true) {
            str_contains($ua, 'iphone') || str_contains($ua, 'ios') => 'iPhone',
            str_contains($ua, 'ipad') => 'iPad',
            str_contains($ua, 'android') => 'Android',
            str_contains($ua, 'windows') => 'Windows',
            str_contains($ua, 'mac os') || str_contains($ua, 'macintosh') => 'macOS',
            str_contains($ua, 'linux') => 'Linux',
            default => '未知平台',
        };

        $browser = match (true) {
            str_contains($ua, 'edg') => 'Edge',
            str_contains($ua, 'chrome') && ! str_contains($ua, 'edg') => 'Chrome',
            str_contains($ua, 'safari') && ! str_contains($ua, 'chrome') => 'Safari',
            str_contains($ua, 'firefox') => 'Firefox',
            str_contains($ua, 'micromessenger') => '微信',
            default => '未知浏览器',
        };

        return "{$platform} / {$browser}";
    }

    private function maskPhone(string $phone): string
    {
        $digits = preg_replace('/\D+/', '', $phone) ?? '';
        if ($digits === '') {
            return '';
        }

        if (strlen($digits) <= 7) {
            return $digits;
        }

        return substr($digits, 0, 3).'****'.substr($digits, -4);
    }

    private function maskEmail(string $email): string
    {
        $normalized = trim($email);
        if ($normalized === '' || ! str_contains($normalized, '@')) {
            return $normalized;
        }

        [$name, $domain] = explode('@', $normalized, 2);
        $nameLength = mb_strlen($name);
        if ($nameLength <= 2) {
            return mb_substr($name, 0, 1).'*@'.$domain;
        }

        return mb_substr($name, 0, 2).str_repeat('*', max($nameLength - 2, 1)).'@'.$domain;
    }

    private function resolveSiteLogo(): string
    {
        $siteLogo = trim((string) Setting::getValue('basic', 'site_logo', SiteConfigPayload::DEFAULT_SITE_LOGO));
        if ($siteLogo === '') {
            $siteLogo = SiteConfigPayload::DEFAULT_SITE_LOGO;
        }

        if (preg_match('/^(https?:)?\/\//i', $siteLogo) === 1) {
            return $siteLogo;
        }

        $resolved = UploadUrl::resolve($siteLogo);
        if ($resolved === null || $resolved === '') {
            return '';
        }

        if (preg_match('/^https?:\/\//i', $resolved) === 1) {
            return $resolved;
        }

        return PublicUrl::website($resolved);
    }

    private function renderTemplateText(string $template, array $params): string
    {
        return $this->renderTemplateWithResolver(
            $template,
            $params,
            fn (string $key) => (string) ($params[$key] ?? '')
        );
    }

    private function renderTemplateContent(string $template, array $params): string
    {
        if ($this->looksLikeHtml($template)) {
            return $this->renderTemplateWithResolver(
                $template,
                $params,
                fn (string $key) => htmlspecialchars((string) ($params[$key] ?? ''), ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8')
            );
        }

        return $this->convertPlainTextToHtml($this->renderTemplateText($template, $params));
    }

    private function renderTemplateWithResolver(string $template, array $params, callable $resolver): string
    {
        $rendered = preg_replace_callback(
            '/\{\{#([a-zA-Z0-9_]+)\}\}(.*?)\{\{\/\1\}\}/su',
            function (array $matches) use ($params) {
                $key = (string) ($matches[1] ?? '');
                $value = $params[$key] ?? '';

                return $this->hasTemplateValue($value) ? (string) ($matches[2] ?? '') : '';
            },
            $template
        ) ?? $template;

        $rendered = preg_replace_callback(
            '/\{\{\s*([a-zA-Z0-9_]+)\s*\}\}/u',
            fn (array $matches) => (string) $resolver((string) ($matches[1] ?? '')),
            $rendered ?? $template
        );

        if (! $this->looksLikeHtml($template)) {
            $rendered = preg_replace("/[ \t]+\n/u", "\n", (string) $rendered) ?? (string) $rendered;
            $rendered = preg_replace("/\n{3,}/u", "\n\n", (string) $rendered) ?? (string) $rendered;
        }

        return trim((string) $rendered);
    }

    private function looksLikeHtml(string $template): bool
    {
        $normalized = ltrim(trim($template));

        return preg_match('/^(<!doctype\s+html|<html\b|<body\b)/iu', $normalized) === 1
            || preg_match('/<([a-z][a-z0-9]*)(\s|>)/iu', $normalized) === 1;
    }

    private function convertPlainTextToHtml(string $content): string
    {
        $content = trim($content);
        if ($content === '') {
            return '<p class="mail-empty">暂无邮件内容</p>';
        }

        $blocks = preg_split("/\n{2,}/u", $content) ?: [];
        $htmlBlocks = [];

        foreach ($blocks as $block) {
            $lines = preg_split("/\n/u", trim((string) $block)) ?: [];
            $lineHtml = implode('<br>', array_map(
                fn (string $line) => htmlspecialchars($line, ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8'),
                array_filter($lines, fn ($line) => trim((string) $line) !== '')
            ));

            if ($lineHtml !== '') {
                $htmlBlocks[] = '<p>'.$lineHtml.'</p>';
            }
        }

        return implode("\n", $htmlBlocks);
    }

    private function buildTemplateEmailHtml(string $subject, string $content): string
    {
        $content = trim($content);
        if ($content === '') {
            $content = '<p class="mail-empty">暂无邮件内容</p>';
        }

        if ($this->looksLikeFullHtmlDocument($content)) {
            return $content;
        }

        return $this->wrapTemplateEmailHtml($subject, $content);
    }

    private function looksLikeFullHtmlDocument(string $content): bool
    {
        $normalized = ltrim(trim($content));

        return preg_match('/^(<!doctype\s+html|<html\b|<body\b)/iu', $normalized) === 1;
    }

    private function wrapTemplateEmailHtml(string $subject, string $content): string
    {
        $subjectHtml = htmlspecialchars($subject, ENT_QUOTES | ENT_SUBSTITUTE, 'UTF-8');

        return <<<HTML
<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>{$subjectHtml}</title>
</head>
<body>
{$content}
</body>
</html>
HTML;
    }

    /**
     * 将 HTML 邮件中的 <style> 内联到各元素，确保 Gmail 等剥离 <head> 的客户端正常渲染。
     */
    private function inlineEmailCss(string $content): string
    {
        $content = trim($content);
        if ($content === '' || ! $this->looksLikeFullHtmlDocument($content)) {
            return $content;
        }

        try {
            return (new CssToInlineStyles)->convert($content);
        } catch (\Throwable) {
            return $content;
        }
    }
}
