<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\ApiKey\ListApiCallLogsRequest;
use App\Http\Requests\Client\V2\ApiKey\StoreApiKeyRequest;
use App\Http\Requests\Client\V2\ApiKey\UpdateApiKeyRequest;
use App\Http\Resources\Client\V2\ApiCallLogResource;
use App\Http\Resources\Client\V2\ApiKeyCreatedResource;
use App\Http\Resources\Client\V2\ApiKeyResource;
use App\Models\ApiKey;
use App\Models\User;
use App\Services\Client\V2\ApiCallLogQueryService;
use App\Services\Client\V2\ApiKeyService;
use Illuminate\Database\Eloquent\ModelNotFoundException;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 控制台（会话态）API 密钥管理。
 *
 * 与开放 API 的 HMAC 鉴权完全解耦：这里只做「用户管理自己的密钥」，所有写操作
 * 按 user_id 收敛，越权一律 404（连「存在但不属于你」都不承认，避免枚举 id）。
 * 密钥明文只在 store() 的响应里出现一次，由 ApiKeyCreatedResource 下发。
 */
class ApiKeyController extends Controller
{
    public function __construct(
        private readonly ApiKeyService $apiKeys,
        private readonly ApiCallLogQueryService $callLogs,
    ) {}

    public function index(Request $request): JsonResponse
    {
        $keys = $this->apiKeys->listForUser($this->currentUser($request));

        return $this->success([
            'list' => ApiKeyResource::collection($keys)->resolve(),
        ]);
    }

    public function store(StoreApiKeyRequest $request): JsonResponse
    {
        $created = $this->apiKeys->createForUser(
            $this->currentUser($request),
            $request->payload(),
            $request->ip(),
        );

        return $this->success(
            (new ApiKeyCreatedResource($created))->resolve(),
            'API 密钥创建成功，密钥明文仅显示这一次，请立即保存'
        );
    }

    public function update(UpdateApiKeyRequest $request, int $id): JsonResponse
    {
        $apiKey = $this->owned($request, fn (User $user): ApiKey => $this->apiKeys->updateForUser(
            $user,
            $id,
            $request->payload(),
            $request->ip(),
        ));

        return $this->success(
            (new ApiKeyResource($apiKey))->resolve(),
            'API 密钥已更新'
        );
    }

    public function disable(Request $request, int $id): JsonResponse
    {
        $apiKey = $this->owned($request, fn (User $user): ApiKey => $this->apiKeys->disable(
            $user,
            $id,
            $request->ip(),
        ));

        return $this->success(
            (new ApiKeyResource($apiKey))->resolve(),
            'API 密钥已禁用'
        );
    }

    public function enable(Request $request, int $id): JsonResponse
    {
        $apiKey = $this->owned($request, fn (User $user): ApiKey => $this->apiKeys->enable(
            $user,
            $id,
            $request->ip(),
        ));

        return $this->success(
            (new ApiKeyResource($apiKey))->resolve(),
            'API 密钥已启用'
        );
    }

    public function destroy(Request $request, int $id): JsonResponse
    {
        $this->owned($request, function (User $user) use ($request, $id): ?ApiKey {
            // 先确认归属（不存在 → ModelNotFoundException → 404），再删除。
            $this->apiKeys->findForUserOrFail($user, $id);
            $this->apiKeys->delete($user, $id, $request->ip());

            return null;
        });

        return $this->success(null, 'API 密钥已删除，且无法恢复');
    }

    public function callLogs(ListApiCallLogsRequest $request, int $id): JsonResponse
    {
        $user = $this->currentUser($request);
        // 先按归属校验密钥，再查日志：日志表虽然也按 user_id 收敛，
        // 但「密钥不存在」应稳定返回 404，而不是空列表。
        $apiKeyId = (int) $this->owned(
            $request,
            fn (User $owner): ApiKey => $this->apiKeys->findForUserOrFail($owner, $id)
        )->id;

        return $this->paginate(
            $this->callLogs->paginateForKey((int) $user->id, $apiKeyId, $request->filters()),
            ApiCallLogResource::class
        );
    }

    /**
     * 在「当前用户」范围内执行写操作，并把 Service 的通用 ModelNotFoundException
     * 翻译成密钥语义的 40400——前端需要「API 密钥不存在」而不是「请求的资源不存在」。
     *
     * @template T
     *
     * @param  callable(User): T  $callback
     * @return T
     */
    private function owned(Request $request, callable $callback): mixed
    {
        try {
            return $callback($this->currentUser($request));
        } catch (ModelNotFoundException) {
            throw new BusinessException('API 密钥不存在', 40400, 404);
        }
    }

    private function currentUser(Request $request): User
    {
        /** @var User $user */
        $user = $request->user();

        return $user;
    }
}
