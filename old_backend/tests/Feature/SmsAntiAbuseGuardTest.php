<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Models\SmsAccount;
use App\Models\SmsGuardEvent;
use App\Models\SmsMessageRecipient;
use App\Models\User;
use App\Services\Sms\SmsGuardService;
use App\Support\Cache\VolatileStore;
use Illuminate\Cache\ArrayStore;
use Illuminate\Cache\RedisStore;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\RateLimiter;
use Tests\TestCase;

/**
 * 防刷设置（拦截型）：四条规则各自独立、命中即拦、拦截原因可解释。
 *
 * 关键语义（与智能检查严格区分）：
 * - 本服务在发送**前置**同步执行，命中即不发送、不计费；
 * - 四类原因码必须可区分（间隔/小时/天/账号日上限），用户端与客服靠它解释；
 * - 账号级上限是整批拒绝（不是逐号），因为它是「今天这条账号还能不能发」的判定。
 */
class SmsAntiAbuseGuardTest extends TestCase
{
    use DatabaseTransactions;

    private function makeAccount(array $overrides = []): array
    {
        $suffix = bin2hex(random_bytes(4));

        $user = User::query()->create([
            'email' => 'sms-guard-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'guard-'.$suffix,
        ]);

        $account = SmsAccount::query()->create(array_merge([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'anti_abuse_enabled' => true,
            'anti_abuse_interval_seconds' => 30,
            'anti_abuse_phone_hour_limit' => 5,
            'anti_abuse_phone_day_limit' => 10,
            'anti_abuse_account_day_limit' => 0,
        ], $overrides));

        return [$user, $account];
    }

    private function clearBuckets(): void
    {
        app(RateLimiter::class)->clear('sms-guard');
    }

    public function test_first_send_passes_all_rules(): void
    {
        [$user, $account] = $this->makeAccount();

        $result = app(SmsGuardService::class)->checkPhone((int) $user->id, $account, '13800138000');

        $this->assertTrue($result['allowed']);
        $this->assertSame('', $result['reason_code']);
    }

    public function test_interval_rule_blocks_second_send_within_window(): void
    {
        [$user, $account] = $this->makeAccount(['anti_abuse_interval_seconds' => 30]);
        $service = app(SmsGuardService::class);

        $this->assertTrue($service->checkPhone((int) $user->id, $account, '13800138000')['allowed']);

        // 记录一次成功发送（成功后才会占用间隔窗口）
        $service->recordPhoneHit((int) $user->id, '13800138000');

        $blocked = $service->checkPhone((int) $user->id, $account, '13800138000');
        $this->assertFalse($blocked['allowed']);
        $this->assertSame(SmsGuardEvent::RULE_INTERVAL, $blocked['reason_code']);
        $this->assertSame(30, $blocked['limit_value']);
    }

    public function test_interval_rule_does_not_affect_other_numbers(): void
    {
        [$user, $account] = $this->makeAccount();
        $service = app(SmsGuardService::class);
        $service->recordPhoneHit((int) $user->id, '13800138000');

        $this->assertTrue($service->checkPhone((int) $user->id, $account, '13900139000')['allowed']);
    }

    public function test_hour_limit_blocks_after_threshold(): void
    {
        [$user, $account] = $this->makeAccount([
            'anti_abuse_interval_seconds' => 0, // 关掉间隔，只测小时上限
            'anti_abuse_phone_hour_limit' => 2,
        ]);
        $service = app(SmsGuardService::class);

        $service->recordPhoneHit((int) $user->id, '13800138000');
        $service->recordPhoneHit((int) $user->id, '13800138000');

        $blocked = $service->checkPhone((int) $user->id, $account, '13800138000');
        $this->assertFalse($blocked['allowed']);
        $this->assertSame(SmsGuardEvent::RULE_PHONE_HOUR, $blocked['reason_code']);
        $this->assertSame(2, $blocked['limit_value']);
    }

    public function test_day_limit_blocks_after_threshold(): void
    {
        [$user, $account] = $this->makeAccount([
            'anti_abuse_interval_seconds' => 0,
            'anti_abuse_phone_hour_limit' => 0,
            'anti_abuse_phone_day_limit' => 3,
        ]);
        $service = app(SmsGuardService::class);

        for ($i = 0; $i < 3; $i++) {
            $service->recordPhoneHit((int) $user->id, '13800138000');
        }

        $blocked = $service->checkPhone((int) $user->id, $account, '13800138000');
        $this->assertFalse($blocked['allowed']);
        $this->assertSame(SmsGuardEvent::RULE_PHONE_DAY, $blocked['reason_code']);
    }

    public function test_zero_limit_means_unlimited(): void
    {
        [$user, $account] = $this->makeAccount([
            'anti_abuse_interval_seconds' => 0,
            'anti_abuse_phone_hour_limit' => 0,
            'anti_abuse_phone_day_limit' => 0,
        ]);
        $service = app(SmsGuardService::class);

        for ($i = 0; $i < 20; $i++) {
            $service->recordPhoneHit((int) $user->id, '13800138000');
        }

        $this->assertTrue($service->checkPhone((int) $user->id, $account, '13800138000')['allowed']);
    }

    public function test_disabled_guard_allows_everything(): void
    {
        [$user, $account] = $this->makeAccount([
            'anti_abuse_enabled' => false,
            'anti_abuse_interval_seconds' => 3600,
        ]);
        $service = app(SmsGuardService::class);
        $service->recordPhoneHit((int) $user->id, '13800138000');

        $this->assertTrue($service->checkPhone((int) $user->id, $account, '13800138000')['allowed']);
    }

    public function test_account_day_limit_rejects_whole_batch(): void
    {
        [$user, $account] = $this->makeAccount(['anti_abuse_account_day_limit' => 100]);

        // 已用满当日额度
        $service = app(SmsGuardService::class);
        $service->recordAccountHits((int) $user->id, 100);

        $result = $service->checkAccountDaily((int) $user->id, $account, 5);

        $this->assertFalse($result['allowed']);
        $this->assertSame(SmsGuardEvent::RULE_ACCOUNT_DAY, $result['reason_code']);
        $this->assertSame(100, $result['limit_value']);
    }

    public function test_account_day_limit_allows_when_remaining_quota_sufficient(): void
    {
        [$user, $account] = $this->makeAccount(['anti_abuse_account_day_limit' => 100]);
        $service = app(SmsGuardService::class);
        $service->recordAccountHits((int) $user->id, 90);

        $this->assertTrue($service->checkAccountDaily((int) $user->id, $account, 5)['allowed']);
        // 超出剩余额度的整批要拒绝
        $this->assertFalse($service->checkAccountDaily((int) $user->id, $account, 20)['allowed']);
    }

    public function test_records_guard_event_with_explainable_fields(): void
    {
        [$user, $account] = $this->makeAccount([
            'anti_abuse_interval_seconds' => 0,
            'anti_abuse_phone_hour_limit' => 1,
        ]);
        $service = app(SmsGuardService::class);
        $service->recordPhoneHit((int) $user->id, '13800138000');

        $service->checkPhone((int) $user->id, $account, '13800138000');

        $event = SmsGuardEvent::query()->where('user_id', (int) $user->id)->latest('id')->first();
        $this->assertNotNull($event);
        $this->assertSame(SmsGuardEvent::RULE_PHONE_HOUR, $event->rule_code);
        $this->assertSame(SmsGuardEvent::SCOPE_PHONE, $event->scope);
        $this->assertSame(1, (int) $event->limit_value);
        $this->assertSame('138****8000', $event->recipient_masked);
        $this->assertSame(64, strlen((string) $event->recipient_hash));
        $this->assertStringNotContainsString('13800138000', (string) $event->recipient_hash);
    }

    public function test_reason_text_is_user_facing_chinese(): void
    {
        $labels = SmsGuardService::ruleLabels();

        foreach ([
            SmsGuardEvent::RULE_INTERVAL,
            SmsGuardEvent::RULE_PHONE_HOUR,
            SmsGuardEvent::RULE_PHONE_DAY,
            SmsGuardEvent::RULE_ACCOUNT_DAY,
        ] as $code) {
            $this->assertArrayHasKey($code, $labels);
            $this->assertMatchesRegularExpression('/[\x{4e00}-\x{9fa5}]/u', $labels[$code], "{$code} 缺少中文文案");
        }
    }

    public function test_number_normalization_makes_equivalent_inputs_share_bucket(): void
    {
        [$user, $account] = $this->makeAccount();
        $service = app(SmsGuardService::class);

        $service->recordPhoneHit((int) $user->id, '+8613800138000');

        $blocked = $service->checkPhone((int) $user->id, $account, '13800138000');
        $this->assertFalse($blocked['allowed'], '+86 前缀与不带前缀必须命中同一个计数桶');
    }

    /**
     * 账号日额度只能被累加一次：recordPhoneHit 曾同时累加 account_day，
     * 与 recordAccountHits 叠加后一个 10 条批次会把账号计数抬到 20，
     * 配置 100 的租户在发出 50 条后就被整批拒绝。
     */
    public function test_phone_hits_do_not_double_count_account_day_quota(): void
    {
        [$user, $account] = $this->makeAccount(['anti_abuse_account_day_limit' => 10]);
        $service = app(SmsGuardService::class);
        $userId = (int) $user->id;

        // 模拟 3 条成功发送：逐号占用 + 账单单次批量占用（SmsSendService::settle 的真实调用顺序）
        foreach (['13800138001', '13800138002', '13800138003'] as $phone) {
            $service->recordPhoneHit($userId, $phone);
        }
        $service->recordAccountHits($userId, 3);

        // 已用 3 条（不是 6 条）：再发 7 条刚好用满 10，第 8 条才被拒。
        // checkAccountDaily 通过时 current_value 恒为 0（allow() 不填该字段），
        // 因此用被拒分支上的 current_value 反查真实计数。
        $allowed = $service->checkAccountDaily($userId, $account, 7);
        $this->assertTrue($allowed['allowed'], '账号计数被翻倍时这里会被误拒（3+3+7=13 > 10）');

        $rejected = $service->checkAccountDaily($userId, $account, 8);
        $this->assertFalse($rejected['allowed']);
        $this->assertSame(3, (int) $rejected['current_value'], '账号日计数被重复累加');
    }

    /**
     * 计数桶必须自带过期时间。裸 INCRBY 不设 TTL 会让窗口计数永久累积：
     * 号码/账号触顶一次之后再也发不出去，且 countInWindow 读到 >0 就不再回落数据库。
     */
    public function test_window_counters_carry_expiry(): void
    {
        [$user] = $this->makeAccount();
        $service = app(SmsGuardService::class);
        $userId = (int) $user->id;

        $service->recordPhoneHit($userId, '13800138009');
        $service->recordAccountHits($userId, 1);

        $repository = VolatileStore::store();
        $store = $repository->getStore();
        $hash = SmsMessageRecipient::hashPhone('13800138009');
        $keys = [
            'sms-guard:'.$userId.':hour:'.$hash,
            'sms-guard:'.$userId.':day:'.$hash,
            'sms-guard:'.$userId.':account_day:all',
        ];

        if ($store instanceof RedisStore) {
            $connection = $store->connection();
            $prefix = (string) $store->getPrefix();

            foreach ($keys as $key) {
                // ttl = -1 表示键存在但永不过期（裸 increment 的默认行为）
                $this->assertGreaterThan(0, (int) $connection->ttl($prefix.$key), "{$key} 缺少过期时间");
            }

            return;
        }

        if (! $store instanceof ArrayStore) {
            $this->markTestSkipped('仅 RedisStore / ArrayStore 能直接读取键 TTL');
        }

        // ArrayStore 仅在测试环境作为 volatile 库的替身（tests/TestCase::swapVolatileCacheStoreToArray）。
        // 条目形如 [key => ['value' => .., 'expiresAt' => 时间戳]]；expiresAt 为 0 表示永不过期。
        $storage = (function (): array {
            return $this->storage;
        })->call($store);

        foreach ($keys as $key) {
            $this->assertArrayHasKey($key, $storage, "{$key} 未写入");
            $this->assertGreaterThan(0, (float) ($storage[$key]['expiresAt'] ?? 0), "{$key} 缺少过期时间");
        }
    }
}
