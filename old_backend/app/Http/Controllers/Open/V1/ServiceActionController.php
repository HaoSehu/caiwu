<?php

declare(strict_types=1);

namespace App\Http\Controllers\Open\V1;

use App\Http\Controllers\Controller;
use App\Http\Requests\Open\V1\PasswordResetRequest;
use App\Http\Requests\Open\V1\PowerActionRequest;
use App\Http\Requests\Open\V1\ReinstallRequest;
use App\Http\Resources\V2\ActionResultResource;
use App\Services\Client\V2\ClientActionV2Service;
use Illuminate\Http\Request;

/**
 * 开放 API：实例运维动作（开机/关机/重启/重置密码/重装系统）。
 *
 * 直接复用 ClientActionV2Service：内部持有 ServiceActionLock（与网页端同一把锁，
 * 所以「控制台点重启 + 脚本同时重启」会串行化），并以 $request->user() 做归属收敛。
 * 审计上下文取自请求（IP、X-Request-Id），与网页端操作同源可追溯。
 */
class ServiceActionController extends Controller
{
    public function __construct(
        private readonly ClientActionV2Service $actions,
    ) {}

    public function power(PowerActionRequest $request, int $id)
    {
        return $this->success(
            ActionResultResource::make(
                $this->actions->powerAction($request->user(), $id, (string) $request->validated()['action'], $request)
            )->resolve(),
            '操作已提交'
        );
    }

    public function resetPassword(PasswordResetRequest $request, int $id)
    {
        return $this->success(
            ActionResultResource::make(
                $this->actions->resetPassword($request->user(), $id, $request->validated(), $request)
            )->resolve(),
            '重置密码指令已提交'
        );
    }

    public function reinstall(ReinstallRequest $request, int $id)
    {
        return $this->success(
            ActionResultResource::make(
                $this->actions->reinstall($request->user(), $id, $request->validated(), $request)
            )->resolve(),
            '重装系统任务已提交'
        );
    }
}
