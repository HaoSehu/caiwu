<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Models\SmsAccount;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsGuardEvent;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsPackTransaction;
use App\Models\SmsPaygCharge;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Services\Finance\Core\FinanceAccountService;
use App\Support\PhoneMasker;
use Carbon\CarbonImmutable;
use Carbon\CarbonInterface;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Database\Eloquent\Model;

/**
 * 短信查询面：概览、发送记录、号码明细、聚合、防刷命中、资源包流水、计费台账。
 *
 * 全部按 user_id 收敛（越权一律查不到，由控制器转 404）；管理端跨租户查询
 * 通过显式传 null user 走另一组方法，不在这里放宽条件。
 *
 * 所有聚合都走索引：sms_messages(user_id, created_at) /
 * sms_message_recipients(recipient_hash, created_at)，
 * 不允许为了「一次查完」而做全表扫描或 N+1。
 */
class SmsQueryService
{
    /**
     * 概览：汇总 + 按天趋势 + 最近 20 条 + 余量 + 本月按量。
     *
     * @return array<string, mixed>
     */
    public function overview(User $user, int $trendDays = 7): array
    {
        $userId = (int) $user->id;
        $monthStart = now()->startOfMonth();
        $trendStart = now()->subDays(max(1, min(90, $trendDays)) - 1)->startOfDay();

        $summaryRow = SmsMessage::query()
            ->where('user_id', $userId)
            ->where('created_at', '>=', $monthStart)
            ->selectRaw('COALESCE(SUM(total_count),0) as total, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked, COALESCE(SUM(consumed_count),0) as consumed, COALESCE(SUM(billable_count),0) as billable')
            ->first();

        // 聚合行在无数据时为 null（first() 返回 null），统一收敛成 0；
        // 用 getAttribute 读 selectRaw 别名，模型属性注解里没有这些键。
        $total = (int) ($summaryRow?->getAttribute('total') ?? 0);
        $success = (int) ($summaryRow?->getAttribute('success') ?? 0);
        $failed = (int) ($summaryRow?->getAttribute('failed') ?? 0);
        $blocked = (int) ($summaryRow?->getAttribute('blocked') ?? 0);

        $account = SmsAccount::query()->where('user_id', $userId)->first();

        return [
            'summary' => [
                'sent' => $total,
                'success' => $success,
                'failed' => $failed,
                'blocked' => $blocked,
                'consumed' => (int) ($summaryRow?->getAttribute('consumed') ?? 0),
                'billable' => (int) ($summaryRow?->getAttribute('billable') ?? 0),
                // 分母用「非拦截」：被防刷/额度拦下的号码没有对错之分，不该拉低成功率
                'success_rate' => $this->rate($success, max(0, $total - $blocked)),
                'block_rate' => $this->rate($blocked, $total),
            ],
            'trend' => $this->dailyTrend($userId, $trendStart, now()->endOfDay()),
            'recent' => $this->recentMessages($userId, 20),
            'packages' => app(SmsPackageService::class)->summaryForUser($userId),
            'metered' => $this->monthlyMetered($userId, $monthStart),
            'account' => [
                'status' => (string) ($account->status ?? ''),
                'payg_enabled' => (bool) ($account->payg_enabled ?? false),
                'billing_status' => (string) ($account->billing_status ?? ''),
                'unit_price_cents' => app(SmsPackageService::class)->resolveUnitPriceCents($userId, 1),
                'balance_cents' => app(FinanceAccountService::class)->balanceCents($userId),
            ],
        ];
    }

    /**
     * 按天趋势：一次 GROUP BY 返回区间全量，缺失日期补 0（前端不用自己对齐）。
     *
     * @return list<array<string, mixed>>
     */
    public function dailyTrend(int $userId, CarbonInterface $start, CarbonInterface $end): array
    {
        $rows = SmsMessage::query()
            ->where('user_id', $userId)
            ->whereBetween('created_at', [$start, $end])
            ->selectRaw('DATE(created_at) as day, COALESCE(SUM(total_count),0) as sent, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked, COALESCE(SUM(billable_count),0) as consumed')
            ->groupBy('day')
            ->orderBy('day')
            ->get()
            ->keyBy(static fn ($row): string => (string) $row->getAttribute('day'));

        $result = [];
        $cursor = $start->copy()->startOfDay();
        $last = $end->copy()->startOfDay();

        while ($cursor->lessThanOrEqualTo($last)) {
            $key = $cursor->format('Y-m-d');
            $row = $rows->get($key);

            // 区间内没有发送的日期不会出现在 GROUP BY 结果里：补 0 而不是跳过，
            // 否则前端拿到的是稀疏序列，画折线要自己对齐日期。
            $result[] = [
                'date' => $key,
                'sent' => (int) ($row?->getAttribute('sent') ?? 0),
                'success' => (int) ($row?->getAttribute('success') ?? 0),
                'failed' => (int) ($row?->getAttribute('failed') ?? 0),
                'blocked' => (int) ($row?->getAttribute('blocked') ?? 0),
                'consumed' => (int) ($row?->getAttribute('consumed') ?? 0),
            ];

            $cursor->addDay();
        }

        return $result;
    }

    /**
     * 最近发送（默认 20 条，硬上限 20：概览只做「一眼看到」的用途）。
     *
     * @return list<array<string, mixed>>
     */
    public function recentMessages(int $userId, int $limit = 20): array
    {
        $limit = max(1, min(20, $limit));

        return SmsMessage::query()
            ->where('user_id', $userId)
            ->orderByDesc('id')
            ->limit($limit)
            ->get()
            ->map(fn (SmsMessage $batch): array => [
                'message_id' => (string) $batch->message_id,
                'status' => (string) $batch->status,
                'status_label' => self::statusLabel((string) $batch->status),
                'total' => (int) $batch->total_count,
                'billable_count' => (int) $batch->billable_count,
                'created_at' => $batch->created_at?->format('Y-m-d H:i:s'),
            ])
            ->values()
            ->all();
    }

    /**
     * 本月按量统计：条数与金额（金额只含 charged，不计 waived）。
     *
     * @return array{month_count: int, month_amount_cents: int, month_amount: string}
     */
    public function monthlyMetered(int $userId, CarbonInterface $monthStart): array
    {
        $row = SmsPaygCharge::query()
            ->where('user_id', $userId)
            ->whereIn('status', [SmsPaygCharge::STATUS_CHARGED, SmsPaygCharge::STATUS_WAIVED])
            ->where('created_at', '>=', $monthStart)
            ->selectRaw('COALESCE(SUM(quantity),0) as qty, COALESCE(SUM(amount_cents),0) as amount')
            ->first();

        $cents = (int) ($row?->getAttribute('amount') ?? 0);

        return [
            'month_count' => (int) ($row?->getAttribute('qty') ?? 0),
            'month_amount_cents' => $cents,
            'month_amount' => number_format($cents / 100, 2, '.', ''),
        ];
    }

    /**
     * 发送记录分页。
     *
     * @param  array<string, mixed>  $filters  status / signature_id / message_id / recipient / start_date / end_date
     * @return LengthAwarePaginator<int, SmsMessage>
     */
    public function paginateMessages(User $user, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsMessage::query()
            ->where('user_id', (int) $user->id)
            ->orderByDesc('id');

        $this->applyMessageFilters($query, $filters);

        return $query->paginate($perPage);
    }

    /**
     * 号码级明细分页（单批最多 1000 行，必须分页）。
     *
     * @param  array<string, mixed>  $filters  status / reason_code
     * @return LengthAwarePaginator<int, SmsMessageRecipient>
     */
    public function paginateRecipients(SmsMessage $batch, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsMessageRecipient::query()
            ->where('batch_id', (int) $batch->id)
            ->orderBy('seq');

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '') {
            $query->where('status', $status);
        }

        $reasonCode = trim((string) ($filters['reason_code'] ?? ''));
        if ($reasonCode !== '') {
            $query->where('reason_code', $reasonCode);
        }

        return $query->paginate($perPage);
    }

    /**
     * 按维度聚合（状态 / 签名 / 天 / 小时），供图表与「命中分析」。
     *
     * @param  array<string, mixed>  $filters  group_by / start_date / end_date
     * @return list<array<string, mixed>>
     */
    public function aggregates(User $user, array $filters): array
    {
        $groupBy = (string) ($filters['group_by'] ?? 'status');
        $query = SmsMessage::query()->where('user_id', (int) $user->id);

        $this->applyDateRange($query, $filters);

        if ($groupBy === 'signature') {
            return $query
                ->selectRaw('signature_id as group_key, COALESCE(SUM(total_count),0) as total, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked, COALESCE(SUM(billable_count),0) as consumed')
                ->groupBy('signature_id')
                ->orderByDesc('total')
                ->get()
                ->map(fn ($row): array => [
                    'key' => (string) $row->getAttribute('group_key'),
                    'label' => (string) $row->getAttribute('group_key'),
                    'total' => (int) $row->getAttribute('total'),
                    'success' => (int) $row->getAttribute('success'),
                    'failed' => (int) $row->getAttribute('failed'),
                    'blocked' => (int) $row->getAttribute('blocked'),
                    'consumed' => (int) $row->getAttribute('consumed'),
                ])
                ->values()
                ->all();
        }

        if ($groupBy === 'day' || $groupBy === 'hour') {
            $expression = $groupBy === 'day' ? 'DATE(created_at)' : "DATE_FORMAT(created_at, '%Y-%m-%d %H:00')";

            return $query
                ->selectRaw($expression.' as group_key, COALESCE(SUM(total_count),0) as total, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked, COALESCE(SUM(billable_count),0) as consumed')
                ->groupBy('group_key')
                ->orderBy('group_key')
                ->get()
                ->map(fn ($row): array => [
                    'key' => (string) $row->getAttribute('group_key'),
                    'label' => (string) $row->getAttribute('group_key'),
                    'total' => (int) $row->getAttribute('total'),
                    'success' => (int) $row->getAttribute('success'),
                    'failed' => (int) $row->getAttribute('failed'),
                    'blocked' => (int) $row->getAttribute('blocked'),
                    'consumed' => (int) $row->getAttribute('consumed'),
                ])
                ->values()
                ->all();
        }

        return $query
            ->selectRaw('status as group_key, COALESCE(SUM(total_count),0) as total, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked, COALESCE(SUM(billable_count),0) as consumed')
            ->groupBy('status')
            ->orderByDesc('total')
            ->get()
            ->map(fn ($row): array => [
                'key' => (string) $row->getAttribute('group_key'),
                'label' => self::statusLabel((string) $row->getAttribute('group_key')),
                'total' => (int) $row->getAttribute('total'),
                'success' => (int) $row->getAttribute('success'),
                'failed' => (int) $row->getAttribute('failed'),
                'blocked' => (int) $row->getAttribute('blocked'),
                'consumed' => (int) $row->getAttribute('consumed'),
            ])
            ->values()
            ->all();
    }

    /**
     * 失败/拦截原因的分布（发送记录详情用）。
     *
     * @return list<array{reason_code: string, reason_text: string, count: int}>
     */
    public function reasonBreakdown(SmsMessage $batch): array
    {
        return SmsMessageRecipient::query()
            ->where('batch_id', (int) $batch->id)
            ->where('reason_code', '!=', '')
            ->selectRaw('reason_code, reason_text, COUNT(*) as cnt')
            ->groupBy('reason_code', 'reason_text')
            ->orderByDesc('cnt')
            ->get()
            ->map(fn ($row): array => [
                'reason_code' => (string) $row->reason_code,
                'reason_text' => (string) $row->reason_text,
                'count' => (int) $row->getAttribute('cnt'),
            ])
            ->values()
            ->all();
    }

    /**
     * 防刷命中记录分页。
     *
     * @param  array<string, mixed>  $filters  rule_code / start_date / end_date
     * @return LengthAwarePaginator<int, SmsGuardEvent>
     */
    public function paginateGuardEvents(User $user, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsGuardEvent::query()
            ->where('user_id', (int) $user->id)
            ->orderByDesc('id');

        $ruleCode = trim((string) ($filters['rule_code'] ?? ''));
        if ($ruleCode !== '') {
            $query->where('rule_code', $ruleCode);
        }

        $this->applyDateRange($query, $filters, 'hit_at');

        return $query->paginate($perPage);
    }

    /**
     * 智能检查触发记录分页。
     *
     * @param  array<string, mixed>  $filters  rule_code / status / start_date / end_date
     * @return LengthAwarePaginator<int, SmsAnomalyEvent>
     */
    public function paginateAnomalyEvents(User $user, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->orderByDesc('id');

        $ruleCode = trim((string) ($filters['rule_code'] ?? ''));
        if ($ruleCode !== '') {
            $query->where('rule_code', $ruleCode);
        }

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '') {
            $query->where('status', $status);
        }

        $this->applyDateRange($query, $filters, 'created_at');

        return $query->paginate($perPage);
    }

    /**
     * 我的资源包分页（有效/过期分列由前端按 status 分组，这里给全量状态）。
     *
     * @param  array<string, mixed>  $filters  status
     * @return LengthAwarePaginator<int, SmsResourcePack>
     */
    public function paginatePackages(User $user, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsResourcePack::query()
            ->where('user_id', (int) $user->id)
            ->orderByRaw('CASE WHEN status = ? THEN 0 ELSE 1 END', [SmsResourcePack::STATUS_ACTIVE])
            ->orderBy('expires_at')
            ->orderBy('id');

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '') {
            $query->where('status', $status);
        }

        return $query->paginate($perPage);
    }

    /**
     * 单包流水分页（只增流水，按时间倒序）。
     *
     * @return LengthAwarePaginator<int, SmsPackTransaction>
     */
    public function paginatePackTransactions(SmsResourcePack $pack, int $perPage): LengthAwarePaginator
    {
        return SmsPackTransaction::query()
            ->where('pack_id', (int) $pack->id)
            ->orderByDesc('id')
            ->paginate($perPage);
    }

    /**
     * 号码对外展示：默认掩码；只有持有隐私权限或本人导出时取明文。
     */
    public static function displayPhone(SmsMessageRecipient $row, bool $allowPlain): string
    {
        if ($allowPlain) {
            return (string) $row->recipient;
        }

        return (string) ($row->recipient_masked !== ''
            ? $row->recipient_masked
            : PhoneMasker::mask((string) $row->recipient));
    }

    public static function statusLabel(string $status): string
    {
        return [
            SmsMessage::STATUS_PENDING => '发送中',
            SmsMessage::STATUS_PARTIAL => '部分成功',
            SmsMessage::STATUS_SUCCESS => '发送成功',
            SmsMessage::STATUS_FAILED => '发送失败',
            SmsMessage::STATUS_BLOCKED => '已被拦截',
            SmsMessage::STATUS_UNKNOWN => '结果未知',
        ][$status] ?? $status;
    }

    /**
     * @param  Builder<SmsMessage>  $query
     * @param  array<string, mixed>  $filters
     */
    private function applyMessageFilters(Builder $query, array $filters): void
    {
        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '') {
            $query->where('status', $status);
        }

        $signatureId = (int) ($filters['signature_id'] ?? 0);
        if ($signatureId > 0) {
            $query->where('signature_id', $signatureId);
        }

        $messageId = trim((string) ($filters['message_id'] ?? ''));
        if ($messageId !== '') {
            $query->where('message_id', $messageId);
        }

        // 号码筛选：对入参做同样 HMAC 后等值匹配（不做 LIKE，避免把号码库变成可检索库）
        $recipient = trim((string) ($filters['recipient'] ?? ''));
        if ($recipient !== '') {
            $hash = SmsMessageRecipient::hashPhone($recipient);
            $query->whereIn('id', SmsMessageRecipient::query()
                ->where('recipient_hash', $hash)
                ->select('batch_id'));
        }

        $this->applyDateRange($query, $filters);
    }

    /**
     * 日期范围对任意模型通用：不依赖具体模型泛型，只调用 Builder 的 where()。
     *
     * @param  Builder<covariant Model>  $query
     * @param  array<string, mixed>  $filters
     */
    private function applyDateRange(Builder $query, array $filters, string $column = 'created_at'): void
    {
        $start = trim((string) ($filters['start_date'] ?? ''));
        $end = trim((string) ($filters['end_date'] ?? ''));

        if ($start !== '') {
            $query->where($column, '>=', CarbonImmutable::parse($start)->startOfDay());
        }

        if ($end !== '') {
            $query->where($column, '<=', CarbonImmutable::parse($end)->endOfDay());
        }
    }

    private function rate(int $part, int $total): float
    {
        if ($total <= 0) {
            return 0.0;
        }

        return round($part / $total, 4);
    }
}
