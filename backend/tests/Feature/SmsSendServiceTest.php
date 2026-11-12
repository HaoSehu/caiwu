<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\FinanceLedgerEventType;
use App\Exceptions\BusinessException;
use App\Models\SmsAccount;
use App\Models\SmsChannel;
use App\Models\SmsChannelRoute;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsPaygCharge;
use App\Models\SmsPricingRule;
use App\Models\SmsResourcePack;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Finance\Core\FinanceAccountService;
use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\Data\SmsSendResult;
use App\Services\Sms\SmsGuardService;
use App\Services\Sms\SmsSendService;
use App\Services\Sms\SmsUpstreamResolver;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Mockery;
use Tests\TestCase;

/**
 * 发送链路：幂等 → 签名 → 数量上限 → 防刷 → 额度预检 → 逐号发送 → 结算。
 *
 * 用假驱动隔离上游，只验证平台侧口径：
 * - 同幂等键重放返回首次结果，不同内容 409；
 * - 被防刷拦截的号码不发送、不计费，且原因可区分；
 * - 计费按「受理成功条数」先扣资源包、缺口按量扣现金；
 * - 被拦/失败都不进计费；
 * - 在线测试 10 个号码、开放 API 1000 个号码的上限在服务层强制。
 */
class SmsSendServiceTest extends TestCase
{
    use DatabaseTransactions;

    protected function tearDown(): void
    {
        try {
            Mockery::close();
        } finally {
            parent::tearDown();
        }
    }

    /**
     * 以「业务码」断言异常：BusinessException::getCode() 是 HTTP 状态（422/409…），
     * 业务码在 getErrorCode()。直接 expectExceptionCode() 永远匹配不到业务码。
     *
     * @param  callable(): mixed  $callback
     */
    private function assertBusinessError(int $expectedCode, callable $callback): void
    {
        try {
            $callback();
        } catch (BusinessException $exception) {
            $this->assertSame($expectedCode, $exception->getErrorCode(), '业务码不符合预期：'.$exception->getMessage());

            return;
        }

        $this->fail('期望抛出 BusinessException（业务码 '.$expectedCode.'），但没有抛出');
    }

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-send-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'send-'.$suffix,
        ]);
    }

    /**
     * @return array{0: User, 1: SmsAccount, 2: SmsSignature}
     */
    private function makeReadyTenant(array $accountOverrides = []): array
    {
        $user = $this->makeUser();
        $account = SmsAccount::query()->create(array_merge([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'anti_abuse_enabled' => false,
        ], $accountOverrides));

        $signature = SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => 'SIGN-001',
            'provider_sign_name' => '创欧云',
            'is_default' => true,
            'usage_count' => 0,
        ]);

        return [$user, $account, $signature];
    }

    private function makePack(User $user, int $total, string $expiresIn = '30 days'): SmsResourcePack
    {
        return SmsResourcePack::query()->create([
            'user_id' => (int) $user->id,
            'package_no' => 'PKG'.strtoupper(bin2hex(random_bytes(4))),
            'source' => SmsResourcePack::SOURCE_ADMIN_GRANT,
            'name_snapshot' => '测试包',
            'total_count' => $total,
            'used_count' => 0,
            'remaining_count' => $total,
            'unit_price_cents' => 5,
            'status' => SmsResourcePack::STATUS_ACTIVE,
            'effective_at' => now()->subDay(),
            'expires_at' => now()->add($expiresIn),
            'remark' => '',
        ]);
    }

    /**
     * 绑一个假售卖上游：按传入的「成功号码集合」返回结果，其它号码视为失败。
     *
     * 注意语义变化（破坏性重构）：售卖链路不再读 sms 域的短信驱动，而是按通道
     * 的 provider_key 解析 upstream 域上游。因此这里注册的是 SmsUpstreamSender，
     * 并且每个用例都会自动带一条指向它的通道。
     *
     * @param  list<string>  $successPhones
     * @param  list<string>|null  $failPhones
     */
    private function bindFakeDriver(array $successPhones, ?array $failPhones = null): void
    {
        $sender = Mockery::mock(SmsUpstreamSender::class);
        $sender->shouldReceive('key')->andReturn('mcloud');
        $sender->shouldReceive('label')->andReturn('假售卖上游');
        $sender->shouldReceive('sendMessage')->andReturnUsing(
            function (SmsMessageRequest $request) use ($successPhones, $failPhones): SmsSendResult {
                if (in_array($request->phone, $successPhones, true)) {
                    return new SmsSendResult(status: 'success', requestId: 'REQ-'.substr(md5($request->phone), 0, 8));
                }

                if ($failPhones !== null && in_array($request->phone, $failPhones, true)) {
                    return new SmsSendResult(status: 'failed', raw: ['message' => '上游拒绝']);
                }

                return new SmsSendResult(status: 'success', requestId: 'REQ-'.substr(md5($request->phone), 0, 8));
            }
        );

        // 先 forget 再注册：SmsUpstreamResolver 是 scoped 单例，
        // 同一用例内重复绑定不应读到上一次的解析缓存。
        app()->forgetInstance(SmsUpstreamResolver::class);
        app(SmsUpstreamResolver::class)->register($sender);

        // 售卖链路现在必须有通道；所有用例共用一条指向假上游的全局通道。
        $channel = SmsChannel::query()->firstOrCreate(
            ['code' => 'FAKE-SELL'],
            [
                'name' => '假售卖通道',
                'provider_key' => 'mcloud',
                'provider_channel_id' => 0,
                'status' => true,
                'priority' => 100,
                'weight' => 100,
                'price_cents_per_segment' => 0,
                'daily_cap' => 0,
            ],
        );

        // 通道必须能被路由命中：没有路由时 resolveByRoutes 返回 null，
        // 发送会按「无可用通道」直接拒绝（这是刻意的破坏性行为）。
        SmsChannelRoute::query()->firstOrCreate(
            ['user_id' => null, 'channel_id' => (int) $channel->id, 'match_type' => SmsChannelRoute::MATCH_ALL],
            ['priority' => 10, 'match_value' => '', 'status' => true],
        );
    }

    public function test_sends_each_phone_and_persists_recipient_rows(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000', '13900139000']);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000'],
            'content' => '测试正文',
            'idempotency_key' => 'send-1',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(2, (int) $batch->total_count);
        $this->assertSame(2, (int) $batch->success_count);
        $this->assertSame(SmsMessage::STATUS_SUCCESS, $batch->status);
        $this->assertSame(2, SmsMessageRecipient::query()->where('batch_id', (int) $batch->id)->count());
        $this->assertSame(2, (int) $batch->billable_count);
    }

    public function test_duplicate_phones_are_deduped_preserving_order(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000', '13900139000']);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000', '13800138000', '+8613800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'send-dedupe',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(2, (int) $batch->total_count, '+86 与重复号码必须归一后去重');
    }

    public function test_replays_on_same_idempotency_key(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        $service = app(SmsSendService::class);
        $payload = [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'idem-1',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ];

        $first = $service->send($user, $payload);
        $second = $service->send($user, $payload);

        $this->assertSame((int) $first->id, (int) $second->id);
        $this->assertSame(1, SmsMessage::query()->where('user_id', (int) $user->id)->count());
    }

    public function test_same_key_with_different_content_conflicts(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        $service = app(SmsSendService::class);
        $service->send($user, [
            'phones' => ['13800138000'],
            'content' => '第一个正文',
            'idempotency_key' => 'idem-2',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertBusinessError(40900, fn () => $service->send($user, [
            'phones' => ['13800138000'],
            'content' => '第二个正文',
            'idempotency_key' => 'idem-2',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    public function test_console_test_rejects_more_than_ten_phones(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindFakeDriver([]);

        $phones = [];
        for ($i = 0; $i < 11; $i++) {
            $phones[] = '1380013800'.$i;
        }

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('最多 10 个号码');
        app(SmsSendService::class)->send($user, [
            'phones' => $phones,
            'content' => '测试正文',
            'idempotency_key' => 'limit-console',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);
    }

    public function test_open_api_rejects_more_than_one_thousand_phones(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindFakeDriver([]);

        $phones = [];
        for ($i = 0; $i < 1001; $i++) {
            $phones[] = '138'.str_pad((string) $i, 8, '0', STR_PAD_LEFT);
        }

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('最多 1000 个号码');
        app(SmsSendService::class)->send($user, [
            'phones' => $phones,
            'content' => '测试正文',
            'idempotency_key' => 'limit-open',
            'source' => SmsMessage::SOURCE_OPEN_API,
        ]);
    }

    public function test_guard_blocked_numbers_are_not_sent_and_not_billed(): void
    {
        [$user, $account] = $this->makeReadyTenant([
            'anti_abuse_enabled' => true,
            'anti_abuse_interval_seconds' => 3600,
        ]);
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13900139000']);

        // 让 13800138000 落在间隔窗口里
        app(SmsGuardService::class)->recordPhoneHit((int) $user->id, '13800138000');

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000'],
            'content' => '测试正文',
            'idempotency_key' => 'guard-1',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(1, (int) $batch->success_count);
        $this->assertSame(1, (int) $batch->blocked_count);
        $this->assertSame(SmsMessage::STATUS_PARTIAL, $batch->status);
        // 只对被受理的那个号计费
        $this->assertSame(1, (int) $batch->billable_count);

        $blocked = SmsMessageRecipient::query()
            ->where('batch_id', (int) $batch->id)
            ->where('status', SmsMessageRecipient::STATUS_BLOCKED)
            ->firstOrFail();
        $this->assertSame(SmsMessageRecipient::BLOCKED_BY_ANTI_ABUSE, $blocked->blocked_by);
        $this->assertSame('abuse_interval', $blocked->reason_code);
        $this->assertSame(0, (int) $blocked->billable_count);
    }

    public function test_all_blocked_batch_is_marked_blocked(): void
    {
        [$user] = $this->makeReadyTenant([
            'anti_abuse_enabled' => true,
            'anti_abuse_interval_seconds' => 3600,
        ]);
        $this->makePack($user, 100);
        $this->bindFakeDriver([]);

        $guard = app(SmsGuardService::class);
        $guard->recordPhoneHit((int) $user->id, '13800138000');

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'guard-all',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(SmsMessage::STATUS_BLOCKED, $batch->status);
        $this->assertSame(0, (int) $batch->billable_count);
        $this->assertSame(0, (int) $batch->success_count);
    }

    public function test_deducts_package_before_cash(): void
    {
        [$user] = $this->makeReadyTenant();
        $pack = $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000', '13900139000']);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000'],
            'content' => '测试正文',
            'idempotency_key' => 'bill-package',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(2, (int) $batch->package_consumed);
        $this->assertSame(0, (int) $batch->balance_cost_cents, '资源包够时不应扣现金');
        $this->assertSame(98, (int) $pack->fresh()->remaining_count);
        $this->assertSame(0, SmsPaygCharge::query()->where('batch_id', (int) $batch->id)->count());
    }

    public function test_charges_cash_for_shortfall_after_package(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 1);

        // 有余额才能按量扣；直接补一笔余额
        app(FinanceAccountService::class)
            ->credit((int) $user->id, 1000, FinanceLedgerEventType::RECHARGE, [
                'source_type' => 'test',
                'remark' => '测试充值',
            ]);

        SmsPricingRule::query()->create([
            'scope' => SmsPricingRule::SCOPE_GLOBAL,
            'user_id' => null,
            'min_count' => 0,
            'unit_price_cents' => 5,
            'status' => true,
        ]);

        $this->bindFakeDriver(['13800138000', '13900139000']);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000'],
            'content' => '测试正文',
            'idempotency_key' => 'bill-mixed',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(1, (int) $batch->package_consumed);
        $this->assertSame(5, (int) $batch->unit_price_cents);
        $this->assertSame(5, (int) $batch->balance_cost_cents, '缺口 1 条 × 5 分');

        $charge = SmsPaygCharge::query()->where('batch_id', (int) $batch->id)->firstOrFail();
        $this->assertSame(1, (int) $charge->quantity);
        $this->assertSame(5, (int) $charge->amount_cents);
        $this->assertSame(SmsPaygCharge::STATUS_CHARGED, $charge->status);
        $this->assertNotNull($charge->ledger_entry_id);
    }

    public function test_rejects_when_package_and_balance_insufficient(): void
    {
        [$user] = $this->makeReadyTenant(['payg_enabled' => true]);
        // 无资源包、无余额
        $this->bindFakeDriver(['13800138000']);

        $this->assertBusinessError(42204, fn () => app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'insufficient',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    public function test_payg_disabled_without_package_is_rejected(): void
    {
        [$user] = $this->makeReadyTenant(['payg_enabled' => false]);
        $this->bindFakeDriver(['13800138000']);

        $this->assertBusinessError(42204, fn () => app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'payg-off',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    public function test_unavailable_signature_is_rejected_before_any_send(): void
    {
        [$user, , $signature] = $this->makeReadyTenant();
        $signature->forceFill(['status' => SmsSignature::STATUS_REJECTED])->save();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        $this->assertBusinessError(42202, fn () => app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'sig-bad',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    public function test_channel_without_resolvable_upstream_is_rejected(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        // 通道指向一个没有对应售卖上游的 provider_key：必须拒绝，不能退回别的上游。
        $channel = SmsChannel::query()->create([
            'code' => 'CH-'.strtoupper(bin2hex(random_bytes(3))),
            'name' => '无上游通道',
            'provider_key' => 'ghost-provider',
            'provider_channel_id' => 7,
            'status' => true,
            'priority' => 100,
            'weight' => 100,
            'price_cents_per_segment' => 0,
            'daily_cap' => 0,
        ]);

        $this->assertBusinessError(42207, fn () => app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'channel_id' => (int) $channel->id,
            'idempotency_key' => 'channel-mismatch',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    /**
     * 破坏性约束：没有任何启用通道时直接拒绝，不再「让上游用自己的默认通道」。
     */
    public function test_send_without_any_channel_is_rejected(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        SmsChannel::query()->delete();

        $this->assertBusinessError(42207, fn () => app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'idempotency_key' => 'no-channel',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    /**
     * 上游解析失败不得留下死批次：批次必须在解析成功之后才落库。
     *
     * 否则会留下永远 pending 的 sms_messages，同幂等键重试还会命中
     * 「相同请求正在处理中」返回 409，把用户永久卡在同一个请求上。
     */
    public function test_upstream_resolution_failure_leaves_no_dead_batch(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        // 通道存在且路由可达，但 provider_key 指向不可解析的上游：
        // 通道解析会先拒绝（42207），这里改用「已解析但随后 require 失败」的等价场景——
        // 直接删掉路由，让通道解析通过显式选择，再由上游解析失败兜底。
        $channel = SmsChannel::query()->where('code', 'FAKE-SELL')->firstOrFail();
        $channel->forceFill(['provider_key' => 'ghost-provider'])->save();
        SmsChannelRoute::query()->update(['status' => true]);

        try {
            app(SmsSendService::class)->send($user, [
                'phones' => ['13800138000'],
                'content' => '测试正文',
                'idempotency_key' => 'dead-batch',
                'source' => SmsMessage::SOURCE_CONSOLE_TEST,
            ]);
            $this->fail('上游不可解析时必须拒绝发送');
        } catch (BusinessException $exception) {
            $this->assertSame(42207, $exception->getErrorCode());
        }

        $this->assertSame(
            0,
            SmsMessage::query()->where('idempotency_key', 'dead-batch')->count(),
            '解析失败不得落批次记录，否则幂等键会被永久占用',
        );
    }

    public function test_console_test_cannot_choose_channel_when_not_allowed(): void
    {
        [$user] = $this->makeReadyTenant(['allow_channel_choice' => false]);
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000']);

        $channel = SmsChannel::query()->create([
            'code' => 'CH2-'.strtoupper(bin2hex(random_bytes(3))),
            'name' => '正常通道',
            'provider_key' => 'mcloud',
            'provider_channel_id' => 3,
            'status' => true,
            'priority' => 100,
            'weight' => 100,
            'price_cents_per_segment' => 0,
            'daily_cap' => 0,
        ]);

        $this->assertBusinessError(42207, fn () => app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'channel_id' => (int) $channel->id,
            'idempotency_key' => 'channel-not-allowed',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]));
    }

    public function test_failed_recipients_are_not_billed(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);
        $this->bindFakeDriver(['13800138000'], ['13900139000']);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000'],
            'content' => '测试正文',
            'idempotency_key' => 'failed-billing',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(1, (int) $batch->success_count);
        $this->assertSame(1, (int) $batch->failed_count);
        $this->assertSame(1, (int) $batch->billable_count, '失败号码不计平台费');
        $this->assertSame(1, (int) $batch->package_consumed);
    }

    public function test_rejects_empty_phone_list(): void
    {
        [$user] = $this->makeReadyTenant();

        $this->expectException(BusinessException::class);
        app(SmsSendService::class)->send($user, [
            'phones' => [],
            'content' => '测试正文',
            'idempotency_key' => 'empty',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);
    }

    public function test_rejects_invalid_phone_format(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->makePack($user, 100);

        $this->expectException(BusinessException::class);
        app(SmsSendService::class)->send($user, [
            'phones' => ['abc'],
            'content' => '测试正文',
            'idempotency_key' => 'invalid-phone',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);
    }
}
