<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\ListSmsMonitorMessagesRequest;
use App\Http\Requests\Admin\V2\Sms\SmsMonitorOverviewRequest;
use App\Http\Resources\Client\V2\Sms\SmsAnomalyEventResource;
use App\Http\Resources\Client\V2\Sms\SmsMessageResource;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsGuardEvent;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Services\Sms\SmsQueryService;
use Carbon\CarbonImmutable;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 管理端全局发送监控（跨租户）。
 *
 * 口径与用户端概览保持一致（成功率分母扣掉拦截数），否则同一批数据
 * 在两侧显示不同的成功率，运营与客户对账时会互相打脸。
 */
class SmsMonitorController extends Controller
{
    public function __construct(
        private readonly SmsQueryService $query,
    ) {}

    /**
     * 总览：跨租户发送量、成功率、失败率、拦截率、活跃租户数、异常事件数。
     */
    public function overview(SmsMonitorOverviewRequest $request): JsonResponse
    {
        $filters = $request->filters();
        $start = isset($filters['start_date'])
            ? CarbonImmutable::parse((string) $filters['start_date'])->startOfDay()
            : now()->subDays(29)->startOfDay();
        $end = isset($filters['end_date'])
            ? CarbonImmutable::parse((string) $filters['end_date'])->endOfDay()
            : now()->endOfDay();

        $row = SmsMessage::query()
            ->whereBetween('created_at', [$start, $end])
            ->selectRaw('COALESCE(SUM(total_count),0) as total, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked, COALESCE(SUM(consumed_count),0) as consumed, COALESCE(SUM(billable_count),0) as billable')
            ->first();

        $total = (int) ($row->total ?? 0);
        $success = (int) ($row->success ?? 0);
        $failed = (int) ($row->failed ?? 0);
        $blocked = (int) ($row->blocked ?? 0);
        $nonBlocked = max(0, $total - $blocked);

        return $this->success([
            'totals' => [
                'sent' => $total,
                'success' => $success,
                'failed' => $failed,
                'blocked' => $blocked,
                'consumed' => (int) ($row->consumed ?? 0),
                'billable' => (int) ($row->billable ?? 0),
            ],
            'rates' => [
                'success_rate' => $nonBlocked > 0 ? round($success / $nonBlocked, 4) : 0.0,
                'failure_rate' => $nonBlocked > 0 ? round($failed / $nonBlocked, 4) : 0.0,
                'block_rate' => $total > 0 ? round($blocked / $total, 4) : 0.0,
            ],
            'active_tenants' => (int) SmsMessage::query()
                ->whereBetween('created_at', [$start, $end])
                ->distinct()
                ->count('user_id'),
            'anomaly_events' => (int) SmsAnomalyEvent::query()
                ->whereBetween('created_at', [$start, $end])
                ->count(),
            'guard_events' => (int) SmsGuardEvent::query()
                ->whereBetween('hit_at', [$start, $end])
                ->count(),
        ]);
    }

    /**
     * 全局趋势（按天或小时）。
     */
    public function trends(SmsMonitorOverviewRequest $request): JsonResponse
    {
        $filters = $request->filters();
        $granularity = (string) ($filters['granularity'] ?? 'day');
        $expression = $granularity === 'hour'
            ? "DATE_FORMAT(created_at, '%Y-%m-%d %H:00')"
            : 'DATE(created_at)';

        $start = isset($filters['start_date'])
            ? CarbonImmutable::parse((string) $filters['start_date'])->startOfDay()
            : now()->subDays(29)->startOfDay();
        $end = isset($filters['end_date'])
            ? CarbonImmutable::parse((string) $filters['end_date'])->endOfDay()
            : now()->endOfDay();

        $rows = SmsMessage::query()
            ->whereBetween('created_at', [$start, $end])
            ->selectRaw($expression.' as bucket, COALESCE(SUM(total_count),0) as sent, COALESCE(SUM(success_count),0) as success, COALESCE(SUM(failed_count),0) as failed, COALESCE(SUM(blocked_count),0) as blocked')
            ->groupBy('bucket')
            ->orderBy('bucket')
            ->get();

        return $this->success([
            'granularity' => $granularity,
            'list' => $rows->map(static function ($row): array {
                $sent = (int) $row->getAttribute('sent');
                $blocked = (int) $row->getAttribute('blocked');
                $nonBlocked = max(0, $sent - $blocked);

                return [
                    'bucket' => (string) $row->getAttribute('bucket'),
                    'sent' => $sent,
                    'success' => (int) $row->getAttribute('success'),
                    'failed' => (int) $row->getAttribute('failed'),
                    'blocked' => $blocked,
                    'success_rate' => $nonBlocked > 0 ? round((int) $row->getAttribute('success') / $nonBlocked, 4) : 0.0,
                    'block_rate' => $sent > 0 ? round($blocked / $sent, 4) : 0.0,
                ];
            })->values()->all(),
        ]);
    }

    /**
     * 跨租户流水检索。
     */
    public function messages(ListSmsMonitorMessagesRequest $request): JsonResponse
    {
        $filters = $request->filters();
        $query = SmsMessage::query()->orderByDesc('id');

        foreach (['user_id', 'status', 'message_id', 'signature_id'] as $key) {
            if (isset($filters[$key])) {
                $query->where($key, $filters[$key]);
            }
        }

        if (isset($filters['start_date'])) {
            $query->where('created_at', '>=', $filters['start_date']);
        }
        if (isset($filters['end_date'])) {
            $query->where('created_at', '<=', $filters['end_date'].' 23:59:59');
        }

        return $this->paginate($query->paginate($request->perPage(20)), SmsMessageResource::class);
    }

    /**
     * 跨租户单批详情（含上游错误与逐号统计）。
     */
    public function messageDetail(string $messageId): JsonResponse
    {
        $batch = SmsMessage::query()->where('message_id', trim($messageId))->first();

        if (! $batch instanceof SmsMessage) {
            throw new BusinessException('发送记录不存在', 40400, 404);
        }

        $stats = SmsMessageRecipient::query()
            ->where('batch_id', (int) $batch->id)
            ->selectRaw('status, COUNT(*) as cnt')
            ->groupBy('status')
            ->pluck('cnt', 'status');

        return $this->success([
            'message' => (new SmsMessageResource($batch))->resolve(),
            'user_id' => (int) $batch->user_id,
            'provider' => [
                'code' => (string) $batch->error_code,
                'message' => (string) $batch->error_message,
                'provider_message_id' => (string) $batch->provider_message_id,
            ],
            'billing' => [
                'consumed' => (int) $batch->consumed_count,
                'billable_count' => (int) $batch->billable_count,
                'package_consumed' => (int) $batch->package_consumed,
                'unit_price_cents' => (int) $batch->unit_price_cents,
                'balance_cost_cents' => (int) $batch->balance_cost_cents,
                'settlement_status' => (string) $batch->settlement_status,
            ],
            'items_summary' => [
                'success' => (int) ($stats[SmsMessageRecipient::STATUS_SUCCESS] ?? 0),
                'failed' => (int) ($stats[SmsMessageRecipient::STATUS_FAILED] ?? 0),
                'blocked' => (int) ($stats[SmsMessageRecipient::STATUS_BLOCKED] ?? 0),
            ],
            'reasons' => $this->query->reasonBreakdown($batch),
        ]);
    }

    /**
     * 跨租户异常事件（智能检查触发记录，只读，不提供人工阻断）。
     */
    public function anomalies(Request $request): JsonResponse
    {
        $query = SmsAnomalyEvent::query()->orderByDesc('id');

        if ($request->filled('user_id')) {
            $query->where('user_id', (int) $request->input('user_id'));
        }
        if ($request->filled('rule_code')) {
            $query->where('rule_code', (string) $request->input('rule_code'));
        }
        if ($request->filled('status')) {
            $query->where('status', (string) $request->input('status'));
        }

        return $this->paginate(
            $query->paginate(20),
            SmsAnomalyEventResource::class,
        );
    }
}
