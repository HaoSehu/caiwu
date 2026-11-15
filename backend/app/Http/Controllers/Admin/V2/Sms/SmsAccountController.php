<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\GrantSmsPackageRequest;
use App\Http\Requests\Admin\V2\Sms\ListSmsAccountsRequest;
use App\Http\Requests\Admin\V2\Sms\UpdateSmsAccountRequest;
use App\Http\Resources\Admin\V2\Sms\AdminSmsAccountResource;
use App\Http\Resources\Client\V2\Sms\SmsResourcePackResource;
use App\Models\ApiKey;
use App\Models\SmsAccount;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsPaygCharge;
use App\Models\SmsResourcePack;
use App\Models\User;
use App\Services\Sms\SmsPackageGrantService;
use App\Services\Sms\SmsPackageService;
use App\Services\System\OperationLogService;
use App\Support\ApiResponseBuilder;
use App\Support\LikeEscape;
use Illuminate\Http\JsonResponse;
use Illuminate\Support\Facades\DB;

/**
 * 管理端租户短信账户（资源包余量 / 按量开关 / 防刷配置 / 接入状态摘要）。
 *
 * 三件事必须守住：
 * 1. 列表用聚合查询取余量与本月用量，不逐行查（N+1 在租户上千时会拖垮页面）；
 * 2. 发放资源包是资产写入，`sms_package.adjust` 专用权限码 + writeStrict 审计；
 * 3. 接入状态只读复用 api_keys，不在这里提供凭证重置（那不是短信模块的职责）。
 */
class SmsAccountController extends Controller
{
    public function __construct(
        private readonly SmsPackageService $packages,
        private readonly SmsPackageGrantService $grants,
        private readonly OperationLogService $operationLogs,
    ) {}

    public function index(ListSmsAccountsRequest $request): JsonResponse
    {
        $filters = $request->filters();
        $perPage = $request->perPage(20);

        $query = SmsAccount::query()->with('user:id,nickname,email')->orderByDesc('id');

        if (isset($filters['payg_enabled'])) {
            $query->where('payg_enabled', (bool) $filters['payg_enabled']);
        }

        if (isset($filters['keyword'])) {
            $keyword = (string) $filters['keyword'];
            $query->whereHas('user', function ($builder) use ($keyword): void {
                $builder->where('nickname', 'like', LikeEscape::contains($keyword))
                    ->orWhere('email', 'like', LikeEscape::contains($keyword))
                    ->orWhere('id', (int) $keyword);
            });
        }

        if (isset($filters['has_package'])) {
            $hasUsablePack = function ($sub): void {
                $sub->select('user_id')
                    ->from('sms_resource_packs')
                    ->where('status', SmsResourcePack::STATUS_ACTIVE)
                    ->where('remaining_count', '>', 0)
                    ->where('expires_at', '>', now());
            };

            if ((bool) $filters['has_package']) {
                $query->whereIn('user_id', $hasUsablePack);
            } else {
                $query->whereNotIn('user_id', $hasUsablePack);
            }
        }

        $paginator = $query->paginate($perPage);
        $metrics = $this->bulkMetrics($paginator->pluck('user_id')->map(static fn ($id): int => (int) $id)->all());

        return $this->success(ApiResponseBuilder::pagination(
            $paginator,
            static fn (SmsAccount $account): array => (new AdminSmsAccountResource($account, $metrics[(int) $account->user_id] ?? []))->resolve(),
        ));
    }

    /**
     * 详情：账户 + 资源包 + 最近扣费 + 防刷/智能检查配置 + 接入摘要。
     */
    public function show(int $user): JsonResponse
    {
        $account = $this->accountOf($user);
        $summary = $this->packages->summaryForUser($user);

        $packs = SmsResourcePack::query()
            ->where('user_id', $user)
            ->orderByRaw('CASE WHEN status = ? THEN 0 ELSE 1 END', [SmsResourcePack::STATUS_ACTIVE])
            ->orderBy('expires_at')
            ->limit(20)
            ->get();

        $charges = SmsPaygCharge::query()
            ->where('user_id', $user)
            ->orderByDesc('id')
            ->limit(20)
            ->get();

        return $this->success([
            'account' => (new AdminSmsAccountResource($account, [
                'available_remaining' => $summary['available_remaining'],
                'expired_remaining' => $summary['expired_remaining'],
                'active_pack_count' => $summary['active_pack_count'],
            ]))->resolve(),
            'packages' => $packs->map(static fn (SmsResourcePack $pack): array => (new SmsResourcePackResource($pack))->resolve())->values()->all(),
            'recent_charges' => $charges->map(static fn (SmsPaygCharge $charge): array => [
                'id' => (int) $charge->id,
                'message_id' => (string) $charge->message_id,
                'quantity' => (int) $charge->quantity,
                'unit_price_cents' => (int) $charge->unit_price_cents,
                'amount_cents' => (int) $charge->amount_cents,
                'status' => (string) $charge->status,
                'created_at' => $charge->created_at?->format('Y-m-d H:i:s'),
            ])->values()->all(),
            'anti_abuse' => [
                'enabled' => (bool) $account->anti_abuse_enabled,
                'interval_seconds' => (int) $account->anti_abuse_interval_seconds,
                'phone_hour_limit' => (int) $account->anti_abuse_phone_hour_limit,
                'phone_day_limit' => (int) $account->anti_abuse_phone_day_limit,
                'account_day_limit' => (int) $account->anti_abuse_account_day_limit,
            ],
            'smart_check' => [
                'enabled' => (bool) $account->smart_check_enabled,
                'observation_until' => $account->observation_until?->format('Y-m-d H:i:s'),
                'notify_email' => $account->alertEmail(),
            ],
            'access' => $this->accessSummary($user),
        ]);
    }

    /**
     * 调整按量开关 / 计费状态 / 单价规则 / 是否允许自选通道。
     */
    public function update(UpdateSmsAccountRequest $request, int $user): JsonResponse
    {
        $account = $this->accountOf($user);
        $payload = $request->payload();

        $updates = array_intersect_key($payload, array_flip([
            'payg_enabled',
            'billing_status',
            'pricing_rule_id',
            'allow_channel_choice',
            'allow_template_submit',
        ]));

        if ($updates !== []) {
            $account->forceFill($updates)->save();

            $this->operationLogs->write(
                userId: (int) $request->user()->id,
                userType: 'admin',
                action: 'sms.account.update',
                module: 'sms_account',
                targetId: (int) $account->user_id,
                detail: ['updates' => $updates],
                ipAddress: (string) $request->ip(),
            );
        }

        return $this->success((new AdminSmsAccountResource($account->fresh() ?? $account))->resolve(), '账户设置已更新');
    }

    /**
     * 发放资源包（补偿/赠予）。资金类写口：审计失败即回滚。
     */
    public function grant(GrantSmsPackageRequest $request, int $user): JsonResponse
    {
        $target = User::query()->find($user);
        if (! $target instanceof User) {
            throw new BusinessException('用户不存在', 40400, 404);
        }

        $payload = $request->payload();

        $pack = DB::transaction(function () use ($request, $target, $payload): SmsResourcePack {
            $pack = $this->grants->grantByAdmin(
                $target,
                $payload['count'],
                $payload['valid_days'],
                (int) $request->user()->id,
                $payload['remark'],
            );

            // writeStrict：审计没落库就整笔回滚——「加包了但查不到是谁加的」不可接受
            $this->operationLogs->writeStrict(
                userId: (int) $request->user()->id,
                userType: 'admin',
                action: 'sms.package.grant',
                module: 'sms_account',
                targetId: (int) $pack->id,
                detail: [
                    'user_id' => (int) $target->id,
                    'count' => (int) $pack->total_count,
                    'valid_days' => $payload['valid_days'],
                    'remark' => $payload['remark'],
                ],
                ipAddress: (string) $request->ip(),
            );

            return $pack;
        });

        return $this->success((new SmsResourcePackResource($pack))->resolve(), '资源包已发放');
    }

    /**
     * 排序化批量取余量/本月用量，避免逐行查询。
     *
     * @param  list<int>  $userIds
     * @return array<int, array<string, mixed>>
     */
    private function bulkMetrics(array $userIds): array
    {
        if ($userIds === []) {
            return [];
        }

        $monthStart = now()->startOfMonth();
        $dayAgo = now()->subDay();

        $packs = SmsResourcePack::query()
            ->whereIn('user_id', $userIds)
            ->where('remaining_count', '>', 0)
            ->get(['user_id', 'status', 'remaining_count', 'expires_at'])
            ->groupBy('user_id');

        $usage = SmsMessage::query()
            ->whereIn('user_id', $userIds)
            ->where('created_at', '>=', $monthStart)
            ->selectRaw('user_id, COALESCE(SUM(billable_count),0) as qty, COALESCE(SUM(balance_cost_cents),0) as amount')
            ->groupBy('user_id')
            ->get()
            ->keyBy('user_id');

        // 24 小时拦截量：按租户聚合，不能取全局值（否则每个租户看到同一个数）
        $blockedByUser = SmsMessageRecipient::query()
            ->join('sms_messages', 'sms_messages.id', '=', 'sms_message_recipients.batch_id')
            ->whereIn('sms_messages.user_id', $userIds)
            ->where('sms_messages.created_at', '>=', $dayAgo)
            ->where('sms_message_recipients.status', SmsMessageRecipient::STATUS_BLOCKED)
            ->selectRaw('sms_messages.user_id as uid, COUNT(*) as cnt')
            ->groupBy('sms_messages.user_id')
            ->pluck('cnt', 'uid');

        $lastSent = SmsMessage::query()
            ->whereIn('user_id', $userIds)
            ->selectRaw('user_id, MAX(created_at) as last_at')
            ->groupBy('user_id')
            ->pluck('last_at', 'user_id');

        $result = [];
        foreach ($userIds as $userId) {
            $available = 0;
            $expired = 0;
            $activeCount = 0;

            foreach ($packs->get($userId, collect()) as $pack) {
                $isActive = $pack->status === SmsResourcePack::STATUS_ACTIVE
                    && $pack->expires_at !== null
                    && $pack->expires_at->greaterThan(now());

                if ($isActive) {
                    $available += (int) $pack->remaining_count;
                    $activeCount++;
                } else {
                    $expired += (int) $pack->remaining_count;
                }
            }

            $row = $usage->get($userId);

            $result[$userId] = [
                'available_remaining' => $available,
                'expired_remaining' => $expired,
                'active_pack_count' => $activeCount,
                'month_count' => (int) ($row->qty ?? 0),
                'month_amount_cents' => (int) ($row->amount ?? 0),
                'blocked_24h' => (int) ($blockedByUser->get($userId) ?? 0),
                'last_sent_at' => $lastSent->get($userId),
            ];
        }

        return $result;
    }

    /**
     * 只读接入摘要：api_id + 密钥状态 + 是否有 sms:send。
     *
     * @return array<string, mixed>
     */
    private function accessSummary(int $userId): array
    {
        $keys = ApiKey::query()
            ->where('user_id', $userId)
            ->orderByDesc('id')
            ->get();

        $list = $keys->map(static function (ApiKey $key): array {
            $scopes = array_values(array_map('strval', (array) ($key->scopes ?? [])));

            return [
                'api_id' => (string) $key->api_id,
                'secret_hint' => (string) $key->secret_hint,
                'status' => $key->disabled_at !== null ? 'disabled' : ($key->isExpired() ? 'expired' : 'active'),
                'scopes' => $scopes,
                'sms_scope_granted' => in_array('sms:send', $scopes, true),
                'last_used_at' => $key->last_used_at?->format('Y-m-d H:i:s'),
            ];
        })->values()->all();

        return [
            'keys' => $list,
            'api_id' => $list[0]['api_id'] ?? '',
            'sms_scope_granted' => (bool) ($list[0]['sms_scope_granted'] ?? false),
        ];
    }

    private function accountOf(int $userId): SmsAccount
    {
        $account = SmsAccount::query()->with('user:id,nickname,email')->where('user_id', $userId)->first();

        if (! $account instanceof SmsAccount) {
            throw new BusinessException('该用户尚未开通短信服务', 40400, 404);
        }

        return $account;
    }
}
