<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsAccount;
use App\Models\SmsChannel;
use App\Models\SmsChannelRoute;
use App\Models\SmsMessage;
use App\Models\SmsMessageRecipient;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Integrations\Plugins\PluginManifest;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Sms\SmsPackageGrantService;
use App\Services\Sms\SmsSendService;
use App\Services\Sms\SmsUpstreamResolver;
use App\Services\Upstream\Contracts\ProvidesSmsSending;
use Caiwu\Plugins\Servers\Mccloud\Lib\MccloudSmsService;
use Caiwu\Plugins\Servers\Mccloud\MccloudPlugin;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Http;
use Tests\TestCase;

require_once __DIR__.'/../../../plugins/servers/mcloud/lib/MccloudSmsClient.php';
require_once __DIR__.'/../../../plugins/servers/mcloud/lib/MccloudSmsService.php';
require_once __DIR__.'/../../../plugins/servers/mcloud/MccloudPlugin.php';

/**
 * 端到端：售卖模块 → 按通道解析售卖上游 → 真实 mcloud 插件 → 假上游。
 *
 * 为什么需要这一层：插件单测只保证「插件自己怎么想」，售卖单测只保证
 * 「假上游怎么配合」。两者之间的**适配器边界**（PluginUpstreamSmsDriver 读哪些键、
 * 抛不抛异常、raw 怎么透传）没有任何一方覆盖——而它恰恰是上线当天最容易
 * 静默失败的地方（发送成功但计费记成失败，或反之）。
 *
 * 这里用真实的适配器 + 真实的插件，只把 HTTP 换成 Http::fake。
 */
class SmsSellViaMccloudPluginTest extends TestCase
{
    use DatabaseTransactions;

    /**
     * 造一条「已安装并启用的 mcloud 售卖上游」+ 一条指向它的通道。
     *
     * 用一个内联的 runtime 替身驱动真实插件，避免依赖插件文件安装流程，
     * 但**插件行与通道行都是真的**，让解析走完整生产路径（而不是绕过它）。
     *
     * @param  array<string, mixed>  $config
     * @param  int  $providerChannelId  0 表示不下发 channel_id（由上游选默认通道）
     */
    private function bindRealPlugin(array $config = [], bool $enabled = true, int $providerChannelId = 0): SmsChannel
    {
        $pluginConfig = array_merge([
            'uid' => '123456',
            'api_key' => 'mcloud-key',
        ], $config);

        $service = new MccloudSmsService;

        $runtime = new class($service, $pluginConfig) extends PluginRuntimeRegistry
        {
            public function __construct(
                private readonly MccloudSmsService $plugin,
                private readonly array $pluginConfig,
            ) {}

            public function execute(string $domain, string $slugOrKey, string $action, array $payload = [], array $context = []): array
            {
                return $this->plugin->execute([
                    'action' => $action,
                    'payload' => $payload,
                    'config' => $this->pluginConfig,
                ]);
            }
        };

        $manifest = new PluginManifest(
            domain: 'upstream',
            slug: 'mcloud',
            key: 'mcloud',
            name: 'MC 云短信（售卖）',
            version: '2.1.0',
            entryClass: MccloudPlugin::class,
            providerClass: null,
            capabilities: [ProvidesSmsSending::class],
            configSchema: [],
            basePath: __DIR__.'/../../../plugins/servers/mcloud',
        );

        app()->instance(PluginRuntimeRegistry::class, $runtime);
        app()->forgetInstance(SmsUpstreamResolver::class);

        DB::table('integration_plugins')->insert([
            'domain' => 'upstream',
            'slug' => 'mcloud',
            'plugin_key' => 'mcloud',
            'name' => 'MC 云短信（售卖）',
            'version' => '2.1.0',
            'entry_class' => MccloudPlugin::class,
            'capabilities_json' => json_encode([ProvidesSmsSending::class]),
            'status' => $enabled ? 1 : 0,
            'installed_at' => now(),
            'enabled_at' => $enabled ? now() : null,
            'created_at' => now(),
            'updated_at' => now(),
        ]);

        // 售卖链路必须有通道：没有通道一律拒绝发送，这是破坏性重构后的硬约束。
        $channel = SmsChannel::query()->create([
            'code' => 'MC-'.strtoupper(bin2hex(random_bytes(3))),
            'name' => 'MC 云售卖通道',
            'provider_key' => 'mcloud',
            'provider_channel_id' => $providerChannelId,
            'status' => true,
            'priority' => 10,
            'weight' => 100,
            'price_cents_per_segment' => 0,
            'daily_cap' => 0,
        ]);

        // 通道要靠路由命中：没有路由时发送按「无可用通道」拒绝。
        SmsChannelRoute::query()->create([
            'user_id' => null,
            'channel_id' => (int) $channel->id,
            'priority' => 10,
            'match_type' => SmsChannelRoute::MATCH_ALL,
            'match_value' => '',
            'status' => true,
        ]);

        return $channel;
    }

    /**
     * @return array{0: User, 1: SmsSignature}
     */
    private function makeReadyTenant(): array
    {
        $suffix = bin2hex(random_bytes(4));

        $user = User::query()->create([
            'email' => 'sell-mcloud-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'sell-'.$suffix,
        ]);

        SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'anti_abuse_enabled' => false,
        ]);

        $signature = SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => 'SIGN-9',
            'provider_sign_name' => '创欧云',
            'is_default' => true,
            'usage_count' => 0,
        ]);

        app(SmsPackageGrantService::class)->grantByAdmin($user, 100, 30, null, '测试发放');

        return [$user, $signature];
    }

    public function test_sell_chain_sends_via_real_plugin_and_bills(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindRealPlugin();

        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 2, 'success' => 2, 'failed' => 0, 'blocked' => 0, 'message_id' => '2509150001'],
            ], 200),
        ]);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000', '13900139000'],
            'content' => '您的验证码为 ${code}',
            'variables' => ['code' => '123456'],
            'idempotency_key' => 'sell-e2e-1',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        // 适配器把插件结果解析为「受理成功」→ 售卖侧逐号记 success
        $this->assertSame(2, (int) $batch->success_count);
        $this->assertSame(0, (int) $batch->failed_count);
        $this->assertSame(SmsMessage::STATUS_SUCCESS, $batch->status);
        $this->assertSame(2, (int) $batch->billable_count, '受理成功才计费');
        $this->assertSame(2, (int) $batch->package_consumed, '资源包应被扣 2 条');

        // 逐号明细落库，且都带 provider_message_id（来自插件回执号）
        $rows = SmsMessageRecipient::query()->where('batch_id', (int) $batch->id)->get();
        $this->assertCount(2, $rows);
        foreach ($rows as $row) {
            $this->assertSame(SmsMessageRecipient::STATUS_SUCCESS, $row->status);
            $this->assertSame(1, (int) $row->billable_count);
        }

        // 发出去的正文变量已被售卖侧渲染（${code} → 123456）
        Http::assertSent(function ($request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return $query['content'] === '您的验证码为 123456'
                && $query['signature'] === '创欧云';
        });
    }

    /**
     * 平台通道的 provider_channel_id 必须原样下发为上游 channel_id。
     *
     * 这条锁的是「插件不再保存默认发信通道」后的语义：通道只从平台通道来，
     * provider_channel_id=0 表示不下发，非 0 必须透传。
     */
    public function test_sell_chain_forwards_platform_provider_channel_id(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindRealPlugin(providerChannelId: 37);

        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1, 'message_id' => 'CH-1'],
            ], 200),
        ]);

        app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '正文',
            'idempotency_key' => 'sell-e2e-channel',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        Http::assertSent(function ($request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return (string) ($query['channel_id'] ?? '') === '37';
        });
    }

    public function test_upstream_rejection_marks_batch_failed_without_billing(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindRealPlugin();

        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response(['code' => 1002, 'message' => '余额不足'], 200),
        ]);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '正文',
            'idempotency_key' => 'sell-e2e-2',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        // 适配器把 success=false 抛 BusinessException，售卖侧按「该号失败」记账
        $this->assertSame(SmsMessage::STATUS_FAILED, $batch->status);
        $this->assertSame(0, (int) $batch->billable_count, '上游拒绝不计费');
        $this->assertSame(0, (int) $batch->package_consumed);
        $this->assertSame(1, (int) $batch->failed_count);
    }

    public function test_all_blocked_upstream_marks_failed(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindRealPlugin();

        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 0, 'blocked_count' => 1, 'blocked' => ['风控']],
            ], 200),
        ]);

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '正文',
            'idempotency_key' => 'sell-e2e-3',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(SmsMessage::STATUS_FAILED, $batch->status, 'code=0 但全被拦截仍是失败');
        $this->assertSame(0, (int) $batch->billable_count);
    }

    public function test_missing_credential_fails_before_billing(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindRealPlugin(['uid' => '', 'api_key' => '']);

        Http::fake();

        $batch = app(SmsSendService::class)->send($user, [
            'phones' => ['13800138000'],
            'content' => '正文',
            'idempotency_key' => 'sell-e2e-4',
            'source' => SmsMessage::SOURCE_CONSOLE_TEST,
        ]);

        $this->assertSame(SmsMessage::STATUS_FAILED, $batch->status);
        $this->assertSame(0, (int) $batch->billable_count);
        Http::assertNothingSent();
    }

    /**
     * 破坏性约束的负向用例：上游插件未启用时，售卖链路必须硬失败，
     * 不能静默回落到平台通知短信的驱动（那会把付费短信发到不计费的通道上）。
     */
    public function test_disabled_upstream_blocks_send_instead_of_falling_back(): void
    {
        [$user] = $this->makeReadyTenant();
        $this->bindRealPlugin([], enabled: false);

        Http::fake();

        try {
            app(SmsSendService::class)->send($user, [
                'phones' => ['13800138000'],
                'content' => '正文',
                'idempotency_key' => 'sell-e2e-5',
                'source' => SmsMessage::SOURCE_CONSOLE_TEST,
            ]);
            $this->fail('上游未启用时必须拒绝发送');
        } catch (BusinessException $exception) {
            $this->assertSame(42207, $exception->getErrorCode());
        }

        Http::assertNothingSent();
        $this->assertSame(0, SmsMessage::query()->count(), '拒绝发送不应落批次记录');
    }
}
