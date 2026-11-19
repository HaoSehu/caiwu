<?php

namespace App\Services\Automation;

use App\Constants\InvoiceStatus;
use App\Constants\OrderType;
use App\Constants\ServiceStatus;
use App\Models\AutomationLog;
use App\Models\Invoice;
use App\Models\Service;
use App\Models\User;
use App\Services\Messaging\MessageDispatcher;
use App\Services\Notification\UserNotificationService;
use App\Services\Provisioning\ServiceRenewService;
use App\Services\System\NotificationService;
use App\Services\System\SettingService;
use App\Support\BillingCycleLabels;
use Carbon\Carbon;
use Illuminate\Support\Facades\Log;

class BillingAutomationService
{
    /**
     * 续费履约终态：上游提交结果未确认，停止自动重试、等待人工核实。
     * 与 ServiceRenewService::RENEW_FULFILLMENT_MANUAL_REVIEW 必须保持一致。
     */
    private const RENEW_FULFILLMENT_MANUAL_REVIEW = 'manual_review';

    public function __construct(
        private SettingService $settingService,
        private ServiceRenewService $serviceRenewService,
        private UserNotificationService $userNotificationService,
        private MessageDispatcher $messageDispatcher,
    ) {}

    public function handle(): array
    {
        $config = $this->settingService->getAutomationConfig();

        $results = [
            'renew_notice_sent' => $this->sendRenewNotices($config),
            'auto_renew_upcoming_sent' => $this->sendAutoRenewUpcomingNotices($config),
            'renew_orders_created' => $this->createRenewOrders($config),
            'invoice_pre_due_sent' => $this->sendInvoiceBeforeDueReminders($config),
            'invoice_overdue_sent' => $this->sendInvoiceOverdueReminders($config),
        ];

        // 续费履约补偿：检查已支付但 fulfillment_pending 未清除的账单
        $results['fulfillment_recovered'] = $this->recoverStuckFulfillments();

        return $results;
    }

    // ─── 服务续费提醒 ──────────────────────────────────────────────────────────

    private function sendRenewNotices(array $config): int
    {
        $renewNoticeDays = collect((array) ($config['renew_notice_days_before'] ?? []))
            ->map(fn ($item) => (int) $item)
            ->filter(fn (int $item) => in_array($item, [7, 3, 1], true))
            ->unique()
            ->sort()
            ->values()
            ->all();

        if (! $config['renew_notice_enabled'] || $renewNoticeDays === []) {
            return 0;
        }

        $resolvedNow = now();
        $maxRenewNoticeDays = max($renewNoticeDays);

        // 仅通知正常与已暂停的服务（已取消、已终止不再提醒）
        $services = Service::query()
            ->with('user:id,email,nickname')
            ->whereIn('status', [ServiceStatus::ACTIVE, ServiceStatus::SUSPENDED])
            ->whereNotNull('expires_at')
            ->whereBetween('expires_at', [
                $resolvedNow->copy()->startOfDay(),
                $resolvedNow->copy()->addDays($maxRenewNoticeDays)->endOfDay(),
            ])
            ->get();

        $count = 0;

        foreach ($services as $service) {
            $email = trim((string) ($service->user?->email ?? ''));
            if ($email === '') {
                continue;
            }

            $expiresAt = $service->expires_at instanceof Carbon
                ? $service->expires_at
                : Carbon::parse($service->expires_at);

            $days = $this->resolveDaysLeft($expiresAt, $resolvedNow);
            $milestoneDays = $this->resolveRenewNoticeMilestone($days, $renewNoticeDays);

            if ($milestoneDays === null) {
                continue;
            }

            $ruleKey = 'expiry:'.$expiresAt->format('Y-m-d').':days:'.$milestoneDays;
            if (! AutomationLog::recordOnce('billing-maintenance', 'renew_notice', 'service', (int) $service->id, $ruleKey)) {
                continue;
            }

            $displayName = $service->user?->display_name ?? '客户';
            $expiryStr = $expiresAt->format('Y-m-d H:i');

            $urgencyLine = $days === 0
                ? "您的服务 {$service->name} 今天到期，请立即续费。"
                : ($days === 1
                    ? "您的服务 {$service->name} 明天到期，请尽快完成续费。"
                    : "您的服务 {$service->name} 将在 {$days} 天后到期。");

            try {
                // 里程碑分档：最早档（如提前 7 天）发第 1 次提醒（100018），其余档发第 2 次加急提醒（100019）。
                // 两档都落在 service_due 场景，按模板编号取对应正文；urgency_message 为催办文案。
                $renewTemplateCode = $milestoneDays === $maxRenewNoticeDays
                    ? NotificationService::TEMPLATE_SERVICE_RENEW_REMINDER
                    : NotificationService::TEMPLATE_SERVICE_SECOND_RENEW_REMINDER;

                $this->messageDispatcher->sendNow(
                    'service.renew_notice.'.$service->id.'.'.$ruleKey,
                    'service_due',
                    'service',
                    (int) $service->id,
                    [$this->customerRecipient($service->user, $email, $displayName)],
                    [
                        'display_name' => $displayName,
                        'service_name' => (string) $service->name,
                        'days_left' => $days,
                        'expires_at' => $expiryStr,
                        'billing_cycle_label' => BillingCycleLabels::label((string) $service->billing_cycle),
                        'urgency_message' => $urgencyLine,
                    ],
                    'customer',
                    $renewTemplateCode
                );
                $this->userNotificationService->createForScene(
                    (int) $service->user_id,
                    'service_due',
                    '服务续费提醒',
                    $urgencyLine,
                    '/client/services/'.$service->id,
                    ['service_name' => (string) $service->name, 'urgency_message' => $urgencyLine],
                    ['service_id' => (int) $service->id, 'days_left' => $days, 'expires_at' => $expiryStr]
                );
                AutomationLog::markExecuted(
                    'billing-maintenance',
                    'renew_notice',
                    'service',
                    (int) $service->id,
                    $ruleKey,
                    [
                        'email' => $email,
                        'days_left' => $days,
                        'expires_at' => $expiryStr,
                    ]
                );
                $count++;
            } catch (\Throwable $exception) {
                AutomationLog::forgetRecord('billing-maintenance', 'renew_notice', 'service', (int) $service->id, $ruleKey);
                Log::warning('[定时任务] 服务续费提醒发送失败', [
                    'service_id' => $service->id,
                    'email' => $email,
                    'message' => $exception->getMessage(),
                ]);
            }
        }

        return $count;
    }

    // ─── 即将自动续费提醒 ──────────────────────────────────────────────────────

    /**
     * 在自动续费执行前 1 天，向开启了自动续费的用户发送"即将自动续费"邮件通知。
     *
     * 通知时机 = auto_renew_days_before + 1 天，即比实际扣款日早 1 天。
     * 示例：auto_renew_days_before=3 → 到期前 4 天发送通知，到期前 3 天扣款。
     */
    private function sendAutoRenewUpcomingNotices(array $config): int
    {
        if (! $config['renew_notice_enabled']) {
            return 0;
        }

        $autoRenewDays = (int) config('idc.auto_renew_days_before', 3);
        $noticeDay = $autoRenewDays + 1; // 自动续费前 1 天通知

        $resolvedNow = now();
        $targetDate = $resolvedNow->copy()->addDays($noticeDay)->toDateString();

        $services = Service::query()
            ->with('user:id,email,nickname')
            ->where('auto_renew', 1)
            ->where('status', ServiceStatus::ACTIVE)
            ->whereNotNull('expires_at')
            ->whereBetween('expires_at', [
                $targetDate.' 00:00:00',
                $targetDate.' 23:59:59',
            ])
            ->get();

        $count = 0;

        foreach ($services as $service) {
            $email = trim((string) ($service->user?->email ?? ''));
            if ($email === '') {
                continue;
            }

            $expiresAt = $service->expires_at instanceof Carbon
                ? $service->expires_at
                : Carbon::parse($service->expires_at);

            $ruleKey = 'expiry:'.$expiresAt->format('Y-m-d').':auto_renew_upcoming:'.$noticeDay;
            if (! AutomationLog::recordOnce(
                'billing-maintenance', 'auto_renew_upcoming', 'service', (int) $service->id, $ruleKey
            )) {
                continue;
            }

            $displayName = $service->user?->display_name ?? '客户';
            $expiryStr = $expiresAt->format('Y-m-d H:i');
            $autoRenewDate = $expiresAt->copy()->subDays($autoRenewDays)->format('Y-m-d');
            $cycleLabel = BillingCycleLabels::label((string) $service->billing_cycle);

            $urgencyLine = "您的服务 {$service->name} 将于 {$autoRenewDate} 由系统自动续费（{$cycleLabel}），请确保账户余额充足。如不希望自动续费，请在 {$autoRenewDate} 前登录控制台关闭自动续费。";

            try {
                $this->messageDispatcher->sendNow(
                    'service.auto_renew_upcoming.'.$service->id.'.'.$ruleKey,
                    'auto_renew_upcoming',
                    'service',
                    (int) $service->id,
                    [$this->customerRecipient($service->user, $email, $displayName)],
                    [
                        'display_name' => $displayName,
                        'service_name' => (string) $service->name,
                        'hostname' => (string) ($service->domain ?? ''),
                        'expires_at' => $expiryStr,
                        'auto_renew_date' => $autoRenewDate,
                        'billing_cycle_label' => $cycleLabel,
                        'urgency_message' => $urgencyLine,
                    ]
                );
                $this->userNotificationService->createForScene(
                    (int) $service->user_id,
                    'auto_renew_upcoming',
                    '即将自动续费',
                    $urgencyLine,
                    '/client/services/'.$service->id,
                    ['urgency_message' => $urgencyLine],
                    ['service_id' => (int) $service->id, 'expires_at' => $expiryStr, 'auto_renew_date' => $autoRenewDate]
                );
                AutomationLog::markExecuted(
                    'billing-maintenance',
                    'auto_renew_upcoming',
                    'service',
                    (int) $service->id,
                    $ruleKey,
                    [
                        'email' => $email,
                        'expires_at' => $expiryStr,
                        'auto_renew_date' => $autoRenewDate,
                    ]
                );
                $count++;
            } catch (\Throwable $exception) {
                AutomationLog::forgetRecord('billing-maintenance', 'auto_renew_upcoming', 'service', (int) $service->id, $ruleKey);
                Log::warning('[定时任务] 自动续费预告发送失败', [
                    'service_id' => $service->id,
                    'email' => $email,
                    'message' => $exception->getMessage(),
                ]);
            }
        }

        return $count;
    }

    // ─── 自动生成续费账单 ──────────────────────────────────────────────────────

    /**
     * 自动续费账单生成后通知客户（模板 100015）。
     * createRenewOrders 的建单已由 AutomationLog recordOnce 包裹，本通知随建单天然单次；
     * 发送失败仅告警，不回滚建单、不影响调度批处理。
     */
    private function sendAutoRenewNoticeEmail(User $user, Service $service, Invoice $invoice): void
    {
        $email = trim((string) ($user->email ?? ''));
        if ($email === '') {
            return;
        }

        try {
            $this->messageDispatcher->sendNow(
                'invoice.auto_renew_notice.'.$invoice->id,
                'auto_renew_notice',
                'invoice',
                (int) $invoice->id,
                [$this->customerRecipient($user, $email, (string) ($user->display_name ?? '客户'))],
                [
                    'display_name' => (string) ($user->display_name ?? '客户'),
                    'service_name' => (string) $service->name,
                    'order_no' => (string) ($invoice->order?->order_no ?? ''),
                    'invoice_no' => (string) $invoice->invoice_no,
                    'amount' => number_format((float) $invoice->amount, 2, '.', ''),
                    'renewed_at' => now()->format('Y-m-d H:i:s'),
                    'notice_message' => '系统已生成自动续费账单，请确保账户余额充足，以便按时完成自动扣款。',
                ]
            );

            // 站内消息：受管理端「自动续费通知」场景的站内消息开关控制。
            // 此处只是「续费账单已生成」，真正扣款由 AutoRenewService 异步执行，文案不得写成已完成。
            $this->userNotificationService->createForScene(
                (int) $user->id,
                'auto_renew_notice',
                '自动续费账单已生成',
                '您的服务「'.$service->name.'」的自动续费账单已生成，账单号 '.$invoice->invoice_no.'，金额 '.number_format((float) $invoice->amount, 2, '.', '').' 元，请确保账户余额充足以便自动扣款。',
                '/client/services/'.$service->id,
                [
                    'service_name' => (string) $service->name,
                    'invoice_no' => (string) $invoice->invoice_no,
                    'amount' => number_format((float) $invoice->amount, 2, '.', ''),
                ],
                ['service_id' => (int) $service->id, 'invoice_id' => (int) $invoice->id]
            );
        } catch (\Throwable $exception) {
            Log::warning('[定时任务] 自动续费通知发送失败', [
                'service_id' => $service->id,
                'email' => $email,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function createRenewOrders(array $config): int
    {
        $renewNoticeDays = collect((array) ($config['renew_notice_days_before'] ?? []))
            ->map(fn ($item) => (int) $item)
            ->filter(fn (int $item) => in_array($item, [7, 3, 1], true))
            ->unique()
            ->sort()
            ->values()
            ->all();

        if (! $config['renew_create_invoice_enabled'] || $renewNoticeDays === []) {
            return 0;
        }

        $resolvedNow = now();
        // 取最大提前天数作为建单窗口，窗口内若此前未建单则补建一次。
        $triggerDays = max($renewNoticeDays);

        $services = Service::query()
            ->with('user:id,email,nickname')
            ->where('status', ServiceStatus::ACTIVE)
            ->where('auto_renew', 1)
            ->whereNotNull('expires_at')
            ->whereBetween('expires_at', [
                $resolvedNow->copy()->startOfDay(),
                $resolvedNow->copy()->addDays($triggerDays)->endOfDay(),
            ])
            ->get();

        $count = 0;

        foreach ($services as $service) {
            $renewUser = $service->user;
            if (! $renewUser instanceof User) {
                continue;
            }

            $expiresAt = $service->expires_at instanceof Carbon
                ? $service->expires_at
                : Carbon::parse($service->expires_at);

            $days = $this->resolveDaysLeft($expiresAt, $resolvedNow);
            if ($days < 0 || $days > $triggerDays) {
                continue;
            }

            $ruleKey = 'expiry:'.$expiresAt->format('Y-m-d').':auto_order:'.$triggerDays;
            if (! AutomationLog::recordOnce(
                'billing-maintenance', 'renew_order_create', 'service', (int) $service->id, $ruleKey
            )) {
                continue;
            }

            try {
                $invoice = $this->serviceRenewService->createRenewInvoiceForUser(
                    $renewUser, (int) $service->id, (string) $service->billing_cycle
                );
                $this->sendAutoRenewNoticeEmail($renewUser, $service, $invoice);
                Log::info('[定时任务] 自动生成续费订单', [
                    'service_id' => $service->id,
                    'days_left' => $days,
                ]);
                AutomationLog::markExecuted(
                    'billing-maintenance',
                    'renew_order_create',
                    'service',
                    (int) $service->id,
                    $ruleKey,
                    [
                        'days_left' => $days,
                        'expires_at' => $expiresAt->format('Y-m-d H:i:s'),
                    ]
                );
                $count++;
            } catch (\Throwable $exception) {
                AutomationLog::forgetRecord('billing-maintenance', 'renew_order_create', 'service', (int) $service->id, $ruleKey);
                Log::warning('[定时任务] 自动生成续费订单失败', [
                    'service_id' => $service->id,
                    'message' => $exception->getMessage(),
                ]);
            }
        }

        return $count;
    }

    // ─── 账单到期前提醒 ────────────────────────────────────────────────────────

    private function sendInvoiceBeforeDueReminders(array $config): int
    {
        if (! $config['invoice_unpaid_reminder_enabled'] || $config['invoice_unpaid_before_due_days'] < 0) {
            return 0;
        }

        // 里程碑分档：第一档（invoice_unpaid_before_due_days）发首次提醒（100011），
        // 第二档（invoice_unpaid_second_reminder_days，0=当天，需更临近第一档）发第二次提醒（100012）；
        // 第二档与第一档重合或更早时忽略，避免同档重复发信。
        $firstDays = (int) $config['invoice_unpaid_before_due_days'];
        $secondDays = (int) ($config['invoice_unpaid_second_reminder_days'] ?? 0);

        $milestoneTemplates = [
            $firstDays => NotificationService::TEMPLATE_INVOICE_PAYMENT_REMINDER,
        ];
        if ($secondDays < $firstDays) {
            $milestoneTemplates[$secondDays] = NotificationService::TEMPLATE_INVOICE_SECOND_PAYMENT_REMINDER;
        }

        $invoices = Invoice::query()
            ->with(['user:id,email,nickname', 'order.product:id,product_type,service_type_code,product_group_id'])
            ->where('status', InvoiceStatus::UNPAID)
            ->whereNotNull('due_date')
            ->get();

        $count = 0;

        foreach ($invoices as $invoice) {
            $dueDate = Carbon::parse($invoice->due_date);
            $days = (int) now()->startOfDay()->diffInDays($dueDate->copy()->startOfDay(), false);

            if (! array_key_exists($days, $milestoneTemplates)) {
                continue;
            }

            $ruleKey = 'due:'.$dueDate->format('Y-m-d').':before:'.$days;
            if (! AutomationLog::recordOnce(
                'billing-maintenance', 'invoice_before_due', 'invoice', (int) $invoice->id, $ruleKey
            )) {
                continue;
            }

            $tailText = $days === 0
                ? '账单今天到期，请立即完成付款，避免账单逾期影响您的服务使用。'
                : ($days === 1
                    ? '账单明天到期，请尽快完成付款。'
                    : "账单将在 {$days} 天后到期，请及时完成付款。");

            if ($this->sendInvoiceReminderEmail(
                $invoice,
                $milestoneTemplates[$days],
                $tailText
            )) {
                AutomationLog::markExecuted(
                    'billing-maintenance',
                    'invoice_before_due',
                    'invoice',
                    (int) $invoice->id,
                    $ruleKey,
                    [
                        'days_before_due' => $days,
                        'due_date' => $dueDate->format('Y-m-d'),
                    ]
                );
                $count++;

                continue;
            }

            AutomationLog::forgetRecord('billing-maintenance', 'invoice_before_due', 'invoice', (int) $invoice->id, $ruleKey);
        }

        return $count;
    }

    // ─── 账单逾期后催付 ────────────────────────────────────────────────────────

    private function sendInvoiceOverdueReminders(array $config): int
    {
        if (! $config['invoice_unpaid_reminder_enabled'] || $config['invoice_overdue_reminder_days'] === []) {
            return 0;
        }

        $invoices = Invoice::query()
            ->with(['user:id,email,nickname', 'order.product:id,product_type,service_type_code,product_group_id'])
            ->where('status', InvoiceStatus::UNPAID)
            ->whereNotNull('due_date')
            ->get();

        $count = 0;

        foreach ($invoices as $invoice) {
            $dueDate = Carbon::parse($invoice->due_date);
            $overdue = (int) $dueDate->copy()->startOfDay()->diffInDays(now()->startOfDay(), false);

            if ($overdue <= 0 || ! in_array($overdue, $config['invoice_overdue_reminder_days'], true)) {
                continue;
            }

            $ruleKey = 'due:'.$dueDate->format('Y-m-d').':overdue:'.$overdue;
            if (! AutomationLog::recordOnce(
                'billing-maintenance', 'invoice_overdue', 'invoice', (int) $invoice->id, $ruleKey
            )) {
                continue;
            }

            $tailText = "账单已逾期 {$overdue} 天，请尽快完成付款，以避免影响您的服务使用。若继续未付，我们将按相关条款处理。";

            if ($this->sendInvoiceReminderEmail(
                $invoice,
                NotificationService::TEMPLATE_INVOICE_OVERDUE_REMINDER,
                $tailText
            )) {
                AutomationLog::markExecuted(
                    'billing-maintenance',
                    'invoice_overdue',
                    'invoice',
                    (int) $invoice->id,
                    $ruleKey,
                    [
                        'overdue_days' => $overdue,
                        'due_date' => $dueDate->format('Y-m-d'),
                    ]
                );
                $count++;

                continue;
            }

            AutomationLog::forgetRecord('billing-maintenance', 'invoice_overdue', 'invoice', (int) $invoice->id, $ruleKey);
        }

        return $count;
    }

    // ─── 公共邮件发送 ──────────────────────────────────────────────────────────

    /**
     * 构造同步消息发送的客户收件人。
     *
     * @return array{audience: string, account_id: int, target_key: string, email: string, mobile: string, name: string}
     */
    private function customerRecipient(?User $user, string $email, string $displayName): array
    {
        $userId = (int) ($user->id ?? 0);

        return [
            'audience' => 'customer',
            'account_id' => $userId,
            'target_key' => 'user:'.$userId,
            'email' => $email,
            'mobile' => (string) ($user->phone ?? ''),
            'name' => $displayName,
        ];
    }

    private function sendInvoiceReminderEmail(Invoice $invoice, string $templateCode, string $tailText): bool
    {
        $email = trim((string) ($invoice->user?->email ?? ''));
        if ($email === '') {
            return false;
        }

        $displayName = $invoice->user?->display_name ?? '客户';
        $dueDate = Carbon::parse($invoice->due_date)->format('Y-m-d');
        $productName = trim((string) ($invoice->order?->display_product_name ?? ''));
        if ($productName === '') {
            $productName = (string) $invoice->display_product_name;
        }

        try {
            $this->messageDispatcher->sendNow(
                'invoice.reminder.'.$invoice->id.'.'.$templateCode,
                'invoice_payment_reminder',
                'invoice',
                (int) $invoice->id,
                [$this->customerRecipient($invoice->user, $email, $displayName)],
                [
                    'display_name' => $displayName,
                    'invoice_no' => (string) $invoice->invoice_no,
                    'order_no' => (string) ($invoice->order?->order_no ?? ''),
                    'product_name' => $productName,
                    'product_first_time' => $invoice->created_at?->format('Y-m-d H:i:s') ?? '',
                    'hostname' => (string) (Service::query()->whereKey($invoice->service_id)->value('domain') ?? ''),
                    'amount' => number_format((float) $invoice->amount, 2, '.', ''),
                    'due_date' => $dueDate,
                    'notice_message' => $tailText,
                ],
                'customer',
                $templateCode
            );

            // 站内信标题跟随里程碑档位（第 1/2 次提醒、第 3 次即逾期提醒），
            // 正文取调用方传入的催办文案。
            $userId = (int) ($invoice->user_id ?? $invoice->user->id ?? 0);
            if ($userId > 0) {
                $title = match ($templateCode) {
                    NotificationService::TEMPLATE_INVOICE_SECOND_PAYMENT_REMINDER => '账单二次提醒',
                    NotificationService::TEMPLATE_INVOICE_OVERDUE_REMINDER => '账单逾期提醒',
                    default => '账单待支付提醒',
                };
                $this->userNotificationService->createForScene(
                    $userId,
                    'invoice_payment_reminder',
                    $title,
                    $tailText,
                    '/client/invoices/'.$invoice->id,
                    ['notice_message' => $tailText],
                    ['invoice_id' => (int) $invoice->id, 'amount' => (float) $invoice->amount, 'due_date' => $dueDate]
                );
            }

            return true;
        } catch (\Throwable $exception) {
            Log::warning('[定时任务] 账单提醒邮件发送失败', [
                'invoice_id' => $invoice->id,
                'email' => $email,
                'message' => $exception->getMessage(),
            ]);

            return false;
        }
    }

    private function resolveDaysLeft(Carbon $expiresAt, ?Carbon $resolvedNow = null): int
    {
        $now = $resolvedNow?->copy() ?? now();

        return (int) $now->startOfDay()->diffInDays($expiresAt->copy()->startOfDay(), false);
    }

    private function resolveRenewNoticeMilestone(int $daysLeft, array $renewNoticeDays): ?int
    {
        if ($daysLeft < 0) {
            return null;
        }

        foreach ($renewNoticeDays as $milestoneDays) {
            if ($daysLeft <= (int) $milestoneDays) {
                return (int) $milestoneDays;
            }
        }

        return null;
    }

    /**
     * 续费履约补偿恢复
     *
     * 扫描已支付但 fulfillment_pending 未清除的续费账单，
     * 重新触发续费履约流程以修复支付事务提交后 handlePaidInvoice 未完成导致的缺口。
     */
    private function recoverStuckFulfillments(): int
    {
        // 用独立列 + 索引过滤（原实现全表取回后 PHP 过滤，账单量大时是内存与
        // 扫描双热点）。pending_at 超时只捞停留超过 5 分钟的行，避免扫描到正在履约的账单。
        $stuckInvoices = Invoice::query()
            ->with(['service.product.supplier'])
            ->where('status', InvoiceStatus::PAID)
            ->where('type', OrderType::RENEW)
            ->where('fulfillment_pending', true)
            ->where('fulfillment_pending_at', '<=', now()->subMinutes(5))
            ->get();

        $count = 0;

        foreach ($stuckInvoices as $invoice) {
            try {
                // 检查是否已被其他进程处理（重新读取，不复用列表快照）
                $invoice->refresh();
                if (! (bool) $invoice->fulfillment_pending) {
                    continue;
                }

                // 检查服务是否已续费
                $service = $invoice->service;
                if ($service) {
                    $renewProvisionData = is_array($service->provision_data ?? null) ? $service->provision_data : [];
                    if ((int) ($renewProvisionData['last_renew_invoice_id'] ?? 0) === (int) $invoice->id) {
                        // 实际已履约完成，仅需清除标记
                        $invoice->forceFill([
                            'fulfillment_pending' => false,
                            'fulfillment_cleared_at' => now(),
                        ])->saveQuietly();
                        $count++;

                        continue;
                    }
                }

                // 上游提交结果未确认的单据：已由 ServiceRenewService 判为 manual_review，
                // 明确停止自动重试（再提交可能二次扣供应商余额）。这里只把履约标记收尾，
                // 让账单退出"待重试"状态，而不是每小时重跑一遍再打两条日志。
                $currentProvisionData = $service
                    ? (is_array($service->provision_data ?? null) ? $service->provision_data : [])
                    : [];
                if ($service && $this->isRenewAwaitingManualReview($invoice, $currentProvisionData)) {
                    $invoice->forceFill([
                        'fulfillment_pending' => false,
                        'fulfillment_cleared_at' => now(),
                    ])->saveQuietly();
                    // 旧数据没有 manual_review 状态、只靠 renew_error 兜底命中；
                    // 补写终态，让后续判定走状态字段而不是字符串匹配。
                    $this->serviceRenewService->markRenewAwaitingManualReview($service, $invoice, (string) ($currentProvisionData['renew_error'] ?? ''));

                    Log::warning('[定时任务] 续费履约转人工核实，停止自动重试', [
                        'invoice_id' => $invoice->id,
                        'invoice_no' => $invoice->invoice_no ?? '',
                        'service_id' => (int) $service->id,
                        'renew_error' => (string) ($currentProvisionData['renew_error'] ?? ''),
                    ]);
                    $count++;

                    continue;
                }

                // 重新触发续费履约；只有已实际完成时才能清除 pending。
                $service = $this->serviceRenewService->processPaidRenewInvoice($invoice);
                if (! $this->serviceRenewService->isRenewInvoiceFulfilled($invoice, $service)) {
                    Log::warning('[定时任务] 续费履约补偿尚未完成，保留 pending 等待后续重试', [
                        'invoice_id' => $invoice->id,
                        'invoice_no' => $invoice->invoice_no ?? '',
                    ]);

                    continue;
                }

                $invoice->forceFill([
                    'fulfillment_pending' => false,
                    'fulfillment_cleared_at' => now(),
                ])->saveQuietly();

                Log::info('[定时任务] 续费履约补偿恢复成功', [
                    'invoice_id' => $invoice->id,
                    'invoice_no' => $invoice->invoice_no ?? '',
                ]);
                $count++;
            } catch (\Throwable $exception) {
                Log::warning('[定时任务] 续费履约补偿恢复失败', [
                    'invoice_id' => $invoice->id,
                    'invoice_no' => $invoice->invoice_no ?? '',
                    'message' => $exception->getMessage(),
                ]);
            }
        }

        return $count;
    }

    /**
     * 该续费账单是否已进入"上游提交结果未确认、待人工核实"终态。
     *
     * 判定依据是 ServiceRenewService 写入的 renew_fulfillment_status=manual_review
     * （同时以 renew_error 兜底旧数据）。命中即不可自动重试——上游可能已扣供应商
     * 余额，重复提交会造成二次扣款。
     *
     * @param  array<string,mixed>  $provisionData
     */
    private function isRenewAwaitingManualReview(Invoice $invoice, array $provisionData): bool
    {
        $status = (string) ($provisionData['renew_fulfillment_status'] ?? '');
        $error = (string) ($provisionData['renew_error'] ?? '');

        $belongsToThisInvoice = (int) ($provisionData['renew_invoice_id'] ?? 0) === (int) $invoice->id
            || (int) ($provisionData['last_renew_invoice_id'] ?? 0) === (int) $invoice->id;

        if (! $belongsToThisInvoice) {
            return false;
        }

        return $status === self::RENEW_FULFILLMENT_MANUAL_REVIEW
            || str_contains($error, '结果未确认');
    }
}
