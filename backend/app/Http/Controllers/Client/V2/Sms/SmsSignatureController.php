<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\Sms\ListSmsSignaturesRequest;
use App\Http\Requests\Client\V2\Sms\StoreSmsSignatureRequest;
use App\Http\Requests\Client\V2\Sms\UpdateSmsSignatureRequest;
use App\Http\Resources\Client\V2\Sms\SmsSignatureResource;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Sms\SmsSignatureService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 用户端短信签名管理（模块 3）。
 *
 * 状态机与「approved 但缺上游签名 ID 不可发送」的约束都在服务层；
 * 这里只做归属收敛、调用与响应。所有写操作返回最新状态，
 * 前端不需要再补一次 GET 去刷新状态徽标。
 */
class SmsSignatureController extends Controller
{
    public function __construct(
        private readonly SmsSignatureService $signatures,
    ) {}

    public function index(ListSmsSignaturesRequest $request): JsonResponse
    {
        return $this->paginate(
            $this->signatures->paginateForUser($this->user($request), $request->filters(), $request->perPage()),
            SmsSignatureResource::class,
        );
    }

    public function store(StoreSmsSignatureRequest $request): JsonResponse
    {
        $user = $this->user($request);
        $payload = $request->payload();

        $signature = $this->signatures->createForUser($user, $payload['name'], $payload['remark']);

        // submit_now 只是省一次往返，不改变状态机（草稿 → 审核中仍是同一条规则）
        if ($payload['submit_now']) {
            $signature = $this->signatures->submit($user, (int) $signature->id);
        }

        return $this->success(
            (new SmsSignatureResource($signature))->resolve(),
            '签名已创建'.($payload['submit_now'] ? '并提交审核' : ''),
        );
    }

    public function show(Request $request, int $id): JsonResponse
    {
        $signature = $this->signatures->findForUserOrFail($this->user($request), $id);

        return $this->success((new SmsSignatureResource($signature))->resolve());
    }

    public function update(UpdateSmsSignatureRequest $request, int $id): JsonResponse
    {
        $signature = $this->signatures->updateForUser($this->user($request), $id, $request->payload());

        $message = $signature->status === SmsSignature::STATUS_PENDING
            ? '签名已更新，需重新审核'
            : '签名已更新';

        return $this->success((new SmsSignatureResource($signature))->resolve(), $message);
    }

    public function destroy(Request $request, int $id): JsonResponse
    {
        $this->signatures->deleteForUser($this->user($request), $id);

        return $this->success(null, '签名已删除');
    }

    public function submit(Request $request, int $id): JsonResponse
    {
        $signature = $this->signatures->submit($this->user($request), $id);

        return $this->success((new SmsSignatureResource($signature))->resolve(), '已提交审核');
    }

    /**
     * 租户主动下线：立即从可用签名集合移除，发送侧随即拒绝。
     */
    public function offline(Request $request, int $id): JsonResponse
    {
        $user = $this->user($request);

        // 先做归属校验：offline() 只接 id，不能让它变成「下线别人的签名」入口
        $this->signatures->findForUserOrFail($user, $id);

        $signature = $this->signatures->offline($id, (string) $request->input('reason', ''), null);

        return $this->success((new SmsSignatureResource($signature))->resolve(), '签名已下线');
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
