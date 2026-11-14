<?php

declare(strict_types=1);

namespace App\Http\Controllers\Open\V1;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Open\V1\ListSmsMessagesRequest;
use App\Http\Requests\Open\V1\SendSmsRequest;
use App\Models\SmsAccount;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Finance\Core\FinanceAccountService;
use App\Services\Sms\SmsPackageService;
use App\Services\Sms\SmsQueryService;
use App\Services\Sms\SmsSendService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 开放 API：短信发送与查询（scope = sms:send / sms:read）。
 *
 * 鉴权由 AuthenticateOpenApi 完成（api_id + apikey 的 HMAC），身份通过
 * $request->setUserResolver() 注入——本控制器照常读 $request->user()。
 *
 * 与参考文档（MCloud）的字段映射：phones / content / signature / channel_id
 * 语义一致；message_id 用平台自有号（SMS+YYMMDD+8 位），上游回执存
 * provider_message_id，客户对账以平台号为准（上游号可能为空或重复）。
 */
class SmsController extends Controller
{
    public function __construct(
        private readonly SmsSendService $sendService,
        private readonly SmsQueryService $query,
        private readonly SmsPackageService $packages,
    ) {}

    /**
     * 批量发送。响应字段对齐参考文档：success / failed / blocked / consumed / balance_cost。
     */
    public function send(SendSmsRequest $request): JsonResponse
    {
        $user = $this->user($request);
        $apiKeyId = (int) $request->attributes->get('open_api_key_id', 0);

        $batch = $this->sendService->send($user, $request->payload($apiKeyId));

        return $this->success(array_merge($batch->summaryPayload(), [
            'status' => $batch->apiStatus(),
            'request_key' => (string) $batch->idempotency_key,
            'replayed' => false,
        ]));
    }

    /**
     * 发送记录分页（客户对账用）。
     */
    public function messages(ListSmsMessagesRequest $request): JsonResponse
    {
        $paginator = $this->query->paginateMessages($this->user($request), $request->filters(), $request->perPage(20));

        return $this->paginate(
            $paginator,
            static fn (SmsMessage $batch): array => array_merge($batch->summaryPayload(), [
                'status' => $batch->apiStatus(),
                'signature_name' => (string) $batch->signature_name_snapshot,
                'created_at' => $batch->created_at?->format('Y-m-d H:i:s'),
            ]),
        );
    }

    /**
     * 单批详情：状态、计费结果与逐号统计。
     */
    public function messageDetail(Request $request, string $messageId): JsonResponse
    {
        $user = $this->user($request);
        $batch = SmsMessage::query()
            ->where('user_id', (int) $user->id)
            ->where('message_id', trim($messageId))
            ->first();

        if (! $batch instanceof SmsMessage) {
            throw new BusinessException('发送记录不存在', 40400, 404);
        }

        $stats = SmsMessageRecipient::query()
            ->where('batch_id', (int) $batch->id)
            ->selectRaw('status, COUNT(*) as cnt')
            ->groupBy('status')
            ->pluck('cnt', 'status');

        return $this->success(array_merge($batch->summaryPayload(), [
            'status' => $batch->apiStatus(),
            'items_summary' => [
                'success' => (int) ($stats[SmsMessageRecipient::STATUS_SUCCESS] ?? 0),
                'failed' => (int) ($stats[SmsMessageRecipient::STATUS_FAILED] ?? 0),
                'blocked' => (int) ($stats[SmsMessageRecipient::STATUS_BLOCKED] ?? 0),
            ],
            'reasons' => $this->query->reasonBreakdown($batch),
            'created_at' => $batch->created_at?->format('Y-m-d H:i:s'),
        ]));
    }

    /**
     * 可用签名（只返回 approved 且有上游 ID 的，避免客户拿到不可用的签名去发送）。
     */
    public function signatures(Request $request): JsonResponse
    {
        $user = $this->user($request);

        $list = SmsSignature::query()
            ->where('user_id', (int) $user->id)
            ->where('status', SmsSignature::STATUS_APPROVED)
            ->orderByDesc('is_default')
            ->orderBy('id')
            ->get()
            ->filter(static fn (SmsSignature $signature): bool => $signature->isSendable())
            ->map(static fn (SmsSignature $signature): array => [
                'id' => (int) $signature->id,
                'name' => (string) $signature->name,
                'is_default' => (bool) $signature->is_default,
            ])
            ->values()
            ->all();

        return $this->success(['list' => $list]);
    }

    /**
     * 余量自查（发送前预算）：可用资源包、是否开通按量、余额与单价。
     */
    public function packages(Request $request): JsonResponse
    {
        $user = $this->user($request);
        $summary = $this->packages->summaryForUser((int) $user->id);

        $account = SmsAccount::query()->where('user_id', (int) $user->id)->first();

        return $this->success([
            'available_remaining' => (int) $summary['available_remaining'],
            'expired_remaining' => (int) $summary['expired_remaining'],
            'metered_enabled' => (bool) ($account->payg_enabled ?? false),
            'balance_cents' => app(FinanceAccountService::class)->balanceCents((int) $user->id),
            'unit_price_cents' => $this->packages->resolveUnitPriceCents((int) $user->id, 1),
        ]);
    }

    private function user(Request $request): User
    {
        $user = $request->user();

        if (! $user instanceof User) {
            throw new BusinessException('未认证', 40100, 401);
        }

        return $user;
    }
}
