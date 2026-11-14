<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\Sms\SendTestSmsRequest;
use App\Models\SmsAccount;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsSignature;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Services\Finance\Core\FinanceAccountService;
use App\Services\Sms\SmsChannelService;
use App\Services\Sms\SmsPackageService;
use App\Services\Sms\SmsQueryService;
use App\Services\Sms\SmsSendService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 在线发送测试（模块 2）。
 *
 * 与开放 API 的区别只有鉴权：这里是会话态（auth:sanctum），开放 API 是 HMAC。
 * 两者进入同一个 SmsSendService，计费、防刷、幂等完全一致——
 * 在线测试不是「免费通道」，它同样扣资源包/余额（否则会变成绕过计费的发送入口）。
 */
class SmsTestSendController extends Controller
{
    public function __construct(
        private readonly SmsSendService $sendService,
        private readonly SmsPackageService $packages,
    ) {}

    /**
     * 测试表单需要的下拉与预算信息。
     */
    public function options(Request $request): JsonResponse
    {
        $user = $this->user($request);
        $account = SmsAccount::query()->where('user_id', (int) $user->id)->first();

        $signatures = $account instanceof SmsAccount
            ? SmsSignature::query()
                ->where('user_id', (int) $user->id)
                ->where('status', SmsSignature::STATUS_APPROVED)
                ->orderByDesc('is_default')
                ->orderByDesc('id')
                ->get()
            : collect();

        $summary = $this->packages->summaryForUser((int) $user->id);

        // 可用模板：本租户已通过 + 平台免审核模板（都要求 isSendable）
        $templates = SmsTemplate::query()
            ->where(static function ($builder) use ($user): void {
                $builder->where(static fn ($query) => $query
                    ->where('user_id', (int) $user->id)
                    ->where('is_platform', false))
                    ->orWhere('is_platform', true);
            })
            ->where('status', SmsTemplate::STATUS_APPROVED)
            ->orderBy('is_platform')
            ->orderBy('id')
            ->get()
            ->filter(static fn (SmsTemplate $template): bool => $template->isSendable())
            ->values();

        return $this->success([
            'templates' => $templates->map(static fn (SmsTemplate $template): array => [
                'id' => (int) $template->id,
                'name' => (string) $template->name,
                'scene' => (string) $template->scene,
                'scene_label' => SmsTemplate::sceneLabel((string) $template->scene),
                'content' => (string) $template->content,
                'variables' => is_array($template->variables_json) ? array_values($template->variables_json) : [],
                'is_platform' => (bool) $template->is_platform,
            ])->all(),
            'signatures' => $signatures->map(static fn (SmsSignature $signature): array => [
                'id' => (int) $signature->id,
                'name' => (string) $signature->name,
                'is_default' => (bool) $signature->is_default,
                'sendable' => $signature->isSendable(),
            ])->values()->all(),
            'channels' => app(SmsChannelService::class)
                ->optionsForUser($account ?? new SmsAccount),
            'unit_price_cents' => $this->packages->resolveUnitPriceCents((int) $user->id, 1),
            'package_available' => (int) $summary['available_remaining'],
            'balance_cents' => app(FinanceAccountService::class)->balanceCents((int) $user->id),
            'limits' => $account instanceof SmsAccount ? [
                'interval_seconds' => (int) $account->anti_abuse_interval_seconds,
                'phone_hour' => (int) $account->anti_abuse_phone_hour_limit,
                'phone_day' => (int) $account->anti_abuse_phone_day_limit,
                'account_day' => (int) $account->anti_abuse_account_day_limit,
                'anti_abuse_enabled' => (bool) $account->anti_abuse_enabled,
            ] : null,
            'max_phones' => SmsSendService::CONSOLE_TEST_MAX_PHONES,
        ]);
    }

    /**
     * 执行一次发送测试。
     */
    public function store(SendTestSmsRequest $request): JsonResponse
    {
        $batch = $this->sendService->send($this->user($request), $request->payload());

        return $this->success($this->batchPayload($batch), $this->resultMessage($batch));
    }

    /**
     * @return array<string, mixed>
     */
    private function batchPayload(SmsMessage $batch): array
    {
        $items = SmsMessageRecipient::query()
            ->where('batch_id', (int) $batch->id)
            ->orderBy('seq')
            ->get()
            ->map(static fn (SmsMessageRecipient $row): array => [
                'recipient' => SmsQueryService::displayPhone($row, false),
                'status' => (string) $row->status,
                'blocked_by' => (string) $row->blocked_by,
                'reason_code' => (string) $row->reason_code,
                'reason_text' => (string) $row->reason_text,
                'billable_count' => (int) $row->billable_count,
            ])
            ->values()
            ->all();

        return array_merge($batch->summaryPayload(), [
            'items' => $items,
        ]);
    }

    private function resultMessage(SmsMessage $batch): string
    {
        return match ($batch->status) {
            SmsMessage::STATUS_SUCCESS => '发送成功',
            SmsMessage::STATUS_PARTIAL => '部分号码发送成功，请查看明细',
            SmsMessage::STATUS_BLOCKED => '全部号码被拦截，未产生费用',
            SmsMessage::STATUS_FAILED => '发送失败，未产生费用',
            default => '发送结果待确认',
        };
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
