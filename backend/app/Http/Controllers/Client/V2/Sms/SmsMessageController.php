<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\Sms\AggregateSmsMessagesRequest;
use App\Http\Requests\Client\V2\Sms\ListSmsGuardEventsRequest;
use App\Http\Requests\Client\V2\Sms\ListSmsMessagesRequest;
use App\Http\Requests\Client\V2\Sms\ShowSmsMessageRequest;
use App\Http\Resources\Client\V2\Sms\SmsGuardEventResource;
use App\Http\Resources\Client\V2\Sms\SmsMessageRecipientResource;
use App\Http\Resources\Client\V2\Sms\SmsMessageResource;
use App\Models\SmsMessage;
use App\Models\User;
use App\Services\Sms\SmsQueryService;
use App\Support\ApiResponseBuilder;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 用户端短信：概览与发送记录（模块 1、4）。
 *
 * 全部查询按 user_id 收敛，越权一律 404——与 ApiKeyController 的既有口径一致，
 * 「存在但不属于你」不能承认，否则 id 可被枚举。
 */
class SmsMessageController extends Controller
{
    public function __construct(
        private readonly SmsQueryService $query,
    ) {}

    /**
     * 概览：汇总 + 趋势 + 最近 20 条 + 资源包余量 + 本月按量。
     */
    public function overview(Request $request): JsonResponse
    {
        $trendDays = (int) $request->query('trend_days', 7);

        return $this->success($this->query->overview($this->user($request), $trendDays));
    }

    public function index(ListSmsMessagesRequest $request): JsonResponse
    {
        return $this->paginate(
            $this->query->paginateMessages($this->user($request), $request->filters(), $request->perPage()),
            SmsMessageResource::class,
        );
    }

    public function aggregates(AggregateSmsMessagesRequest $request): JsonResponse
    {
        return $this->success([
            'list' => $this->query->aggregates($this->user($request), $request->filters()),
        ]);
    }

    /**
     * 批次详情：请求快照（号码已掩码）+ 计费结果 + 失败/拦截原因汇总。
     */
    public function show(ShowSmsMessageRequest $request, string $messageId): JsonResponse
    {
        $batch = $this->findBatch($this->user($request), $messageId);

        return $this->success([
            'message' => (new SmsMessageResource($batch))->resolve(),
            'request_snapshot' => (array) ($batch->request_snapshot_json ?? []),
            'reasons' => $this->query->reasonBreakdown($batch),
        ]);
    }

    /**
     * 号码级明细分页。
     *
     * 明文开关在这里显式判定（而不是在 Resource 里读全局状态）：
     * 目前只对「客户查自己批次」开放掩码，明文留给导出接口（需审计）。
     */
    public function recipients(ShowSmsMessageRequest $request, string $messageId): JsonResponse
    {
        $batch = $this->findBatch($this->user($request), $messageId);
        $paginator = $this->query->paginateRecipients($batch, $request->filters(), $request->perPage());

        return $this->success(ApiResponseBuilder::pagination(
            $paginator,
            static fn ($row): array => (new SmsMessageRecipientResource($row, false))->resolve(),
        ));
    }

    /**
     * 防刷命中记录：解释「为什么这个号码被拦」。
     */
    public function guardEvents(ListSmsGuardEventsRequest $request): JsonResponse
    {
        return $this->paginate(
            $this->query->paginateGuardEvents($this->user($request), $request->filters(), $request->perPage()),
            SmsGuardEventResource::class,
        );
    }

    private function findBatch(User $user, string $messageId): SmsMessage
    {
        $batch = SmsMessage::query()
            ->where('user_id', (int) $user->id)
            ->where('message_id', trim($messageId))
            ->first();

        if (! $batch instanceof SmsMessage) {
            throw new BusinessException('发送记录不存在', 40400, 404);
        }

        return $batch;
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
