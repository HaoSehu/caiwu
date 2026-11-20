<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2;

use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\User\ListUserApiKeysRequest;
use App\Http\Resources\Admin\V2\AdminUserApiKeyResource;
use App\Models\AdminUser;
use App\Models\User;
use App\Services\Client\V2\ApiKeyService;
use Illuminate\Http\Request;

/**
 * 管理端：查看与处置某用户的开放 API 密钥。
 *
 * 不提供创建：密钥只能由用户本人创建并当场保存明文，管理端即使能创建也无法
 * 安全交付给用户。这里只做只读检索 + 风控处置（禁用/启用/删除）。
 * 权限码复用 user.detail（读）与 user.manage（写），不新增权限码。
 */
class UserApiKeyController extends Controller
{
    public function __construct(
        private readonly ApiKeyService $apiKeys,
    ) {}

    public function index(ListUserApiKeysRequest $request, User $user)
    {
        return $this->paginate(
            $this->apiKeys->paginateForAdmin(
                (int) $user->id,
                $request->filters(),
                $request->perPage(20)
            ),
            AdminUserApiKeyResource::class
        );
    }

    public function disable(Request $request, User $user, int $apiKey)
    {
        [$adminId, $adminName] = $this->resolveAdminActor($request);

        return $this->success(
            (new AdminUserApiKeyResource(
                $this->apiKeys->disableByAdmin((int) $user->id, $apiKey, $adminId, $adminName, $request->ip())
            ))->resolve(),
            'API 密钥已禁用'
        );
    }

    public function enable(Request $request, User $user, int $apiKey)
    {
        [$adminId, $adminName] = $this->resolveAdminActor($request);

        return $this->success(
            (new AdminUserApiKeyResource(
                $this->apiKeys->enableByAdmin((int) $user->id, $apiKey, $adminId, $adminName, $request->ip())
            ))->resolve(),
            'API 密钥已启用'
        );
    }

    public function destroy(Request $request, User $user, int $apiKey)
    {
        [$adminId, $adminName] = $this->resolveAdminActor($request);

        $this->apiKeys->deleteByAdmin((int) $user->id, $apiKey, $adminId, $adminName, $request->ip());

        return $this->success(null, 'API 密钥已删除，且无法恢复');
    }

    /**
     * 审计操作者取值链与管理端资金写口一致的字段（username → email → 'admin'），
     * 保证同一操作者在不同模块的 activity_logs 里落到同一个名字。
     *
     * @return array{0: int, 1: string}
     */
    private function resolveAdminActor(Request $request): array
    {
        $actor = $request->user();

        if ($actor instanceof AdminUser) {
            return [(int) $actor->getKey(), (string) ($actor->username ?? $actor->email ?? 'admin')];
        }

        return [0, 'admin'];
    }
}
