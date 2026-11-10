<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Models\User;
use App\Services\Messaging\MessageDispatcher;
use App\Services\System\NotificationService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use ReflectionMethod;
use Tests\TestCase;

/**
 * 登录/安全提醒的邮件方法需要补发场景短信（只发 SMS，不重复发邮件）。
 */
class NotificationServiceSceneSmsTest extends TestCase
{
    use DatabaseTransactions;

    public function test_login_alert_sms_uses_user_mobile_and_sms_only_channel(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $service = app(NotificationService::class);
        $method = new ReflectionMethod($service, 'sendSceneSms');
        $method->setAccessible(true);
        $method->invoke($service, $user->email, 'login_alert', '100003', [
            'display_name' => '测试用户',
            'login_at' => '2026-04-01 14:30:00',
            'ip' => '203.0.113.25',
        ]);

        $this->assertSame('login_alert', $received[1] ?? null);
        $this->assertSame('100003', $received[7] ?? null);
        $this->assertSame(['sms'], $received[8] ?? null);
        $recipient = $received[4][0] ?? [];
        $this->assertSame($user->email, $recipient['email'] ?? null);
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
    }

    public function test_scene_sms_is_skipped_without_user_phone(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => '']);

        $this->mock(MessageDispatcher::class, function ($mock): void {
            $mock->shouldNotReceive('sendNow');
        });

        $service = app(NotificationService::class);
        $method = new ReflectionMethod($service, 'sendSceneSms');
        $method->setAccessible(true);
        $method->invoke($service, $user->email, 'security_changed', '100004', [
            'display_name' => '测试用户',
            'changed_at' => '2026-04-01 14:30:00',
        ]);
    }

    private function uniquePhone(): string
    {
        return '13'.str_pad((string) random_int(0, 999999999), 9, '0', STR_PAD_LEFT);
    }
}
