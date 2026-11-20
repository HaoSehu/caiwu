<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Models\SmsAccount;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsGuardEvent;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\User;
use App\Models\UserNotification;
use App\Services\Notification\UserNotificationService;
use App\Services\Sms\SmsAnomalyService;
use App\Services\System\NotificationService;
use App\Services\System\OperationLogService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 智能检查（告警型）：只记录 + 只发邮件，**绝不改变发送结果**。
 *
 * 本测试刻意不涉及任何发送链路：SmsAnomalyService 的输入是已落库的批次，
 * 输出只有 sms_anomaly_events 与一封邮件。若将来有人在发送链路里调用它，
 * 这里的用例不会发现——所以类注释与代码评审是第二道防线（见设计文档 §9）。
 */
class SmsAnomalyCheckTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-anom-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'anom-'.$suffix,
        ]);
    }

    private function makeAccount(User $user, array $overrides = []): SmsAccount
    {
        return SmsAccount::query()->create(array_merge([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'smart_check_enabled' => true,
            'observation_until' => now()->addDays(7),
            'notify_email' => 'alert@example.test',
        ], $overrides));
    }

    /**
     * 造一批已发送成功的批次：条数与去重号码数可控。
     */
    private function makeBatch(User $user, int $successCount, int $distinctPhones, string $createdAt = 'now'): SmsMessage
    {
        $batch = SmsMessage::query()->create([
            'user_id' => (int) $user->id,
            'source' => SmsMessage::SOURCE_OPEN_API,
            'idempotency_key' => 'anom-'.bin2hex(random_bytes(4)),
            'content_rendered' => '正文',
            'total_count' => $successCount,
            'success_count' => $successCount,
            'billable_count' => $successCount,
            'consumed_count' => $successCount,
            'status' => SmsMessage::STATUS_SUCCESS,
            'settlement_status' => SmsMessage::SETTLEMENT_SETTLED,
            'created_at' => $createdAt === 'now' ? now() : now()->parse($createdAt),
            'finished_at' => now(),
        ]);

        for ($i = 0; $i < $distinctPhones; $i++) {
            SmsMessageRecipient::query()->create([
                'batch_id' => (int) $batch->id,
                'message_id' => (string) $batch->message_id,
                'seq' => $i + 1,
                'recipient' => '1380013'.str_pad((string) $i, 4, '0', STR_PAD_LEFT),
                'status' => SmsMessageRecipient::STATUS_SUCCESS,
                'billable_count' => 1,
                'created_at' => now(),
            ]);
        }

        return $batch;
    }

    public function test_disabled_check_produces_no_events(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, ['smart_check_enabled' => false]);
        $this->makeBatch($user, 500, 500);

        $created = app(SmsAnomalyService::class)->evaluate($account);

        $this->assertSame(0, $created);
        $this->assertSame(0, SmsAnomalyEvent::query()->where('user_id', (int) $user->id)->count());
    }

    public function test_observation_window_suppresses_alerts_but_still_records(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, ['observation_until' => now()->addDays(3)]);
        $this->makeBatch($user, 500, 500);

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()->where('user_id', (int) $user->id)->latest('id')->first();
        $this->assertNotNull($event, '观察期内也要留记录，供运营判断是否该缩短观察期');
        $this->assertSame(SmsAnomalyEvent::STATUS_SUPPRESSED, $event->status);
    }

    public function test_hourly_surge_triggers_when_threshold_exceeded(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
            'smart_check_overrides_json' => [
                'hourly_surge' => ['threshold' => 100, 'multiplier' => 3],
            ],
        ]);
        $this->makeBatch($user, 500, 500);

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_HOURLY_SURGE)
            ->first();

        $this->assertNotNull($event, '本小时 500 条 ≥ 阈值 100，应触发突增告警');
        $this->assertSame(500, (int) $event->metric_value);
        $this->assertSame(100, (int) $event->threshold);
        $this->assertContains($event->status, [
            SmsAnomalyEvent::STATUS_TRIGGERED,
            SmsAnomalyEvent::STATUS_ALERTED,
            SmsAnomalyEvent::STATUS_NO_CHANNEL,
        ]);
    }

    public function test_recipient_surge_triggers_on_distinct_recipient_count(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
            'smart_check_overrides_json' => [
                'recipient_surge' => ['threshold' => 50, 'multiplier' => 3],
            ],
        ]);
        $this->makeBatch($user, 200, 200);

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_RECIPIENT_SURGE)
            ->first();

        $this->assertNotNull($event);
        $this->assertSame(200, (int) $event->metric_value);
    }

    public function test_phone_frequency_triggers_when_single_number_exceeds(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
        ]);

        // 同一号码 8 次成功（默认阈值 4）：必须挂在真实批次上，服务按 batch_id 收敛租户
        $batch = $this->makeBatch($user, 8, 1);
        for ($i = 0; $i < 8; $i++) {
            SmsMessageRecipient::query()->create([
                'batch_id' => (int) $batch->id,
                'message_id' => (string) $batch->message_id,
                'seq' => $i + 1,
                'recipient' => '13800138000',
                'status' => SmsMessageRecipient::STATUS_SUCCESS,
                'billable_count' => 1,
                'created_at' => now(),
            ]);
        }

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_PHONE_FREQUENCY)
            ->first();

        $this->assertNotNull($event);
        $this->assertGreaterThanOrEqual(8, (int) $event->metric_value);
    }

    public function test_quota_blocked_triggers_on_guard_events(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, ['observation_until' => now()->subDay()]);

        SmsGuardEvent::query()->create([
            'user_id' => (int) $user->id,
            'scope' => SmsGuardEvent::SCOPE_ACCOUNT,
            'rule_code' => SmsGuardEvent::RULE_ACCOUNT_DAY,
            'recipient_hash' => '',
            'recipient_masked' => '',
            'limit_value' => 100,
            'current_value' => 120,
            'hit_at' => now(),
        ]);

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_QUOTA_BLOCKED)
            ->first();

        $this->assertNotNull($event, '命中过额度拦截就必须告警，这条规则的数据源是防刷事件');
    }

    public function test_same_window_is_deduplicated(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
            'smart_check_overrides_json' => [
                'hourly_surge' => ['threshold' => 10, 'multiplier' => 1],
            ],
        ]);
        $this->makeBatch($user, 100, 100);

        $service = app(SmsAnomalyService::class);
        $service->evaluate($account);
        $service->evaluate($account);
        $service->evaluate($account);

        $count = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_HOURLY_SURGE)
            ->count();

        $this->assertSame(1, $count, '同一窗口重复判定必须幂等（唯一键兜底）');
    }

    /**
     * 无邮箱时：站内信仍要送达（站内信不依赖邮箱），邮件通道为空。
     *
     * 状态口径：只要有任一渠道送达就是 alerted；no_channel 只在
     * 「站内信写不进 + 无邮箱」的极端情况下出现。
     */
    public function test_no_email_still_delivers_inbox_but_sends_no_mail(): void
    {
        $user = $this->makeUser();
        $user->forceFill(['email' => null])->save();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
            'notify_email' => '',
            'smart_check_overrides_json' => [
                'hourly_surge' => ['threshold' => 10, 'multiplier' => 1],
            ],
        ]);
        $this->makeBatch($user, 100, 100);

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_HOURLY_SURGE)
            ->first();

        $this->assertNotNull($event);
        $this->assertSame(SmsAnomalyEvent::STATUS_ALERTED, $event->status, '站内信送达即算已告知');
        $this->assertNull($event->email_sent_at, '没有邮箱就不该有邮件发送时间');
        $this->assertFalse((bool) ($event->detail_json['email_delivered'] ?? false));
        $this->assertTrue((bool) ($event->detail_json['inbox_delivered'] ?? false));
    }

    /**
     * 站内信与邮件都送不出去时才是 no_channel。
     */
    public function test_no_channel_when_inbox_write_fails_and_no_email(): void
    {
        $user = $this->makeUser();
        $user->forceFill(['email' => null])->save();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
            'notify_email' => '',
            'smart_check_overrides_json' => [
                'hourly_surge' => ['threshold' => 10, 'multiplier' => 1],
            ],
        ]);
        $this->makeBatch($user, 100, 100);

        // 让站内信写入返回 null（表格不可用/被忽略），模拟完全没有触达渠道。
        // 用匿名子类而不是 Mockery：Mockery 对已加载类生成的是别名代理，
        // 放进构造器类型提示会 TypeError；匿名子类与真实类型完全兼容。
        $silentInbox = new class extends UserNotificationService
        {
            public function create(
                int $userId,
                string $type,
                string $title,
                ?string $content = null,
                ?string $link = null,
                array $data = [],
                bool $marketing = false,
            ): ?UserNotification {
                return null;
            }
        };

        app()->instance(UserNotificationService::class, $silentInbox);
        app()->forgetInstance(SmsAnomalyService::class);
        app()->bind(SmsAnomalyService::class, fn ($app) => new SmsAnomalyService(
            $app->make(UserNotificationService::class),
            $app->make(NotificationService::class),
            $app->make(OperationLogService::class),
        ));

        app(SmsAnomalyService::class)->evaluate($account);

        $event = SmsAnomalyEvent::query()
            ->where('user_id', (int) $user->id)
            ->where('rule_code', SmsAnomalyEvent::RULE_HOURLY_SURGE)
            ->first();

        $this->assertNotNull($event);
        $this->assertSame(SmsAnomalyEvent::STATUS_NO_CHANNEL, $event->status);
    }

    public function test_evaluate_never_touches_send_results(): void
    {
        $user = $this->makeUser();
        $account = $this->makeAccount($user, [
            'observation_until' => now()->subDay(),
            'smart_check_overrides_json' => [
                'hourly_surge' => ['threshold' => 1, 'multiplier' => 1],
            ],
        ]);
        $batch = $this->makeBatch($user, 100, 100);
        $before = $batch->fresh()->toArray();

        app(SmsAnomalyService::class)->evaluate($account);

        // 智能检查不得改写批次任何字段（尤其是 status/settlement）
        $after = $batch->fresh()->toArray();
        $this->assertSame($before['status'], $after['status']);
        $this->assertSame($before['billable_count'], $after['billable_count']);
        $this->assertSame($before['settlement_status'], $after['settlement_status']);
    }
}
