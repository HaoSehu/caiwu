<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Models\IntegrationPlugin;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Upstream\Contracts\ProvidesSmsSending;
use Caiwu\Plugins\Servers\Mccloud\MccloudPlugin;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Mockery;
use Tests\TestCase;

/**
 * sms:sync-signatures —— 从插件拉签名并回填 provider_sign_id。
 *
 * 这条命令补的是一个真实缺口：`SmsSignature::isSendable()` 要求
 * `provider_sign_id` 非空，而在此之前没有任何平台代码调用过 `sms.fetch_signs`，
 * 运营只能手工抄上游 ID。没有它，售卖链路在「签名已审核通过」这一步就发不出去。
 */
class SmsSyncSignaturesCommandTest extends TestCase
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

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sign-sync-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'sign-sync-'.$suffix,
        ]);
    }

    private function enablePlugin(): void
    {
        // mcloud 是 upstream 域的售卖上游（破坏性重构），命令按插件真实所属域执行动作。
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
     * @param  list<array<string, mixed>>  $signs
     */
    private function fakePluginSigns(array $signs): void
    {
        $runtime = Mockery::mock(PluginRuntimeRegistry::class);
        $runtime->shouldReceive('execute')
            ->andReturn([
                'success' => true,
                'data' => ['signs' => $signs],
            ]);

        app()->instance(PluginRuntimeRegistry::class, $runtime);
    }

    public function test_dry_run_reports_changes_without_writing(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '【创欧云】',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ]);

        $this->fakePluginSigns([
            ['id' => 42, 'name' => '创欧云', 'status' => 'approved'],
        ]);

        $this->artisan('sms:sync-signatures', ['--plugin' => 'mcloud'])
            ->expectsOutputToContain('dry-run')
            ->assertExitCode(0);

        $this->assertSame('', (string) $signature->fresh()->provider_sign_id, 'dry-run 不得写库');
    }

    public function test_execute_backfills_provider_sign_id_by_normalized_name(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '【创欧云】',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ]);

        $this->fakePluginSigns([
            ['id' => 42, 'name' => '创欧云', 'status' => 'approved'],
        ]);

        $this->artisan('sms:sync-signatures', ['--plugin' => 'mcloud', '--execute' => true])
            ->assertExitCode(0);

        $fresh = $signature->fresh();
        $this->assertSame('42', (string) $fresh->provider_sign_id);
        $this->assertTrue($fresh->isSendable(), '回填后签名应可用于发送');
    }

    public function test_pending_upstream_signature_is_not_backfilled(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '待审签名',
            'normalized_name' => '待审签名',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ]);

        $this->fakePluginSigns([
            ['id' => 7, 'name' => '待审签名', 'status' => 'pending'],
        ]);

        $this->artisan('sms:sync-signatures', ['--plugin' => 'mcloud', '--execute' => true])
            ->assertExitCode(0);

        $fresh = $signature->fresh();
        // 上游 ID 仍然记录下来（后续按 ID 同步更准），但上游未通过 → 不可发送
        $this->assertSame('7', (string) $fresh->provider_sign_id);
        $this->assertSame(SmsSignature::PROVIDER_STATUS_PENDING, (string) $fresh->provider_status);
        $this->assertFalse($fresh->isSendable(), '未通过上游审核的签名不能用于发送');
    }

    public function test_unmatched_signatures_are_untouched(): void
    {
        $this->enablePlugin();
        $user = $this->makeUser();
        $signature = SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '本地独有的签名',
            'normalized_name' => '本地独有的签名',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ]);

        $this->fakePluginSigns([
            ['id' => 9, 'name' => '完全不同的签名', 'status' => 'approved'],
        ]);

        $this->artisan('sms:sync-signatures', ['--plugin' => 'mcloud', '--execute' => true])
            ->assertExitCode(0);

        $this->assertSame('', (string) $signature->fresh()->provider_sign_id);
    }

    public function test_disabled_plugin_is_rejected(): void
    {
        // 不建插件行：等同「未安装或未启用」
        $this->artisan('sms:sync-signatures', ['--plugin' => 'mcloud'])
            ->expectsOutputToContain('未安装或未启用')
            ->assertExitCode(1);
    }

    public function test_only_target_user_is_synced_when_option_given(): void
    {
        $this->enablePlugin();
        $a = $this->makeUser();
        $b = $this->makeUser();

        $sigA = SmsSignature::query()->create([
            'user_id' => (int) $a->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ]);
        $sigB = SmsSignature::query()->create([
            'user_id' => (int) $b->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ]);

        $this->fakePluginSigns([
            ['id' => 55, 'name' => '创欧云', 'status' => 'approved'],
        ]);

        $this->artisan('sms:sync-signatures', [
            '--plugin' => 'mcloud',
            '--user' => (int) $a->id,
            '--execute' => true,
        ])->assertExitCode(0);

        $this->assertSame('55', (string) $sigA->fresh()->provider_sign_id);
        $this->assertSame('', (string) $sigB->fresh()->provider_sign_id, '未指定租户不应被改动');
    }
}
