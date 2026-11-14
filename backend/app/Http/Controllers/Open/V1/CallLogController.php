<?php

declare(strict_types=1);

namespace App\Http\Controllers\Open\V1;

use App\Http\Controllers\Controller;
use App\Http\Requests\Open\V1\ListCallLogsRequest;
use App\Http\Resources\Client\V2\ApiCallLogResource;
use App\Models\ApiKey;
use App\Services\Client\V2\ApiCallLogQueryService;

/**
 * 开放 API：查询当前密钥自身的调用记录。
 *
 * 密钥 ID 取自 AuthenticateOpenApi 注入的 open_api_key 属性，不接受任何入参指定别的密钥；
 * 查询仍叠加 user_id 双条件，避免日志表将来出现跨用户 api_key_id 时被越权读到。
 */
class CallLogController extends Controller
{
    public function __construct(
        private readonly ApiCallLogQueryService $callLogs,
    ) {}

    public function index(ListCallLogsRequest $request)
    {
        $apiKey = $request->attributes->get('open_api_key');

        if (! $apiKey instanceof ApiKey) {
            // 走到这里说明路由没挂 open.api，属配置错误；按未认证处理而不是返回空列表。
            return $this->error(40100, '未认证');
        }

        return $this->paginate(
            $this->callLogs->paginateForKey(
                (int) $apiKey->user_id,
                (int) $apiKey->id,
                $request->filters()
            ),
            ApiCallLogResource::class
        );
    }
}
