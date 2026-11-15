<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\ApproveSmsSignatureRequest;
use App\Http\Requests\Admin\V2\Sms\ListSmsSignaturesRequest;
use App\Http\Requests\Admin\V2\Sms\RejectSmsSignatureRequest;
use App\Http\Resources\Admin\V2\Sms\AdminSmsSignatureResource;
use App\Models\SmsSignature;
use App\Services\Sms\SmsSignatureService;
use App\Services\Sms\SmsSignatureUpstreamService;
use App\Services\System\OperationLogService;
use App\Support\LikeEscape;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 管理端签名审核（跨租户）。
 *
 * 审核结论会**直接决定客户能不能发送**，所以三个动作各自独立成端点
 * （approvals / rejections / offlinings），而不是一个 PATCH status：
 * 每种结论需要的字段与审计语义不同，合并后必然有一半字段是空的。
 *
 * 通过时必须回填上游签名 ID（见 ApproveSmsSignatureRequest 的说明）。
 */
class SmsSignatureController extends Controller
{
    public function __construct(
        private readonly SmsSignatureService $signatures,
        private readonly SmsSignatureUpstreamService $upstream,
        private readonly OperationLogService $operationLogs,
    ) {}

    public function index(ListSmsSignaturesRequest $request): JsonResponse
    {
        $filters = $request->filters();
        $query = SmsSignature::query()
            ->with('user:id,nickname,email')
            ->orderByRaw("CASE WHEN status = 'pending' THEN 0 ELSE 1 END")
            ->orderByDesc('id');

        foreach (['status', 'user_id'] as $key) {
            if (isset($filters[$key])) {
                $query->where($key, $filters[$key]);
            }
        }

        if (isset($filters['keyword'])) {
            $keyword = (string) $filters['keyword'];
            $query->where(function ($builder) use ($keyword): void {
                $builder->where('name', 'like', LikeEscape::contains($keyword))
                    ->orWhere('normalized_name', 'like', LikeEscape::contains($keyword));
            });
        }

        if (isset($filters['start_date'])) {
            $query->where('created_at', '>=', $filters['start_date']);
        }
        if (isset($filters['end_date'])) {
            $query->where('created_at', '<=', $filters['end_date'].' 23:59:59');
        }

        return $this->paginate($query->paginate($request->perPage(20)), AdminSmsSignatureResource::class);
    }

    /**
     * 待审/通过/驳回/下线计数（审核列表顶部分段器用）。
     */
    public function summary(): JsonResponse
    {
        $counts = SmsSignature::query()
            ->selectRaw('status, COUNT(*) as cnt')
            ->groupBy('status')
            ->pluck('cnt', 'status');

        return $this->success([
            'pending' => (int) ($counts[SmsSignature::STATUS_PENDING] ?? 0),
            'approved' => (int) ($counts[SmsSignature::STATUS_APPROVED] ?? 0),
            'rejected' => (int) ($counts[SmsSignature::STATUS_REJECTED] ?? 0),
            'offline' => (int) ($counts[SmsSignature::STATUS_OFFLINE] ?? 0),
        ]);
    }

    public function show(int $id): JsonResponse
    {
        return $this->success((new AdminSmsSignatureResource($this->findOrFail($id)))->resolve());
    }

    /**
     * 同步单条签名的上游审核结果。
     */
    public function syncUpstream(Request $request, int $id): JsonResponse
    {
        $signature = $this->findOrFail($id);
        $result = $this->upstream->syncSignature($signature);

        $fresh = $signature->fresh() ?? $signature;

        $this->audit($request, 'sms.signature.upstream_sync', $fresh, [
            'configured' => (bool) $result['configured'],
            'updated' => (bool) $result['updated'],
            'provider_status' => (string) $fresh->provider_status,
        ]);

        return $this->success((new AdminSmsSignatureResource($fresh))->resolve(), (string) $result['message']);
    }

    /**
     * 批量同步待审签名的上游状态（列表页「同步上游」按钮）。
     *
     * 一次拉取上游全量列表再逐条匹配，不打 N 次上游；单次上限取配置，
     * 避免一次点古把大租户的待审全扫一遍。
     */
    public function syncAll(Request $request): JsonResponse
    {
        $limit = max(1, min(500, (int) config('sms.signature.sync_limit', 200)));
        $result = $this->upstream->syncPending(null, $limit);

        $this->audit($request, 'sms.signature.upstream_sync_all', null, [
            'configured' => (bool) $result['configured'],
            'checked' => (int) $result['checked'],
            'updated' => (int) $result['updated'],
        ]);

        return $this->success([
            'configured' => (bool) $result['configured'],
            'checked' => (int) $result['checked'],
            'updated' => (int) $result['updated'],
        ], (string) $result['message']);
    }

    public function approve(ApproveSmsSignatureRequest $request, int $id): JsonResponse
    {
        $payload = $request->payload();
        $signature = $this->signatures->approve(
            $id,
            $payload['provider_sign_id'],
            $payload['provider_sign_name'],
            (int) $request->user()->id,
        );

        $this->audit($request, 'sms.signature.approve', $signature, [
            'provider_sign_id' => $payload['provider_sign_id'],
        ]);

        return $this->success((new AdminSmsSignatureResource($signature))->resolve(), '签名已通过审核');
    }

    public function reject(RejectSmsSignatureRequest $request, int $id): JsonResponse
    {
        $reason = $request->reason();
        $signature = $this->signatures->reject($id, $reason, (int) $request->user()->id);

        $this->audit($request, 'sms.signature.reject', $signature, ['reason' => $reason]);

        return $this->success((new AdminSmsSignatureResource($signature))->resolve(), '签名已驳回');
    }

    /**
     * 强制下线（违规/上游封禁）：终态，客户只能新建签名。
     */
    public function offline(Request $request, int $id): JsonResponse
    {
        $reason = trim((string) $request->input('reason', ''));
        if ($reason === '') {
            throw new BusinessException('请填写下线原因', 42200, 422);
        }

        $signature = $this->signatures->offline($id, $reason, (int) $request->user()->id);

        $this->audit($request, 'sms.signature.offline', $signature, ['reason' => $reason]);

        return $this->success((new AdminSmsSignatureResource($signature))->resolve(), '签名已强制下线');
    }

    private function findOrFail(int $id): SmsSignature
    {
        $signature = SmsSignature::query()->with('user:id,nickname,email')->find($id);

        if (! $signature instanceof SmsSignature) {
            throw new BusinessException('签名不存在', 40400, 404);
        }

        return $signature;
    }

    /**
     * @param  array<string, mixed>  $detail
     */
    private function audit(Request $request, string $action, ?SmsSignature $signature, array $detail): void
    {
        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: $action,
            module: 'sms_signature',
            targetId: $signature instanceof SmsSignature ? (int) $signature->id : null,
            detail: $signature instanceof SmsSignature
                ? array_merge(['user_id' => (int) $signature->user_id], $detail)
                : $detail,
            ipAddress: (string) $request->ip(),
        );
    }
}
