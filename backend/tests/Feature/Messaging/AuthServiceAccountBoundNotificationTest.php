<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Jobs\SendTemplateEmailJob;
use App\Models\User;
use App\Services\Auth\AuthService;
use App\Services\Notification\UserNotificationService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\Queue;
use ReflectionMethod;
use Tests\TestCase;

/**
 * 首次绑定手机号/邮箱应调用 account_bound 场景（邮件/短信/站内），
 * 且邮件/短信通过队列任务发送，不阻塞绑定接口。
 */
class AuthServiceAccountBoundNotificationTest extends TestCase
{
    use DatabaseTransactions;

    public function test_account_bound_alert_dispatches_queued_job_with_mobile(): void
    {
        /** @var User $user */
        $user = User::factory()->create([
            'phone' => '13'.str_pad((string) random_int(0, 999999999), 9, '0', STR_PAD_LEFT),
        ]);

        Queue::fake();
        $this->mock(UserNotificationService::class, function ($mock): void {
            $mock->shouldReceive('createForScene')->once();
        });

        $service = app(AuthService::class);
        $method = new ReflectionMethod($service, 'dispatchAccountBoundAlert');
        $method->setAccessible(true);
        $method->invoke($service, $user, $user->email, 'phone');

        Queue::assertPushed(SendTemplateEmailJob::class, function (SendTemplateEmailJob $job) use ($user): bool {
            return $job->email === $user->email
                && $job->templateCode === '100048'
                && $job->mobile === $user->phone
                && $job->accountId === (int) $user->id;
        });
    }
}
