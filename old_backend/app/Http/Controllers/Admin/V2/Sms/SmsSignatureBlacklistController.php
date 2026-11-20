<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\SaveSmsSignatureBlacklistRequest;
use App\Http\Resources\Admin\V2\Sms\AdminSmsSignatureBlacklistResource;
use App\Models\SmsSignatureBlacklist;
use App\Services\Sms\SmsSignatureBlacklistService;
use App\Services\System\OperationLogService;
use App\Support\Pagination;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 管理端签名黑名单维护。
 *
 * 黑名单只在**写入侧**生效：租户新建或修改签名名称时被拦，已存在的签名不受影响
 * （运营加了规则就把在用的签名判死，会直接打断租户发送）。因此这里不提供
 * 「按规则批量下线签名」的能力，需要时人工在签名审核页处理。
 */
class SmsSignatureBlacklistController extends Controller
{
    public function __construct(
        private readonly SmsSignatureBlacklistService $blacklist,
        private readonly OperationLogService $operationLogs,
    ) {}

    public function index(Request $request): JsonResponse
    {
        $perPage = Pagination::clamp((int) $request->input('page_size', 20));

        return $this->paginate(
            $this->blacklist->paginate([
                'keyword' => (string) $request->input('keyword', ''),
                'match_type' => (string) $request->input('match_type', ''),
                'status' => $request->has('status') ? $request->boolean('status') : null,
            ], $perPage),
            AdminSmsSignatureBlacklistResource::class,
        );
    }

    public function store(SaveSmsSignatureBlacklistRequest $request): JsonResponse
    {
        $rule = $this->blacklist->create($request->payload(), (int) $request->user()->id);

        $this->audit($request, 'sms.signature_blacklist.create', (int) $rule->id, [
            'keyword' => (string) $rule->keyword,
            'match_type' => (string) $rule->match_type,
        ]);

        return $this->success(
            (new AdminSmsSignatureBlacklistResource($rule))->resolve(),
            '黑名单规则已创建',
        );
    }

    public function update(SaveSmsSignatureBlacklistRequest $request, int $id): JsonResponse
    {
        $rule = $this->blacklist->update($id, $request->payload());

        $this->audit($request, 'sms.signature_blacklist.update', (int) $rule->id, [
            'keyword' => (string) $rule->keyword,
            'match_type' => (string) $rule->match_type,
            'status' => (bool) $rule->status,
        ]);

        return $this->success(
            (new AdminSmsSignatureBlacklistResource($rule))->resolve(),
            '黑名单规则已更新',
        );
    }

    /**
     * 删除：直接物理删除。
     *
     * 规则本身不是业务凭证，删错重建成本极低；审计日志里保留了操作痕迹，
     * 不需要为「可恢复」再引入软删列。
     */
    public function destroy(Request $request, int $id): JsonResponse
    {
        $rule = SmsSignatureBlacklist::query()->find($id);

        if ($rule instanceof SmsSignatureBlacklist) {
            $this->audit($request, 'sms.signature_blacklist.delete', (int) $rule->id, [
                'keyword' => (string) $rule->keyword,
                'match_type' => (string) $rule->match_type,
            ]);
        }

        $this->blacklist->delete($id);

        return $this->success(null, '黑名单规则已删除');
    }

    /**
     * @param  array<string, mixed>  $detail
     */
    private function audit(Request $request, string $action, int $ruleId, array $detail): void
    {
        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: $action,
            module: 'sms_signature_blacklist',
            targetId: $ruleId,
            detail: $detail,
            ipAddress: (string) $request->ip(),
        );
    }
}
