<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2;

use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Models\AdminUser;
use App\Models\ApprovalRequest;
use App\Models\Product;
use App\Models\ProductRelease;
use App\Models\ReleaseEvent;
use App\Models\ReleaseRollout;
use App\Services\ProductCatalog\ProductReleaseService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 发布中心：发布包、审批、灰度、回滚。
 *
 * 权限：读走 release.list，提交/发布/灰度走 release.publish，
 * 审批走 release.approve，回滚走 release.rollback。
 */
class ProductReleaseController extends Controller
{
    public function __construct(private readonly ProductReleaseService $releases) {}

    public function index(Request $request, int $product): JsonResponse
    {
        $items = ProductRelease::query()
            ->where('product_id', $product)
            ->orderByDesc('version')
            ->get()
            ->map(fn (ProductRelease $release): array => $this->releasePayload($release))
            ->values()
            ->all();

        return $this->success(['list' => $items]);
    }

    public function approvals(Request $request): JsonResponse
    {
        $status = trim((string) $request->query('status', ApprovalRequest::STATUS_PENDING));

        $rows = ApprovalRequest::query()
            ->when($status !== '', fn ($query) => $query->where('status', $status))
            ->orderByDesc('id')
            ->limit(200)
            ->get();

        $items = [];

        foreach ($rows as $approval) {
            $items[] = [
                'id' => (int) $approval->id,
                'subject_type' => (string) $approval->subject_type,
                'subject_id' => (int) $approval->subject_id,
                'action' => (string) $approval->action,
                'risk_level' => (string) $approval->risk_level,
                'status' => (string) $approval->status,
                'requested_by' => $approval->requested_by,
                'decided_by' => $approval->decided_by,
                'reason' => (string) $approval->reason,
                'created_at' => $this->dateText($approval->created_at),
                'decided_at' => $this->dateText($approval->decided_at),
            ];
        }

        return $this->success(['list' => $items]);
    }

    public function submit(AdminFormRequest $request, int $release): JsonResponse
    {
        $actor = $this->actor($request);
        $target = ProductRelease::query()->findOrFail($release);

        $approval = $this->releases->submitForReview(
            $target,
            $actor['id'],
            $actor['name'],
            (string) $request->input('reason', '')
        );

        return $this->success([
            'approval_id' => (int) $approval->id,
            'risk_level' => (string) $approval->risk_level,
        ], '已提交审核');
    }

    public function approve(AdminFormRequest $request, int $approval): JsonResponse
    {
        $actor = $this->actor($request);

        $this->releases->approve(
            ApprovalRequest::query()->findOrFail($approval),
            $actor['id'],
            $actor['name'],
            (string) $request->input('reason', '')
        );

        return $this->success(null, '已审批通过');
    }

    public function reject(AdminFormRequest $request, int $approval): JsonResponse
    {
        $actor = $this->actor($request);

        $this->releases->reject(
            ApprovalRequest::query()->findOrFail($approval),
            $actor['id'],
            $actor['name'],
            (string) $request->input('reason', '')
        );

        return $this->success(null, '已驳回');
    }

    public function publish(AdminFormRequest $request, int $release): JsonResponse
    {
        $actor = $this->actor($request);

        $published = $this->releases->publish(
            ProductRelease::query()->findOrFail($release),
            $actor['id'],
            $actor['name'],
            (string) $request->input('reason', '')
        );

        return $this->success($this->releasePayload($published), '已发布');
    }

    public function rollback(AdminFormRequest $request, int $product): JsonResponse
    {
        $actor = $this->actor($request);

        $release = $this->releases->rollback(
            Product::query()->findOrFail($product),
            (int) $request->input('release_id', 0),
            $actor['id'],
            $actor['name'],
            (string) $request->input('reason', '')
        );

        return $this->success($this->releasePayload($release), '已回滚');
    }

    public function rollout(AdminFormRequest $request, int $release): JsonResponse
    {
        $actor = $this->actor($request);

        $rollout = $this->releases->setRollout(
            ProductRelease::query()->findOrFail($release),
            [
                'scope_type' => (string) $request->input('scope_type', 'all'),
                'scope_value' => $request->input('scope_value'),
                'percentage' => (int) $request->input('percentage', 100),
                'starts_at' => $request->input('starts_at'),
                'ends_at' => $request->input('ends_at'),
            ],
            $actor['id'],
            $actor['name']
        );

        return $this->success([
            'id' => (int) $rollout->id,
            'scope_type' => (string) $rollout->scope_type,
            'percentage' => (int) $rollout->percentage,
        ], '灰度已更新');
    }

    public function events(Request $request, int $product): JsonResponse
    {
        $rows = ReleaseEvent::query()
            ->where('product_id', $product)
            ->orderByDesc('id')
            ->limit(500)
            ->get();

        $items = [];

        foreach ($rows as $event) {
            $items[] = [
                'id' => (int) $event->id,
                'release_id' => $event->release_id,
                'event' => (string) $event->event,
                'actor_name' => (string) $event->actor_name,
                'before' => $event->before_json,
                'after' => $event->after_json,
                'checksum' => (string) $event->checksum,
                'reason' => (string) $event->reason,
                'occurred_at' => $this->dateText($event->occurred_at),
            ];
        }

        return $this->success(['list' => $items]);
    }

    /**
     * @return array{id: int, name: string}
     */
    private function actor(AdminFormRequest $request): array
    {
        $user = $request->user();

        return [
            'id' => $user instanceof AdminUser ? (int) $user->id : 0,
            'name' => $user instanceof AdminUser ? (string) $user->display_name : '',
        ];
    }

    private function dateText(mixed $value): ?string
    {
        if ($value instanceof \DateTimeInterface) {
            return $value->format('Y-m-d H:i:s');
        }

        return is_string($value) && $value !== '' ? $value : null;
    }

    /**
     * @return array<string, mixed>
     */
    private function releasePayload(ProductRelease $release): array
    {
        /** @var ReleaseRollout|null $rollout */
        $rollout = $release->rollouts()->where('is_enabled', true)->latest('id')->first();

        return [
            'id' => (int) $release->id,
            'product_id' => (int) $release->product_id,
            'version' => (int) $release->version,
            'status' => (string) $release->status,
            'checksum' => (string) $release->checksum,
            'requested_by' => $release->requested_by,
            'approved_by' => $release->approved_by,
            'published_at' => $this->dateText($release->published_at),
            'reason' => (string) $release->reason,
            'manifest' => $release->manifest_json,
            'rollout' => $rollout === null ? null : [
                'id' => (int) $rollout->id,
                'scope_type' => (string) $rollout->scope_type,
                'scope_value' => $rollout->scope_value,
                'percentage' => (int) $rollout->percentage,
                'starts_at' => $this->dateText($rollout->starts_at),
                'ends_at' => $this->dateText($rollout->ends_at),
            ],
        ];
    }
}
