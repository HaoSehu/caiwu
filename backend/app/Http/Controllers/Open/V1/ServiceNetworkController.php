<?php

declare(strict_types=1);

namespace App\Http\Controllers\Open\V1;

use App\Http\Controllers\Controller;
use App\Http\Requests\Open\V1\CreateNatForwardingRequest;
use App\Http\Requests\Open\V1\CreateSecurityGroupRequest;
use App\Http\Requests\Open\V1\CreateSecurityRuleRequest;
use App\Services\ClientServiceConsole\ClientServiceConsoleService;
use App\Services\ClientServiceConsole\ServiceActionLock;
use App\Support\RequestContext;
use Illuminate\Http\Request;

/**
 * 开放 API：安全组与端口转发。
 *
 * 与 Client\V2\ServiceNetworkController 一一对应，区别只有鉴权来源
 * （开放 API 由 HMAC 中间件注入用户）。写操作统一经 ServiceActionLock 串行化，
 * 锁维度是「用户 + 实例 + 动作」，与网页端共用同一把锁。
 */
class ServiceNetworkController extends Controller
{
    public function __construct(
        private readonly ClientServiceConsoleService $services,
        private readonly ServiceActionLock $serviceActionLock,
    ) {}

    public function securityGroups(Request $request, int $id)
    {
        return $this->success(
            $this->services->getSecurityGroupsForUser(
                $request->user(),
                $id,
                $this->booleanQuery($request, 'fresh')
            )
        );
    }

    public function securityGroupRules(Request $request, int $id, int $groupId)
    {
        return $this->success(
            $this->services->getSecurityGroupRulesForUser($request->user(), $id, $groupId)
        );
    }

    public function createSecurityGroup(CreateSecurityGroupRequest $request, int $id)
    {
        $data = $request->validated();

        return $this->success(
            $this->lockedAction($request, $id, 'security_group_create', fn () => $this->services->createSecurityGroupForUser(
                $request->user(),
                $id,
                $data,
                RequestContext::forClient($request)
            )),
            '创建成功'
        );
    }

    public function applySecurityGroup(Request $request, int $id, int $groupId)
    {
        return $this->success(
            $this->lockedAction($request, $id, 'security_group_apply_'.$groupId, fn () => $this->services->applySecurityGroupForUser(
                $request->user(),
                $id,
                $groupId,
                RequestContext::forClient($request)
            )),
            '应用成功'
        );
    }

    public function deleteSecurityGroup(Request $request, int $id, int $groupId)
    {
        return $this->success(
            $this->lockedAction($request, $id, 'security_group_delete_'.$groupId, fn () => $this->services->deleteSecurityGroupForUser(
                $request->user(),
                $id,
                $groupId,
                RequestContext::forClient($request)
            )),
            '删除成功'
        );
    }

    public function createSecurityRule(CreateSecurityRuleRequest $request, int $id, int $groupId)
    {
        $data = $request->validated();

        return $this->success(
            $this->lockedAction($request, $id, 'security_rule_create_'.$groupId, fn () => $this->services->createSecurityRuleForUser(
                $request->user(),
                $id,
                $groupId,
                $data,
                RequestContext::forClient($request)
            )),
            '创建成功'
        );
    }

    public function deleteSecurityRule(Request $request, int $id, int $groupId, int $ruleId)
    {
        return $this->success(
            $this->lockedAction($request, $id, 'security_rule_delete_'.$groupId.'_'.$ruleId, fn () => $this->services->deleteSecurityRuleForUser(
                $request->user(),
                $id,
                $groupId,
                $ruleId,
                RequestContext::forClient($request)
            )),
            '删除成功'
        );
    }

    public function natForwardings(Request $request, int $id)
    {
        return $this->success($this->services->getNatForwardingsForUser($request->user(), $id));
    }

    public function createNatForwarding(CreateNatForwardingRequest $request, int $id)
    {
        $data = $request->validated();

        return $this->success(
            $this->lockedAction($request, $id, 'nat_create', fn () => $this->services->createNatForwardingForUser(
                $request->user(),
                $id,
                $data,
                RequestContext::forClient($request)
            )),
            '端口转发创建成功'
        );
    }

    public function deleteNatForwarding(Request $request, int $id, int $forwardingId)
    {
        return $this->success(
            $this->lockedAction($request, $id, 'nat_delete_'.$forwardingId, fn () => $this->services->deleteNatForwardingForUser(
                $request->user(),
                $id,
                $forwardingId,
                RequestContext::forClient($request)
            )),
            '端口转发删除成功'
        );
    }

    private function lockedAction(Request $request, int $id, string $action, callable $callback): mixed
    {
        // open.api 中间件保证 user 已解析，这里不需要再判空。
        return $this->serviceActionLock->execute(
            (int) $request->user()->id,
            $id,
            $action,
            $callback
        );
    }
}
