<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Constants\FinanceLedgerEventType;
use App\Exceptions\BusinessException;
use App\Models\SmsAccount;
use App\Models\SmsChannel;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsPaygCharge;
use App\Models\SmsSignature;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Services\Finance\Core\FinanceAccountService;
use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Support\PhoneMasker;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Log;

/**
 * 商品化短信发送链路（在线测试与开放 API 共用）。
 *
 * 固定顺序（顺序即契约，改动前先想清楚每一环失败时用户看到什么）：
 *   ① 参数与数量上限 → ② 幂等占用 → ③ 签名解析 → ④ 通道解析
 *   → ⑤ 防刷前置（逐号拦截） → ⑥ 额度预检 → ⑦ 逐号调上游
 *   → ⑧ 结算（先扣资源包、缺口按量扣现金） → ⑨ 返回批次
 *
 * **智能检查不在这里**：它由发送后事件触发、只发邮件，任何情况下都不得
 * 出现在本类或其依赖链里（见 SmsAnomalyService 类注释）。
 *
 * 计费口径：按「受理成功条数」(billable_count) 计费；上游 blocked/failed 一律不计平台费。
 */
class SmsSendService
{
    /** 在线测试硬上限（前端限制不可信，这里才是判据） */
    public const CONSOLE_TEST_MAX_PHONES = 10;

    /** 开放 API 硬上限，对齐参考文档 */
    public const OPEN_API_MAX_PHONES = 1000;

    public function __construct(
        private readonly SmsSignatureService $signatures,
        private readonly SmsTemplateService $templates,
        private readonly SmsGuardService $guard,
        private readonly SmsPackageService $packages,
        private readonly SmsUpstreamResolver $upstreams,
        private readonly FinanceAccountService $accounts,
        private readonly SmsChannelService $channels,
    ) {}

    /**
     * 发送一批短信。
     *
     * @param  array<string, mixed>  $payload  phones / content / template_code / variables /
     *                                         signature_id / signature_name / channel_id / idempotency_key / source
     */
    public function send(User $user, array $payload): SmsMessage
    {
        $source = (string) ($payload['source'] ?? SmsMessage::SOURCE_CONSOLE_TEST);
        $phones = $this->normalizePhones($payload['phones'] ?? []);
        $idempotencyKey = trim((string) ($payload['idempotency_key'] ?? ''));

        $this->assertPhoneCount($phones, $source);
        $this->assertIdempotencyKey($idempotencyKey);

        $content = trim((string) ($payload['content'] ?? ''));
        $templateId = (int) ($payload['template_id'] ?? 0);
        $templateCode = trim((string) ($payload['template_code'] ?? ''));
        $variables = (array) ($payload['variables'] ?? []);

        // 模板 ID 指向本平台模板（租户模板 / 平台免审核模板）。指定后正文一律以模板为准，
        // 不采信请求里的 content，否则「选了模板却发了另一段正文」会让审核过的模板形同虚设。
        $template = null;
        if ($templateId > 0) {
            $template = $this->templates->findForSend($user, $templateId);

            if (! $template instanceof SmsTemplate) {
                throw new BusinessException('模板不存在或不属于当前账号', 42200, 422);
            }

            $content = $this->renderTemplateContent($template, $variables);
        }

        if ($content === '' && $templateCode === '') {
            throw new BusinessException('请填写短信正文或选择模板', 42200, 422);
        }

        $requestHash = SmsMessage::hashRequest([
            'phones' => $phones,
            'content' => $content,
            'template_id' => $templateId,
            'template_code' => $templateCode,
            'variables' => (array) ($payload['variables'] ?? []),
            'signature_id' => $payload['signature_id'] ?? null,
            'signature_name' => $payload['signature_name'] ?? null,
            'channel_id' => $payload['channel_id'] ?? null,
        ]);

        // ② 幂等：同键同内容直接重放；同键异内容 409（既不执行也不覆盖）
        $existing = SmsMessage::query()
            ->where('user_id', (int) $user->id)
            ->where('idempotency_key', $idempotencyKey)
            ->first();

        if ($existing instanceof SmsMessage) {
            if (! hash_equals((string) $existing->request_hash, $requestHash)) {
                throw new BusinessException('同一幂等键不能用于不同内容的请求', 40900, 409);
            }

            if (! $existing->isFinalized()) {
                throw new BusinessException('相同请求正在处理中，请稍后再试', 40900, 409);
            }

            return $existing;
        }

        $account = $this->accountFor($user);

        // ③ 签名：必须是本租户 approved 且已回填上游签名 ID
        $signature = $this->signatures->resolveForSend(
            $user,
            isset($payload['signature_id']) ? (int) $payload['signature_id'] : null,
            isset($payload['signature_name']) ? (string) $payload['signature_name'] : null,
        );

        // ④ 通道：显式选择要满足「允许自选 + 通道启用 + 上游可用」；无通道直接拒绝
        $channel = $this->channels->resolveForSend(
            $user,
            $account,
            isset($payload['channel_id']) ? (int) $payload['channel_id'] : null,
            $signature,
        );

        // ④' 上游解析必须排在批次落库之前：批次一旦以 pending 落库而解析失败，
        // 它永远不会被结算，同幂等键重试还会命中「处理中」分支返回 409，
        // 等于把用户永久卡在同一个请求上。
        $sender = $this->upstreams->require((string) $channel->provider_key);

        // ⑤ 防刷：整批账号上限先判（不通过就整批拒绝），再逐号判
        $accountCheck = $this->guard->checkAccountDaily((int) $user->id, $account, count($phones));
        if (! $accountCheck['allowed']) {
            throw new BusinessException($accountCheck['reason_text'], 42206, 422);
        }

        $renderedContent = $this->renderContent($content, (array) ($payload['variables'] ?? []));

        // ⑥ 额度预检：资源包 + 余额是否覆盖本次规模（不足不调上游）
        $estimatedCharge = $this->precheckQuota($user, $account, count($phones));

        $batch = DB::transaction(function () use (
            $user,
            $source,
            $idempotencyKey,
            $requestHash,
            $phones,
            $renderedContent,
            $templateCode,
            $template,
            $signature,
            $channel,
            $payload
        ): SmsMessage {
            return SmsMessage::query()->create([
                'user_id' => (int) $user->id,
                'api_key_id' => isset($payload['api_key_id']) ? (int) $payload['api_key_id'] : null,
                'source' => $source,
                'idempotency_key' => $idempotencyKey,
                'request_hash' => $requestHash,
                'signature_id' => (int) $signature->id,
                'signature_name_snapshot' => (string) $signature->name,
                'channel_id' => (int) $channel->id,
                'channel_name_snapshot' => (string) $channel->name,
                'template_id' => $template?->id,
                'template_code' => $templateCode,
                'content_rendered' => $renderedContent,
                'request_snapshot_json' => [
                    'phones_masked' => array_map(static fn (string $p): string => PhoneMasker::mask($p), $phones),
                    'content' => $renderedContent,
                    'template_id' => $template?->id,
                    'template_code' => $templateCode,
                    'variables' => (array) ($payload['variables'] ?? []),
                    'signature' => (string) $signature->name,
                    'channel_id' => (int) $channel->id,
                ],
                'total_count' => count($phones),
                'status' => SmsMessage::STATUS_PENDING,
                'settlement_status' => SmsMessage::SETTLEMENT_NONE,
                'ip_address' => (string) ($payload['ip_address'] ?? ''),
            ]);
        });

        if ($template instanceof SmsTemplate) {
            // 使用次数按「提交条数」累加（含被防刷拦下的号），仅用于展示与运营判断热度
            $this->templates->markUsed($template, count($phones));
        }

        return $this->deliverAndSettle($user, $account, $batch, $phones, $renderedContent, $signature, $channel, $sender, $estimatedCharge);
    }

    /**
     * 逐号发送并结算（拆出来是为了让主流程可读；失败补偿仍收敛在此）。
     *
     * 上游在批次级固定一次：一个售卖批次 = 一个通道 = 一个上游，
     * 逐号切换上游会让成本与回执口径无法对账。
     *
     * @param  list<string>  $phones
     * @param  array{unit_price_cents: int, package_available: int, sufficient: bool}  $estimate
     */
    private function deliverAndSettle(
        User $user,
        SmsAccount $account,
        SmsMessage $batch,
        array $phones,
        string $content,
        SmsSignature $signature,
        SmsChannel $channel,
        SmsUpstreamSender $sender,
        array $estimate,
    ): SmsMessage {
        $perPhone = [];

        foreach ($phones as $index => $phone) {
            $guardResult = $this->guard->checkPhone((int) $user->id, $account, $phone);

            if (! $guardResult['allowed']) {
                $perPhone[] = [
                    'phone' => $phone,
                    'seq' => $index + 1,
                    'status' => SmsMessageRecipient::STATUS_BLOCKED,
                    'blocked_by' => SmsMessageRecipient::BLOCKED_BY_ANTI_ABUSE,
                    'reason_code' => $guardResult['reason_code'],
                    'reason_text' => $guardResult['reason_text'],
                    'provider_code' => '',
                    'billable' => 0,
                ];

                continue;
            }

            $perPhone[] = $this->deliverOne($sender, $phone, $content, $batch, $signature, $channel, $index + 1);
        }

        return $this->settle($user, $account, $batch, $perPhone, $estimate);
    }

    /**
     * 单号码调用上游。任何异常都转成 failed 明细，不让一个号码拖垮整批。
     *
     * @return array<string, mixed>
     */
    private function deliverOne(
        SmsUpstreamSender $sender,
        string $phone,
        string $content,
        SmsMessage $batch,
        SmsSignature $signature,
        SmsChannel $channel,
        int $seq,
    ): array {
        $options = array_filter([
            'sign_name' => (string) $signature->provider_sign_name !== ''
                ? (string) $signature->provider_sign_name
                : (string) $signature->name,
            'channel' => $channel->provider_channel_id ? (string) $channel->provider_channel_id : null,
        ], static fn (mixed $value): bool => $value !== null && $value !== '');

        try {
            $result = $sender->sendMessage(new SmsMessageRequest(
                phone: $phone,
                templateCode: (string) $batch->template_code,
                content: $content,
                options: $options,
            ));
        } catch (\Throwable $exception) {
            Log::warning('[短信发送] 单号码投递异常', [
                'message_id' => (string) $batch->message_id,
                'phone' => PhoneMasker::mask($phone),
                'message' => $exception->getMessage(),
            ]);

            return [
                'phone' => $phone,
                'seq' => $seq,
                'status' => SmsMessageRecipient::STATUS_FAILED,
                'blocked_by' => '',
                'reason_code' => 'provider_error',
                'reason_text' => '短信通道调用失败',
                'provider_code' => '',
                'billable' => 0,
            ];
        }

        $accepted = $result->status === 'success' || trim((string) $result->requestId) !== '';

        return [
            'phone' => $phone,
            'seq' => $seq,
            'status' => $accepted ? SmsMessageRecipient::STATUS_SUCCESS : SmsMessageRecipient::STATUS_FAILED,
            'blocked_by' => '',
            'reason_code' => $accepted ? '' : 'provider_rejected',
            'reason_text' => $accepted ? '' : '短信通道拒绝发送',
            'provider_code' => (string) $result->status,
            'provider_message_id' => (string) ($result->requestId ?? ''),
            'billable' => $accepted ? 1 : 0,
        ];
    }

    /**
     * 结算：写号码明细 → 扣资源包 → 缺口按量扣现金 → 更新批次状态。
     *
     * @param  list<array<string, mixed>>  $rows
     * @param  array{unit_price_cents: int, package_available: int, sufficient: bool}  $estimate
     */
    private function settle(User $user, SmsAccount $account, SmsMessage $batch, array $rows, array $estimate): SmsMessage
    {
        // 整段结算必须是一个事务：资源包扣减、缺口现金扣款、明细与批次状态
        // 分处不同事务时，任一步失败都会留下「扣了资源包没扣钱/没记明细」的半截状态，
        // 而批次停在 pending，用同一幂等键重试又会命中「相同请求正在处理中」。
        return DB::transaction(function () use ($user, $account, $batch, $rows, $estimate): SmsMessage {
            return $this->settleWithinTransaction($user, $account, $batch, $rows, $estimate);
        });
    }

    /**
     * 结算主体。调用方必须已在事务内（见 settle()）。
     *
     * @param  list<array<string, mixed>>  $rows
     * @param  array{unit_price_cents: int, package_available: int, sufficient: bool}  $estimate
     */
    private function settleWithinTransaction(User $user, SmsAccount $account, SmsMessage $batch, array $rows, array $estimate): SmsMessage
    {
        $success = 0;
        $failed = 0;
        $blocked = 0;
        $billable = 0;
        $providerMessageId = '';

        foreach ($rows as $row) {
            if ($row['status'] === SmsMessageRecipient::STATUS_SUCCESS) {
                $success++;
            } elseif ($row['status'] === SmsMessageRecipient::STATUS_BLOCKED) {
                $blocked++;
            } else {
                $failed++;
            }

            $billable += (int) $row['billable'];

            if ($providerMessageId === '' && isset($row['provider_message_id']) && (string) $row['provider_message_id'] !== '') {
                $providerMessageId = (string) $row['provider_message_id'];
            }
        }

        $packageConsumed = 0;
        $balanceCostCents = 0;
        $unitPrice = (int) $estimate['unit_price_cents'];
        $chargeId = null;

        if ($billable > 0) {
            $deduct = $this->packages->deduct($user, $billable, (int) $batch->id);
            $packageConsumed = (int) $deduct['consumed'];
            $shortfall = (int) $deduct['shortfall'];

            if ($shortfall > 0 && $unitPrice > 0) {
                $balanceCostCents = $shortfall * $unitPrice;

                // 已在 settle() 的外层事务内：这里不再另开事务，避免「先提交资源包、
                // 再失败于现金扣款」的跨事务半截状态。
                $mutation = $this->accounts->debit(
                    (int) $user->id,
                    $balanceCostCents,
                    FinanceLedgerEventType::SMS_FEE,
                    [
                        'source_type' => 'sms_message',
                        'source_id' => (int) $batch->id,
                        'remark' => '短信按量扣费 '.$batch->invoiceRemark(),
                        'operator_type' => 'system',
                        'operator_name' => 'system',
                        'trace_id' => (string) $batch->trace_id,
                    ],
                );

                $charge = SmsPaygCharge::query()->create([
                    'user_id' => (int) $user->id,
                    'batch_id' => (int) $batch->id,
                    'message_id' => (string) $batch->message_id,
                    'quantity' => $shortfall,
                    'unit_price_cents' => $unitPrice,
                    'amount_cents' => $balanceCostCents,
                    'status' => SmsPaygCharge::STATUS_CHARGED,
                    'ledger_entry_id' => $mutation->entryId,
                    'created_at' => now(),
                ]);

                $chargeId = (int) $charge->id;
            } elseif ($shortfall > 0) {
                // 单价未配置：不扣钱但必须留痕，否则对账会看到「发了却没收钱」
                $charge = SmsPaygCharge::query()->create([
                    'user_id' => (int) $user->id,
                    'batch_id' => (int) $batch->id,
                    'message_id' => (string) $batch->message_id,
                    'quantity' => $shortfall,
                    'unit_price_cents' => 0,
                    'amount_cents' => 0,
                    'status' => SmsPaygCharge::STATUS_WAIVED,
                    'ledger_entry_id' => null,
                    'created_at' => now(),
                ]);

                $chargeId = (int) $charge->id;
            }
        }

        $status = match (true) {
            $success > 0 && ($failed > 0 || $blocked > 0) => SmsMessage::STATUS_PARTIAL,
            $success > 0 => SmsMessage::STATUS_SUCCESS,
            $blocked > 0 && $failed === 0 => SmsMessage::STATUS_BLOCKED,
            default => SmsMessage::STATUS_FAILED,
        };

        // 明细与批次状态同上：已在外层事务内，不再另开事务。
        foreach ($rows as $row) {
            SmsMessageRecipient::query()->create([
                'batch_id' => (int) $batch->id,
                'message_id' => (string) $batch->message_id,
                'seq' => (int) $row['seq'],
                'recipient' => (string) $row['phone'],
                'status' => (string) $row['status'],
                'blocked_by' => (string) $row['blocked_by'],
                'reason_code' => (string) $row['reason_code'],
                'reason_text' => (string) $row['reason_text'],
                'provider_code' => (string) $row['provider_code'],
                'billable_count' => (int) $row['billable'],
                'created_at' => now(),
            ]);
        }

        $batch->forceFill([
            'success_count' => $success,
            'failed_count' => $failed,
            'blocked_count' => $blocked,
            'billable_count' => $billable,
            'consumed_count' => $billable,
            'package_consumed' => $packageConsumed,
            'unit_price_cents' => $unitPrice,
            'balance_cost_cents' => $balanceCostCents,
            'provider_message_id' => $providerMessageId,
            'status' => $status,
            'settlement_status' => SmsMessage::SETTLEMENT_SETTLED,
            'finished_at' => now(),
        ])->save();

        // 成功才占用防刷计数：被拦的号码不占窗口，否则用户会被自己的拦截记录二次惩罚
        foreach ($rows as $row) {
            if ($row['status'] === SmsMessageRecipient::STATUS_SUCCESS) {
                $this->guard->recordPhoneHit((int) $user->id, (string) $row['phone']);
            }
        }

        if ($success > 0) {
            $this->guard->recordAccountHits((int) $user->id, $success);
            $this->signatures->incrementUsage((int) $batch->signature_id, $success);
        }

        if ($chargeId !== null && (int) $batch->balance_cost_cents > 0) {
            // 余额被扣到 0 以下由 FinanceAccountService 拦；这里只同步计费状态
            $account->forceFill(['billing_status' => SmsAccount::BILLING_OK])->save();
        }

        return $batch->fresh() ?? $batch;
    }

    /**
     * 额度预检：不预扣，只判断「这批如果全部成功，资源包+余额够不够」。
     *
     * @return array{unit_price_cents: int, package_available: int, sufficient: bool}
     */
    private function precheckQuota(User $user, SmsAccount $account, int $phoneCount): array
    {
        $summary = $this->packages->summaryForUser((int) $user->id);
        $available = (int) $summary['available_remaining'];

        $shortfall = max(0, $phoneCount - $available);
        $unitPrice = $shortfall > 0
            ? $this->packages->resolveUnitPriceCents((int) $user->id, $phoneCount)
            : 0;

        if ($shortfall > 0) {
            if (! (bool) $account->payg_enabled) {
                throw new BusinessException('资源包余量不足，且未开通按量计费', 42204, 422);
            }

            // 单价为 0 = 按量计费尚未配置。此时放行等于免费发送，属收入损失，
            // 必须拒绝并交给运营补配置（0 元不是「免费」语义，是「未定价」）。
            if ($unitPrice <= 0) {
                throw new BusinessException('按量计费单价未配置，请联系客服', 42204, 422);
            }

            $requiredCents = $shortfall * $unitPrice;
            $balance = $this->accounts->balanceCents((int) $user->id);

            if ($requiredCents > $balance) {
                throw new BusinessException('资源包与账户余额不足以支付本次发送', 42204, 422);
            }
        }

        return [
            'unit_price_cents' => $unitPrice,
            'package_available' => $available,
            'sufficient' => true,
        ];
    }

    private function accountFor(User $user): SmsAccount
    {
        $account = SmsAccount::query()->where('user_id', (int) $user->id)->first();

        if (! $account instanceof SmsAccount) {
            throw new BusinessException('短信服务尚未开通，请先购买资源包', 40300, 403);
        }

        if ($account->status !== SmsAccount::STATUS_ACTIVE) {
            throw new BusinessException('短信服务已停用，请联系客服', 40300, 403);
        }

        return $account;
    }

    /**
     * 号码归一与去重：仅剥大陆国家码，国际号码原样保留（与插件口径一致）。
     *
     * @return list<string>
     */
    private function normalizePhones(mixed $phones): array
    {
        if (is_string($phones)) {
            $phones = preg_split('/[\s,，;；]+/u', $phones) ?: [];
        }

        if (! is_array($phones)) {
            throw new BusinessException('号码格式不正确', 42200, 422);
        }

        $normalized = [];
        foreach ($phones as $raw) {
            $phone = $this->normalizePhone((string) $raw);
            if ($phone === '') {
                continue;
            }

            if (! preg_match('/^\+?\d{5,20}$/', $phone)) {
                throw new BusinessException('号码格式不正确：'.PhoneMasker::mask($phone), 42200, 422);
            }

            // 去重保序：同一个号码发两次既要按一次计费，也不该发两条
            if (! in_array($phone, $normalized, true)) {
                $normalized[] = $phone;
            }
        }

        if ($normalized === []) {
            throw new BusinessException('请至少填写一个接收号码', 42200, 422);
        }

        return $normalized;
    }

    private function normalizePhone(string $phone): string
    {
        $compact = preg_replace('/[\s\-()]+/u', '', trim($phone)) ?? trim($phone);

        if ($compact === '') {
            return '';
        }

        foreach (['+86', '0086', '86'] as $prefix) {
            if (! str_starts_with($compact, $prefix)) {
                continue;
            }

            $rest = substr($compact, strlen($prefix));
            if (preg_match('/^1[3-9]\d{9}$/', $rest) === 1) {
                return $rest;
            }
        }

        return $compact;
    }

    /**
     * @param  list<string>  $phones
     */
    private function assertPhoneCount(array $phones, string $source): void
    {
        $max = $source === SmsMessage::SOURCE_OPEN_API
            ? self::OPEN_API_MAX_PHONES
            : self::CONSOLE_TEST_MAX_PHONES;

        if (count($phones) > $max) {
            throw new BusinessException(
                sprintf('单次最多 %d 个号码，请分批发送', $max),
                42203,
                422,
            );
        }
    }

    private function assertIdempotencyKey(string $key): void
    {
        if ($key === '') {
            throw new BusinessException('缺少幂等键，请为每次发送生成唯一 request_key', 42200, 422);
        }

        if (mb_strlen($key) > 128) {
            throw new BusinessException('幂等键长度不能超过 128 个字符', 42200, 422);
        }
    }

    /**
     * 正文变量渲染：支持 ${name} / {{name}} / {name}，未知变量保持原样。
     *
     * 未知变量不报错是刻意的：模板里可能有业务方自己后续替换的占位符，
     * 平台直接失败会让整批发不出去；管理端测试发送时才校验变量完整性。
     *
     * @param  array<string, mixed>  $variables
     */
    private function renderContent(string $content, array $variables): string
    {
        if ($variables === [] || $content === '') {
            return $content;
        }

        $replacements = [];
        foreach ($variables as $key => $value) {
            $name = trim((string) $key);
            if ($name === '') {
                continue;
            }

            $replacements['${'.$name.'}'] = (string) $value;
            $replacements['{{'.$name.'}}'] = (string) $value;
            $replacements['{'.$name.'}'] = (string) $value;
        }

        // 先替换长占位符（${x} / {{x}}），再替换单括号，避免 {{x}} 被 {x} 规则截断
        return strtr($content, $replacements);
    }

    /**
     * 用模板正文渲染发送内容。
     *
     * 与正文直发的区别：模板的变量是**契约**，缺变量直接失败——
     * 缺变量发出去等于给客户发一条带 `${code}` 的短信，比不发更糟。
     *
     * @param  array<string, mixed>  $variables
     */
    private function renderTemplateContent(SmsTemplate $template, array $variables): string
    {
        $required = is_array($template->variables_json) ? $template->variables_json : [];
        $missing = array_diff($required, array_map('strval', array_keys($variables)));

        if ($missing !== []) {
            throw new BusinessException('模板缺少变量：'.implode('、', $missing), 42200, 422);
        }

        return $this->renderContent((string) $template->content, $variables);
    }
}
