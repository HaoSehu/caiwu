<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\ListSmsTemplatesRequest;
use App\Http\Resources\Admin\V2\Sms\AdminSmsTemplateResource;
use App\Models\SmsTemplate;
use App\Services\Sms\SmsTemplateService;
use App\Services\Sms\SmsTemplateUpstreamService;
use App\Services\System\OperationLogService;
use App\Support\LikeEscape;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 管理端短信模板：租户模板审核 + 平台免审核模板维护。
 *
 * 两类数据同一张表（`is_platform` 区分）：
 * - 租户模板走「平台审核 + 运营商审核」两道关，可强制下线；
 * - 平台模板免审核，创建即 approved，租户端只读可用。
 *
 * 所有写操作都落操作审计：模板正文是可发送内容，改错等于替租户发错短信。
 */
class SmsTemplateController extends Controller
{
    public function __construct(
        private readonly SmsTemplateService $templates,
        private readonly SmsTemplateUpstreamService $upstream,
        private readonly OperationLogService $operationLogs,
    ) {}

    public function index(ListSmsTemplatesRequest $request): JsonResponse
    {
        $filters = $request->filters();
        $scope = (string) ($filters['scope'] ?? 'tenant');

        $query = SmsTemplate::query()
            ->with('user:id,nickname,email')
            ->where('is_platform', $scope === 'platform')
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
                    ->orWhere('content', 'like', LikeEscape::contains($keyword));
            });
        }

        if (isset($filters['start_date'])) {
            $query->where('created_at', '>=', $filters['start_date']);
        }
        if (isset($filters['end_date'])) {
            $query->where('created_at', '<=', $filters['end_date'].' 23:59:59');
        }

        return $this->paginate($query->paginate($request->perPage(20)), AdminSmsTemplateResource::class);
    }

    /**
     * 待审/通过/驳回/下线计数（审核列表顶部分段器用）。
     */
    public function summary(): JsonResponse
    {
        $counts = SmsTemplate::query()
            ->where('is_platform', false)
            ->selectRaw('status, COUNT(*) as cnt')
            ->groupBy('status')
            ->pluck('cnt', 'status');

        return $this->success([
            'pending' => (int) ($counts[SmsTemplate::STATUS_PENDING] ?? 0),
            'approved' => (int) ($counts[SmsTemplate::STATUS_APPROVED] ?? 0),
            'rejected' => (int) ($counts[SmsTemplate::STATUS_REJECTED] ?? 0),
            'offline' => (int) ($counts[SmsTemplate::STATUS_OFFLINE] ?? 0),
        ]);
    }

    public function show(int $id): JsonResponse
    {
        return $this->success((new AdminSmsTemplateResource($this->findOrFail($id)))->resolve());
    }

    public function approve(Request $request, int $id): JsonResponse
    {
        $template = $this->templates->approve($id, (int) $request->user()->id);

        $this->audit($request, 'sms.template.approve', $template, []);

        return $this->success((new AdminSmsTemplateResource($template))->resolve(), '模板已通过审核');
    }

    public function reject(Request $request, int $id): JsonResponse
    {
        $reason = trim((string) $request->input('reason', ''));
        if ($reason === '') {
            throw new BusinessException('请填写驳回原因', 42200, 422);
        }

        $template = $this->templates->reject($id, $reason, (int) $request->user()->id);

        $this->audit($request, 'sms.template.reject', $template, ['reason' => $reason]);

        return $this->success((new AdminSmsTemplateResource($template))->resolve(), '模板已驳回');
    }

    /**
     * 强制下线（违规/运营商封禁）：终态，客户只能新建模板。
     */
    public function offline(Request $request, int $id): JsonResponse
    {
        $reason = trim((string) $request->input('reason', ''));
        if ($reason === '') {
            throw new BusinessException('请填写下线原因', 42200, 422);
        }

        $template = $this->templates->offline($id, $reason, (int) $request->user()->id);

        $this->audit($request, 'sms.template.offline', $template, ['reason' => $reason]);

        return $this->success((new AdminSmsTemplateResource($template))->resolve(), '模板已下线');
    }

    /**
     * 同步单条模板的运营商审核结果。
     */
    public function syncUpstream(Request $request, int $id): JsonResponse
    {
        $template = $this->findOrFail($id);
        $result = $this->upstream->syncTemplate($template);

        $fresh = $template->fresh() ?? $template;

        $this->audit($request, 'sms.template.upstream_sync', $fresh, [
            'configured' => (bool) $result['configured'],
            'updated' => (bool) $result['updated'],
        ]);

        return $this->success(
            array_merge((new AdminSmsTemplateResource($fresh))->resolve(), ['sync' => $result]),
            (string) $result['message']
        );
    }

    /**
     * 批量同步待审模板的运营商状态。
     */
    public function syncAll(Request $request): JsonResponse
    {
        $limit = max(1, min(500, (int) config('sms.signature.sync_limit', 200)));
        $result = $this->upstream->syncAll(null, $limit);

        $this->audit($request, 'sms.template.upstream_sync_all', null, [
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

    /**
     * 新增平台免审核模板。
     */
    public function platformStore(Request $request): JsonResponse
    {
        $template = $this->templates->createPlatform([
            'name' => (string) $request->input('name', ''),
            'scene' => (string) $request->input('scene', ''),
            'content' => (string) $request->input('content', ''),
            'remark' => (string) $request->input('remark', ''),
        ], (int) $request->user()->id);

        $this->audit($request, 'sms.template.platform_create', $template, []);

        return $this->success((new AdminSmsTemplateResource($template))->resolve(), '平台模板已创建');
    }

    public function platformUpdate(Request $request, int $id): JsonResponse
    {
        $payload = array_filter([
            'name' => $request->has('name') ? (string) $request->input('name') : null,
            'scene' => $request->has('scene') ? (string) $request->input('scene') : null,
            'content' => $request->has('content') ? (string) $request->input('content') : null,
            'remark' => $request->has('remark') ? (string) $request->input('remark') : null,
        ], static fn (mixed $value): bool => $value !== null);

        $template = $this->templates->updatePlatform($id, $payload);

        $this->audit($request, 'sms.template.platform_update', $template, []);

        return $this->success((new AdminSmsTemplateResource($template))->resolve(), '平台模板已更新');
    }

    public function platformDestroy(Request $request, int $id): JsonResponse
    {
        $template = $this->templates->findPlatformOrFail($id);
        $this->templates->deletePlatform($id);

        $this->audit($request, 'sms.template.platform_delete', $template, []);

        return $this->success(null, '平台模板已删除');
    }

    private function findOrFail(int $id): SmsTemplate
    {
        $template = SmsTemplate::query()->with('user:id,nickname,email')->find($id);

        if (! $template instanceof SmsTemplate) {
            throw new BusinessException('模板不存在', 40400, 404);
        }

        return $template;
    }

    /**
     * @param  array<string, mixed>  $detail
     */
    private function audit(Request $request, string $action, ?SmsTemplate $template, array $detail): void
    {
        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: $action,
            module: 'sms_template',
            targetId: $template instanceof SmsTemplate ? (int) $template->id : null,
            detail: $template instanceof SmsTemplate
                ? array_merge(['user_id' => (int) $template->user_id], $detail)
                : $detail,
            ipAddress: (string) $request->ip(),
        );
    }
}
