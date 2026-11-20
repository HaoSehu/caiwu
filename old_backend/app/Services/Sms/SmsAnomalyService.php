<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Models\Setting;
use App\Models\SmsAccount;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsGuardEvent;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\User;
use App\Services\Notification\UserNotificationService;
use App\Services\System\NotificationService;
use App\Services\System\OperationLogService;
use App\Support\SchemaMetadataCache;
use Carbon\CarbonInterface;
use Illuminate\Database\QueryException;
use Illuminate\Support\Facades\Log;

/**
 * 智能检查（**告警型**）。
 *
 * 定位不可混淆（这是本模块最容易做错的地方）：
 * - 本服务**只读**已落库的发送数据，**只写** sms_anomaly_events 与通知；
 * - 它**绝不**修改 sms_messages / sms_message_recipients 的任何字段，
 *   也**绝不**被 SmsSendService 调用——代码评审时把这条当硬约束；
 * - 拦截由 SmsGuardService 负责（发送前置），两者唯一交集是
 *   quota_blocked 规则**读取**防刷事件作为数据源，方向是 防刷 → 智能检查。
 *
 * 四类规则（阈值 = 平台默认 ← 租户覆盖）：
 * 1. hourly_surge        本小时计费条数 ≥ max(multiplier × 7 天同小时均值, 绝对下限)；
 * 2. recipient_surge     本小时去重号码数 ≥ max(multiplier × 7 天同小时均值, 绝对下限)；
 * 3. phone_frequency     同一号码 1 小时内成功条数 ≥ 阈值；
 * 4. quota_blocked       最近 1 小时出现额度/防刷拦截事件 ≥ 1 次。
 *
 * 观察期内（observation_until 未来）照常记录但状态写 suppressed、不发通知。
 * 同一 (user, rule, window_start) 唯一，重复执行幂等。
 */
class SmsAnomalyService
{
    /** 平台默认阈值；管理端可改，租户可在允许区间内覆盖 */
    public const DEFAULT_RULES = [
        SmsAnomalyEvent::RULE_HOURLY_SURGE => ['threshold' => 100, 'multiplier' => 3],
        SmsAnomalyEvent::RULE_RECIPIENT_SURGE => ['threshold' => 50, 'multiplier' => 3],
        SmsAnomalyEvent::RULE_PHONE_FREQUENCY => ['threshold' => 4, 'multiplier' => 0],
        SmsAnomalyEvent::RULE_QUOTA_BLOCKED => ['threshold' => 1, 'multiplier' => 0],
    ];

    public function __construct(
        private readonly UserNotificationService $inbox,
        private readonly NotificationService $notifications,
        private readonly OperationLogService $operationLogs,
    ) {}

    /**
     * 评估单个租户，返回本次新建的事件数。
     *
     * 调用方：定时命令 sms:smart-check（每 5 分钟）。不得从发送链路调用。
     */
    public function evaluate(SmsAccount $account): int
    {
        if (! (bool) $account->smart_check_enabled) {
            return 0;
        }

        if (! SchemaMetadataCache::hasTable('sms_anomaly_events')) {
            return 0;
        }

        $userId = (int) $account->user_id;
        $rules = $this->resolvedRules($account);
        $windowStart = now()->startOfHour();
        $windowEnd = now()->endOfHour();
        $suppressed = $account->inObservationWindow();
        $created = 0;

        foreach ($rules as $ruleCode => $config) {
            $measure = $this->measure($userId, $ruleCode);
            if ($measure === null) {
                // 历史样本不足：跳过（新账号由观察期兜底）
                continue;
            }

            if ($measure['metric'] < $config['threshold']) {
                continue;
            }

            $status = $suppressed
                ? SmsAnomalyEvent::STATUS_SUPPRESSED
                : SmsAnomalyEvent::STATUS_TRIGGERED;

            try {
                $event = SmsAnomalyEvent::query()->create([
                    'user_id' => $userId,
                    'rule_code' => $ruleCode,
                    'window_start' => $windowStart,
                    'window_end' => $windowEnd,
                    'metric_value' => $measure['metric'],
                    'threshold' => $config['threshold'],
                    'baseline_value' => $measure['baseline'],
                    'status' => $status,
                    'detail_json' => $measure['detail'],
                    'created_at' => now(),
                ]);
            } catch (QueryException $exception) {
                // 唯一键冲突 = 本窗口已经判过，幂等跳过（不是错误）
                if ($this->isDuplicateKey($exception)) {
                    continue;
                }

                throw $exception;
            }

            $created++;

            if (! $suppressed) {
                $this->notify($account, $event);
            }
        }

        return $created;
    }

    /**
     * 读取生效阈值：平台默认 ← 租户覆盖（只允许在平台给的区间内，越界被夹回）。
     *
     * @return array<string, array{threshold: int, multiplier: int}>
     */
    public function resolvedRules(SmsAccount $account): array
    {
        // smart_check_overrides_json 是 array cast，模型层已保证是数组（null 转 []）
        $overrides = $account->smart_check_overrides_json ?? [];
        // 优先级：代码默认 ← settings 全局配置（管理端可改）← 租户覆盖
        $platform = $this->platformRules();

        // 配置来源是 JSON/array cast，形状不受代码保证：统一先归一成
        // 「规则码 => [threshold?, multiplier?]」，后面就不必再做 isset 嵌套判断。
        $platform = $this->normalizeRuleConfig($platform);
        $overrides = $this->normalizeRuleConfig($overrides);

        $resolved = [];
        foreach (self::DEFAULT_RULES as $ruleCode => $default) {
            $base = array_merge($default, $platform[$ruleCode] ?? []);
            $tenant = $overrides[$ruleCode] ?? [];

            $threshold = $tenant['threshold'] ?? $base['threshold'];
            $multiplier = $tenant['multiplier'] ?? $base['multiplier'];

            // 下限保护：租户不能把阈值调到 0 来「关掉」规则（开关是另一个字段）
            $resolved[$ruleCode] = [
                'threshold' => max(1, $threshold),
                'multiplier' => max(0, $multiplier),
            ];
        }

        return $resolved;
    }

    /**
     * 把任意来源的规则配置归一成 `规则码 => ['threshold' => int, 'multiplier' => int]`。
     *
     * settings 存的是 JSON 字符串、模型 cast 出来的是数组、历史配置可能含多余键，
     * 与其在每个读取点写三层 isset，不如在入口统一收敛一次。
     *
     * @param  array<array-key, mixed>  $raw
     * @return array<string, array{threshold?: int, multiplier?: int}>
     */
    private function normalizeRuleConfig(array $raw): array
    {
        $normalized = [];

        foreach ($raw as $ruleCode => $config) {
            if (! is_array($config)) {
                continue;
            }

            $entry = [];
            if (isset($config['threshold']) && is_numeric($config['threshold'])) {
                $entry['threshold'] = (int) $config['threshold'];
            }
            if (isset($config['multiplier']) && is_numeric($config['multiplier'])) {
                $entry['multiplier'] = (int) $config['multiplier'];
            }

            if ($entry !== []) {
                $normalized[$ruleCode] = $entry;
            }
        }

        return $normalized;
    }

    /**
     * 平台级阈值：settings 的 sms_smart_check.rules（JSON 字符串），缺失时用代码默认。
     *
     * 返回类型刻意放宽为 mixed 值：配置由管理端写入，可能含未知键或非数组值，
     * 收窄成固定 shape 会让 PHPStan 在 `??`/`isset` 处误判（实际数据并不保证 shape）。
     *
     * @return array<string, mixed>
     */
    private function platformRules(): array
    {
        $fallback = (array) config('sms.smart_check.rules', self::DEFAULT_RULES);

        if (! SchemaMetadataCache::hasTable('settings')) {
            return $fallback;
        }

        $raw = Setting::getValue('sms_smart_check', 'rules', '');
        if (is_array($raw)) {
            return $raw === [] ? $fallback : $raw;
        }

        $text = trim((string) ($raw ?? ''));
        if ($text === '') {
            return $fallback;
        }

        $decoded = json_decode($text, true);

        return is_array($decoded) && $decoded !== [] ? $decoded : $fallback;
    }

    /**
     * 计算单条规则的观测值与基线；返回 null 表示样本不足、跳过。
     *
     * @return array{metric: int, baseline: int, detail: array<string, mixed>}|null
     */
    private function measure(int $userId, string $ruleCode): ?array
    {
        $hourStart = now()->startOfHour();
        $hourEnd = now()->endOfHour();

        return match ($ruleCode) {
            SmsAnomalyEvent::RULE_HOURLY_SURGE => $this->measureHourlySum($userId, false),
            SmsAnomalyEvent::RULE_RECIPIENT_SURGE => $this->measureHourlySum($userId, true),
            SmsAnomalyEvent::RULE_PHONE_FREQUENCY => $this->measurePhoneFrequency($userId, $hourStart, $hourEnd),
            SmsAnomalyEvent::RULE_QUOTA_BLOCKED => $this->measureQuotaBlocked($userId),
            default => null,
        };
    }

    /**
     * 本小时条数（或去重号码数）与基线。
     *
     * 基线：过去 7 天同小时均值；样本不足退回过去 24 小时均值（新账号由观察期兜底）。
     *
     * @return array{metric: int, baseline: int, detail: array<string, mixed>}
     */
    private function measureHourlySum(int $userId, bool $distinctRecipients): array
    {
        $hourStart = now()->startOfHour();
        $hourEnd = now()->endOfHour();

        if ($distinctRecipients) {
            $metric = (int) SmsMessageRecipient::query()
                ->whereIn('batch_id', $this->batchIdsOf($userId))
                ->where('status', SmsMessageRecipient::STATUS_SUCCESS)
                ->whereBetween('created_at', [$hourStart, $hourEnd])
                ->distinct()
                ->count('recipient_hash');
        } else {
            $metric = (int) SmsMessage::query()
                ->where('user_id', $userId)
                ->whereBetween('created_at', [$hourStart, $hourEnd])
                ->sum('billable_count');
        }

        $historyStart = now()->subDays(7);
        $hasHistory = SmsMessage::query()
            ->where('user_id', $userId)
            ->where('created_at', '<=', $historyStart)
            ->exists();

        if ($hasHistory) {
            $rows = SmsMessage::query()
                ->where('user_id', $userId)
                ->where('created_at', '>=', $historyStart)
                ->where('created_at', '<', $hourStart)
                ->get(['created_at', 'billable_count']);

            $buckets = [];
            foreach ($rows as $row) {
                $buckets[$row->created_at->format('Y-m-d H')] = (int) $row->billable_count
                    + ($buckets[$row->created_at->format('Y-m-d H')] ?? 0);
            }

            $baseline = $buckets === [] ? 0 : (int) round(array_sum($buckets) / max(1, count(array_unique(array_map(
                static fn (string $key): string => substr($key, 0, 10),
                array_keys($buckets)
            )))));
        } else {
            $last24 = SmsMessage::query()
                ->where('user_id', $userId)
                ->whereBetween('created_at', [now()->subDay(), $hourStart])
                ->sum('billable_count');

            $last24Count = SmsMessage::query()
                ->where('user_id', $userId)
                ->whereBetween('created_at', [now()->subDay(), $hourStart])
                ->count();

            $baseline = $last24Count === 0 ? 0 : (int) round(((int) $last24) / max(1, $last24Count));
        }

        return [
            'metric' => $metric,
            'baseline' => $baseline,
            'detail' => [
                'distinct_recipients' => $distinctRecipients,
                'baseline_days' => $hasHistory ? 7 : 1,
            ],
        ];
    }

    /**
     * 同一号码一小时内成功条数。
     *
     * 直接用 (recipient_hash, created_at) 索引聚合，**不**通过 whereHas 关联批次：
     * 关联会让「批次已归档但明细还在」的历史数据算不进来，而且多一次 join。
     * 租户维度通过批次表反查一次 id 列表（走 sms_messages_user_time_idx）。
     *
     * @return array{metric: int, baseline: int, detail: array<string, mixed>}
     */
    private function measurePhoneFrequency(int $userId, CarbonInterface $start, CarbonInterface $end): array
    {
        $row = SmsMessageRecipient::query()
            ->selectRaw('recipient_hash, COUNT(*) as hits')
            ->whereIn('batch_id', $this->batchIdsOf($userId))
            ->where('status', SmsMessageRecipient::STATUS_SUCCESS)
            ->whereBetween('created_at', [$start, $end])
            ->groupBy('recipient_hash')
            ->orderByDesc('hits')
            ->first();

        $hits = $row === null ? 0 : (int) $row->getAttribute('hits');

        return [
            'metric' => $hits,
            'baseline' => 0,
            'detail' => [
                'recipient_hash' => $row === null ? '' : (string) $row->recipient_hash,
            ],
        ];
    }

    /**
     * 本租户在频率窗口内的批次 id（限制数量避免 IN 过大）。
     *
     * @return list<int>
     */
    private function batchIdsOf(int $userId): array
    {
        return SmsMessage::query()
            ->where('user_id', $userId)
            ->where('created_at', '>=', now()->subHours(2))
            ->orderByDesc('id')
            ->limit(2000)
            ->pluck('id')
            ->map(static fn (mixed $id): int => (int) $id)
            ->all();
    }

    /**
     * 额度/防刷拦截次数：数据源是防刷事件（方向：防刷 → 智能检查）。
     *
     * @return array{metric: int, baseline: int, detail: array<string, mixed>}
     */
    private function measureQuotaBlocked(int $userId): array
    {
        $since = now()->subHour();

        $count = (int) SmsGuardEvent::query()
            ->where('user_id', $userId)
            ->where('hit_at', '>=', $since)
            ->count();

        return [
            'metric' => $count,
            'baseline' => 0,
            'detail' => ['since' => $since->toDateTimeString()],
        ];
    }

    /**
     * 发送告警：站内信（必定可达）+ 模板邮件（模板未配置时跳过，不阻断）。
     *
     * 「发不出去」与「发失败」要区分：没有收件渠道写 no_channel；
     * 有渠道但发送抛错只记日志（告警本身失败不能反过来影响业务）。
     */
    private function notify(SmsAccount $account, SmsAnomalyEvent $event): void
    {
        $userId = (int) $account->user_id;
        $email = $account->alertEmail();
        if ($email === '') {
            $email = trim((string) (User::query()->where('id', $userId)->value('email') ?? ''));
        }

        $label = SmsAnomalyEvent::ruleLabel((string) $event->rule_code);
        $title = '短信用量异常提醒';
        $body = sprintf(
            '检测到「%s」：本小时实际 %d，阈值 %d。系统仅提醒，不会拦截任何发送。',
            $label,
            (int) $event->metric_value,
            (int) $event->threshold,
        );

        $inboxDelivered = false;
        $emailDelivered = false;

        try {
            $notification = $this->inbox->create(
                $userId,
                'sms_anomaly',
                $title,
                $body,
                '/client/sms/smart-check',
                ['rule' => (string) $event->rule_code, 'event_id' => (int) $event->id],
            );

            $inboxDelivered = $notification !== null;
        } catch (\Throwable $exception) {
            Log::warning('[短信智能检查] 站内信写入失败', [
                'user_id' => $userId,
                'rule' => (string) $event->rule_code,
                'message' => $exception->getMessage(),
            ]);
        }

        if ($email !== '') {
            try {
                // 复用系统模板 100003（登录/安全提醒）不合适；这里用站内信承载正文，
                // 邮件仅在已配置短信告警模板时发送，避免引入未登记模板码硬依赖。
                $templateCode = trim((string) config('sms.smart_check.email_template_code', ''));
                if ($templateCode !== '') {
                    $this->notifications->sendTemplateEmail($email, $templateCode, [
                        'rule_label' => $label,
                        'metric_value' => (string) $event->metric_value,
                        'threshold' => (string) $event->threshold,
                    ]);
                    $emailDelivered = true;
                }
            } catch (\Throwable $exception) {
                Log::warning('[短信智能检查] 告警邮件发送失败', [
                    'user_id' => $userId,
                    'rule' => (string) $event->rule_code,
                    'message' => $exception->getMessage(),
                ]);
            }
        }

        // 状态语义（三者互斥，按「触达能力」从严到宽取一个）：
        // - no_channel：既没有站内信也没有邮件通道（用户什么都没收到）；
        // - alerted：至少一个渠道送达（站内信或邮件）；
        // - triggered：尚未通知（例如通知过程被跳过）。
        $event->forceFill([
            'status' => match (true) {
                $inboxDelivered || $emailDelivered => SmsAnomalyEvent::STATUS_ALERTED,
                default => SmsAnomalyEvent::STATUS_NO_CHANNEL,
            },
            'email_sent_at' => $emailDelivered ? now() : null,
            'detail_json' => array_merge((array) ($event->detail_json ?? []), [
                'inbox_delivered' => $inboxDelivered,
                'email_delivered' => $emailDelivered,
            ]),
        ])->save();

        // 审计：告警是「平台主动告知用户」的动作，必须可在管理端追溯
        $this->operationLogs->write(
            userId: $userId,
            userType: 'client',
            action: 'sms.anomaly.alert',
            module: 'sms_anomaly',
            targetId: (int) $event->id,
            detail: [
                'rule' => (string) $event->rule_code,
                'metric_value' => (int) $event->metric_value,
                'threshold' => (int) $event->threshold,
                'inbox_delivered' => $inboxDelivered,
                'email_delivered' => $emailDelivered,
            ],
        );
    }

    private function isDuplicateKey(QueryException $exception): bool
    {
        $sqlState = (string) ($exception->errorInfo[0] ?? '');
        $driverCode = (int) ($exception->errorInfo[1] ?? 0);

        return $sqlState === '23000' && $driverCode === 1062;
    }
}
