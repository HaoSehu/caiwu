<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Jobs\SendTemplateEmailJob;
use App\Jobs\SendTicketNotificationEmailJob;
use App\Models\User;
use App\Services\Messaging\MessageDispatcher;
use App\Services\System\NotificationService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 邮件任务同时承载场景短信：客户受众必须把手机号与账号 ID 传给调度器，
 * 否则场景短信渠道开启也不会生成 SMS 投递目标。
 */
class EmailJobSmsRecipientTest extends TestCase
{
    use DatabaseTransactions;

    public function test_ticket_job_passes_customer_mobile_and_account_id(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $dispatcher = $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $job = new SendTicketNotificationEmailJob(
            $user->email,
            '100023',
            ['display_name' => '测试用户'],
            ['ticket_id' => 99, 'recipient_user_id' => (int) $user->id],
        );

        $job->handle($dispatcher);

        $this->assertSame('ticket_opened', $received[1] ?? null);
        $this->assertSame('ticket', $received[2] ?? null);
        $this->assertSame(99, $received[3] ?? null);
        $recipient = $received[4][0] ?? [];
        $this->assertSame($user->email, $recipient['email'] ?? null);
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
        $this->assertSame('email:'.$user->email, $recipient['target_key'] ?? null);
    }

    public function test_ticket_job_resolves_mobile_by_email_when_context_has_no_user_id(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $dispatcher = $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $job = new SendTicketNotificationEmailJob(
            $user->email,
            '100023',
            ['display_name' => '测试用户'],
            ['ticket_id' => 100],
        );

        $job->handle($dispatcher);

        $recipient = $received[4][0] ?? [];
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
    }

    public function test_template_email_job_passes_customer_mobile_and_account_id(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $dispatcher = $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $notificationService = $this->mock(NotificationService::class);

        $job = new SendTemplateEmailJob($user->email, '100002', ['display_name' => '测试用户']);
        $job->handle($notificationService, $dispatcher);

        $this->assertSame('registration_success', $received[1] ?? null);
        $recipient = $received[4][0] ?? [];
        $this->assertSame($user->email, $recipient['email'] ?? null);
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
        $this->assertSame('email:'.$user->email, $recipient['target_key'] ?? null);
    }

    public function test_real_name_approved_job_maps_scene_and_mobile(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $dispatcher = $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $notificationService = $this->mock(NotificationService::class);

        $job = new SendTemplateEmailJob($user->email, '100044', [
            'display_name' => '测试用户',
            'username' => 'tester',
        ]);
        $job->handle($notificationService, $dispatcher);

        $this->assertSame('real_name_approved', $received[1] ?? null);
        $recipient = $received[4][0] ?? [];
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
    }

    public function test_real_name_approved_job_sends_sms_without_email(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $dispatcher = $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $notificationService = $this->mock(NotificationService::class);

        $job = new SendTemplateEmailJob(
            '',
            '100044',
            ['display_name' => '测试用户', 'username' => 'tester'],
            $user->phone,
            (int) $user->id,
        );
        $job->handle($notificationService, $dispatcher);

        $this->assertSame('real_name_approved', $received[1] ?? null);
        $recipient = $received[4][0] ?? [];
        $this->assertSame('', $recipient['email'] ?? null);
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
        $this->assertSame('user:'.$user->id, $recipient['target_key'] ?? null);
    }

    public function test_account_bound_job_maps_scene_and_sms_without_email(): void
    {
        /** @var User $user */
        $user = User::factory()->create(['phone' => $this->uniquePhone()]);
        $received = [];

        $dispatcher = $this->mock(MessageDispatcher::class, function ($mock) use (&$received): void {
            $mock->shouldReceive('sendNow')->andReturnUsing(function (...$args) use (&$received): bool {
                $received = $args;

                return true;
            });
        });

        $notificationService = $this->mock(NotificationService::class);

        $job = new SendTemplateEmailJob(
            '',
            '100048',
            ['display_name' => '测试用户'],
            $user->phone,
            (int) $user->id,
        );
        $job->handle($notificationService, $dispatcher);

        $this->assertSame('account_bound', $received[1] ?? null);
        $recipient = $received[4][0] ?? [];
        $this->assertSame($user->phone, $recipient['mobile'] ?? null);
        $this->assertSame((int) $user->id, (int) ($recipient['account_id'] ?? 0));
    }

    private function uniquePhone(): string
    {
        return '13'.str_pad((string) random_int(0, 999999999), 9, '0', STR_PAD_LEFT);
    }
}
