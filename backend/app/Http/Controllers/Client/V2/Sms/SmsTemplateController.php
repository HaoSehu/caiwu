<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\Sms\ListSmsTemplatesRequest;
use App\Http\Requests\Client\V2\Sms\StoreSmsTemplateRequest;
use App\Http\Requests\Client\V2\Sms\UpdateSmsTemplateRequest;
use App\Http\Resources\Client\V2\Sms\SmsTemplateResource;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Services\Sms\SmsTemplateService;
use App\Services\Sms\SmsTemplateUpstreamService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 用户端短信模板管理。
 *
 * 状态机与「提交开关」都在服务层；这里只做归属收敛、调用与响应。
 * 所有写操作返回最新状态，前端不需要再补一次 GET 刷新徽标。
 */
class SmsTemplateController extends Controller
{
    public function __construct(
        private readonly SmsTemplateService $templates,
        private readonly SmsTemplateUpstreamService $upstream,
    ) {}

    public function index(ListSmsTemplatesRequest $request): JsonResponse
    {
        $user = $this->user($request);
        $paginator = $this->templates->paginateForUser($user, $request->filters(), $request->perPage());

        return $this->paginate($paginator, SmsTemplateResource::class, [
            // 前端据此决定「新增模板」按钮是否可点；后端提交时仍会二次校验
            'submit_enabled' => $this->templates->submitEnabledFor($user),
        ]);
    }

    /**
     * 平台免审核模板：全租户只读可用。
     */
    public function platform(Request $request): JsonResponse
    {
        $list = $this->templates->platformTemplates();

        return $this->success([
            'list' => SmsTemplateResource::collection($list)->resolve(),
            'total' => $list->count(),
        ]);
    }

    public function show(Request $request, int $id): JsonResponse
    {
        $template = $this->templates->findForUserOrFail($this->user($request), $id);

        return $this->success((new SmsTemplateResource($template))->resolve());
    }

    public function store(StoreSmsTemplateRequest $request): JsonResponse
    {
        $user = $this->user($request);
        $payload = $request->payload();

        $template = $this->templates->createForUser($user, $payload);

        // submit_now 只是省一次往返，状态机不变（草稿 → 审核中仍是同一条规则）
        if ($payload['submit_now']) {
            $template = $this->templates->submit($user, (int) $template->id);
        }

        return $this->success(
            (new SmsTemplateResource($template))->resolve(),
            '模板已创建'.($payload['submit_now'] ? '并提交审核' : '')
        );
    }

    public function update(UpdateSmsTemplateRequest $request, int $id): JsonResponse
    {
        $template = $this->templates->updateForUser($this->user($request), $id, $request->payload());

        $message = $template->status === SmsTemplate::STATUS_PENDING
            ? '模板已更新，需重新审核'
            : '模板已更新';

        return $this->success((new SmsTemplateResource($template))->resolve(), $message);
    }

    public function destroy(Request $request, int $id): JsonResponse
    {
        $this->templates->deleteForUser($this->user($request), $id);

        return $this->success(null, '模板已删除');
    }

    public function submit(Request $request, int $id): JsonResponse
    {
        $template = $this->templates->submit($this->user($request), $id);

        $message = match ((string) $template->provider_status) {
            'approved' => '模板已通过运营商审核',
            'pending' => '已提交运营商审核，请等待结果',
            'failed' => '模板已保存，但提交运营商失败，请稍后重新提交',
            default => '已提交审核',
        };

        return $this->success((new SmsTemplateResource($template))->resolve(), $message);
    }

    /**
     * 手动刷新运营商审核状态。
     *
     * 上游未配置时也返回 200 + 提示文案：这不是错误，只是当前只能平台人工审核。
     */
    public function syncUpstream(Request $request, int $id): JsonResponse
    {
        $template = $this->templates->findForUserOrFail($this->user($request), $id);
        $result = $this->upstream->syncTemplate($template);

        $fresh = $template->fresh() ?? $template;

        return $this->success(
            array_merge((new SmsTemplateResource($fresh))->resolve(), ['sync' => $result]),
            (string) $result['message']
        );
    }

    private function user(Request $request): User
    {
        $user = $request->user();

        if (! $user instanceof User) {
            throw new BusinessException('未登录或登录已过期', 40100, 401);
        }

        return $user;
    }
}
