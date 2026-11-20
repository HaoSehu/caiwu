<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Sms\SmsSignatureService;
use App\Services\Sms\SmsSignatureUpstreamService;
use App\Services\Upstream\Contracts\ProvidesSmsSending;
use Caiwu\Plugins\Servers\Mccloud\MccloudPlugin;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Mockery;
use Tests\TestCase;

/**
 * 签名提审上游（MC 云）链路。
 *
 * 覆盖四件事：
 * 1. 租户提交 → 直传上游，本地记录上游 ID 与上游状态；
 * 2. 上游已通过的同名签名不重复提交，直接落成本地 approved；
 * 3. 同步把上游 approved / rejected / deleted 映射到本地可用性；
 * 4. 上游未配置时降级为平台人工审核，不阻断租户。
 */
class SmsSignatureUpstreamReviewTest extends TestCase
{
    use DatabaseTransactions;

    /** @var list<array{action: string, payload: array<string, mixed>}> */
    private array $calls = [];

    protected function tearDown(): void
    {
        try {
            Mockery::close();
        } finally {
            parent::tearDown();
        }
    }

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sign-upstream-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'sign-upstream-'.$suffix,
        ]);
    }

    private function enablePlugin(): void
    {
        IntegrationPlugin::query()->create([
            'domain' => 'upstream',
            'slug' => 'mcloud',
            'plugin_key' => 'mcloud',
            'name' => 'MC 云短信（售卖）',
            'version' => '2.1.0',
            'entry_class' => MccloudPlugin::class,
            'capabilities_json' => [ProvidesSmsSending::class],
            'status' => 1,
            'installed_at' => now(),
            'enabled_at' => now(),
        ]);
    }

    /**
     * @param  list<array<string, mixed>>  $signs  fetch_signs 返回的上游签名
     * @param  array<string, mixed>|null  $apply  apply_sign 返回的 data；null 表示该动作失败
     */
    private function fakeRuntime(array $signs, ?array $apply = null): void
    {
        $this->calls = [];

        $runtime = Mockery::mock(PluginRuntimeRegistry::class);
        $runtime->shouldReceive('execute')
            ->andReturnUsing(function (string $domain, string $key, string $action, array $payload = []) use ($signs, $apply): array {
                $this->calls[] = ['action' => $action, 'payload' => $payload];

                if ($action === 'sms.fetch_signs') {
                    return ['success' => true, 'data' => ['signs' => $signs]];
                }

                if ($action === 'sms.apply_sign') {
                    if ($apply === null) {
                        return ['success' => false, 'message' => '上游维护中', 'data' => ['success' => false]];
                    }

                    return ['success' => true, 'data' => $apply];
                }

                return ['success' => false, 'message' => 'unsupported', 'data' => []];
            });

        app()->instance(PluginRuntimeRegistry::class, $runtime);
    }

    private function makeSignature(User $user, string $name = '创欧云'): SmsSignature
    {
        return app(SmsSignatureService::class)->createForUser(
            $user,
            $name,
            '用于登录验证码短信',
            SmsSignature::CHANNEL_ENTERPRISE,
            SmsSignature::SIGN_TYPE_APP,
        );
    }

    public function test_submit_sends_signature_to_upstream(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], [
            'provider_sign_id' => '12',
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
            'provider_status_text' => '待审核',
        ]);

        $user = $this->makeUser();
        $signature = $this->makeSignature($user);

        $submitted = app(SmsSignatureService::class)->submit($user, (int) $signature->id);

        $this->assertSame(SmsSignature::STATUS_PENDING, $submitted->status);
        $this->assertSame('12', (string) $submitted->provider_sign_id);
        $this->assertSame(SmsSignature::PROVIDER_STATUS_PENDING, (string) $submitted->provider_status);
        $this->assertSame('mcloud', (string) $submitted->provider_key);
        $this->assertFalse($submitted->isSendable(), '上游尚未通过时不能发送');

        $apply = collect($this->calls)->firstWhere('action', 'sms.apply_sign');
        $this->assertNotNull($apply, '必须调用上游提审动作');
        $this->assertSame('创欧云', $apply['payload']['name']);
        $this->assertSame('enterprise', $apply['payload']['sign_type']);
        $this->assertSame('用于登录验证码短信', $apply['payload']['remark']);
        $this->assertSame(
            (int) config('sms.signature.channel_id'),
            (int) $apply['payload']['channel_id'],
            '必须显式下发报备通道，避免落到上游默认通道的表单上'
        );
    }

    public function test_submit_adopts_upstream_approved_without_resubmitting(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([
            ['id' => '88', 'name' => '创欧云', 'status' => 'approved', 'status_text' => '已通过', 'reason' => ''],
        ]);

        $user = $this->makeUser();
        $signature = $this->makeSignature($user);

        $submitted = app(SmsSignatureService::class)->submit($user, (int) $signature->id);

        $this->assertSame(SmsSignature::STATUS_APPROVED, $submitted->status);
        $this->assertTrue($submitted->isSendable());
        $this->assertSame('88', (string) $submitted->provider_sign_id);
        $this->assertNull(
            collect($this->calls)->firstWhere('action', 'sms.apply_sign'),
            '上游已有同名签名时不得重复提交'
        );
    }

    public function test_sync_approves_signature_when_upstream_approved(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_PENDING,
            'provider_key' => 'mcloud',
            'provider_sign_id' => '42',
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
        ])->save();

        $this->fakeRuntime([
            ['id' => '42', 'name' => '创欧云', 'status' => 'approved', 'status_text' => '已通过', 'reason' => ''],
        ]);

        $result = app(SmsSignatureUpstreamService::class)->syncSignature($signature->fresh());

        $fresh = $signature->fresh();
        $this->assertTrue($result['updated']);
        $this->assertSame(SmsSignature::STATUS_APPROVED, $fresh->status);
        $this->assertSame(SmsSignature::PROVIDER_STATUS_APPROVED, (string) $fresh->provider_status);
        $this->assertTrue($fresh->isSendable());
    }

    public function test_sync_rejects_signature_with_upstream_reason(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_key' => 'mcloud',
            'provider_sign_id' => '43',
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
        ])->save();

        $this->fakeRuntime([
            [
                'id' => '43',
                'name' => '创欧云',
                'status' => 'rejected',
                'status_text' => '已驳回',
                'reason' => '签名与实名主体不一致',
            ],
        ]);

        app(SmsSignatureUpstreamService::class)->syncSignature($signature->fresh());

        $fresh = $signature->fresh();
        $this->assertSame(SmsSignature::STATUS_REJECTED, $fresh->status);
        $this->assertSame('签名与实名主体不一致', (string) $fresh->reject_reason);
        $this->assertSame('签名与实名主体不一致', (string) $fresh->provider_reason);
        $this->assertFalse($fresh->isSendable());
    }

    public function test_sync_never_revives_offline_signature(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_OFFLINE,
            'provider_key' => 'mcloud',
            'provider_sign_id' => '44',
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
        ])->save();

        $this->fakeRuntime([
            ['id' => '44', 'name' => '创欧云', 'status' => 'approved', 'status_text' => '已通过', 'reason' => ''],
        ]);

        app(SmsSignatureUpstreamService::class)->syncSignature($signature->fresh());

        $fresh = $signature->fresh();
        $this->assertSame(SmsSignature::STATUS_OFFLINE, $fresh->status, '已下线是终态，不能被同步改回可发送');
    }

    public function test_editing_approved_signature_resubmits_to_upstream(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], [
            'provider_sign_id' => '13',
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
            'provider_status_text' => '待审核',
        ]);

        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_key' => 'mcloud',
            'provider_sign_id' => '12',
            'provider_status' => SmsSignature::PROVIDER_STATUS_APPROVED,
        ])->save();

        $updated = app(SmsSignatureService::class)->updateForUser($user, (int) $signature->id, [
            'name' => '创欧云科技',
        ]);

        $this->assertSame(SmsSignature::STATUS_PENDING, $updated->status);
        $this->assertSame('13', (string) $updated->provider_sign_id, '改名后应重新提审并采用上游新 ID');
        $this->assertSame(SmsSignature::PROVIDER_STATUS_PENDING, (string) $updated->provider_status);

        $apply = collect($this->calls)->firstWhere('action', 'sms.apply_sign');
        $this->assertNotNull($apply);
        $this->assertSame('创欧云科技', $apply['payload']['name']);
    }

    public function test_sync_does_not_override_manual_rejection(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_REJECTED,
            'reject_reason' => '平台风控驳回',
            'reviewed_by' => 1,
            'provider_key' => 'mcloud',
            'provider_sign_id' => '45',
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
        ])->save();

        $this->fakeRuntime([
            ['id' => '45', 'name' => '创欧云', 'status' => 'approved', 'status_text' => '已通过', 'reason' => ''],
        ]);

        app(SmsSignatureUpstreamService::class)->syncSignature($signature->fresh());

        $fresh = $signature->fresh();
        $this->assertSame(SmsSignature::STATUS_REJECTED, $fresh->status, '人工驳回不应被上游通过覆盖');
        $this->assertSame('平台风控驳回', (string) $fresh->reject_reason);
    }

    public function test_editing_channel_type_with_same_name_modifies_upstream_record(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime(
            [['id' => '66', 'name' => '创欧云', 'status' => 'approved', 'status_text' => '已通过', 'reason' => '']],
            [
                'provider_sign_id' => '66',
                'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
                'provider_status_text' => '待审核',
            ]
        );

        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_key' => 'mcloud',
            'provider_sign_id' => '66',
            'provider_status' => SmsSignature::PROVIDER_STATUS_APPROVED,
        ])->save();

        // 只改通道类型，签名名称不变：不能因为上游已有同名记录就直接采用旧结论
        $updated = app(SmsSignatureService::class)->updateForUser($user, (int) $signature->id, [
            'channel_type' => SmsSignature::CHANNEL_PERSONAL,
        ]);

        $apply = collect($this->calls)->firstWhere('action', 'sms.apply_sign');
        $this->assertNotNull($apply, '改通道后必须重新提交上游');
        $this->assertSame(66, (int) $apply['payload']['id'], '应带上游 id 修改，而不是新建同名签名');
        $this->assertSame('personal', $apply['payload']['sign_type']);
        $this->assertSame(SmsSignature::STATUS_PENDING, $updated->status);
    }

    public function test_pending_signature_with_failed_submission_can_be_deleted(): void
    {
        $user = $this->makeUser();
        $signature = $this->makeSignature($user);
        $signature->forceFill([
            'status' => SmsSignature::STATUS_PENDING,
            'provider_status' => SmsSignature::PROVIDER_STATUS_FAILED,
        ])->save();

        app(SmsSignatureService::class)->deleteForUser($user, (int) $signature->id);

        $this->assertNull(SmsSignature::query()->find($signature->id));
    }

    public function test_submit_falls_back_to_manual_review_without_plugin(): void
    {
        // 不创建插件行：上游未启用，链路应降级成平台人工审核而不是报错
        $user = $this->makeUser();
        $signature = $this->makeSignature($user);

        $submitted = app(SmsSignatureService::class)->submit($user, (int) $signature->id);

        $this->assertSame(SmsSignature::STATUS_PENDING, $submitted->status);
        $this->assertSame('', (string) $submitted->provider_status);
    }

    public function test_submit_records_failure_when_upstream_rejects_request(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], null);

        $user = $this->makeUser();
        $signature = $this->makeSignature($user);

        try {
            app(SmsSignatureService::class)->submit($user, (int) $signature->id);
            $this->fail('上游提审失败时应抛出业务异常');
        } catch (BusinessException $exception) {
            $this->assertStringContainsString('上游维护中', $exception->getMessage());
        }

        $fresh = $signature->fresh();
        $this->assertSame(SmsSignature::STATUS_PENDING, $fresh->status, '本地仍保留待审，便于租户重试');
        $this->assertSame(SmsSignature::PROVIDER_STATUS_FAILED, (string) $fresh->provider_status);
        $this->assertStringContainsString('上游维护中', (string) $fresh->provider_reason);
    }
}
