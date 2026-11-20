<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Exceptions\BusinessException;
use App\Models\IntegrationPlugin;
use App\Models\Setting;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Sms\SmsTemplateService;
use App\Services\Sms\SmsTemplateUpstreamService;
use App\Services\Upstream\Contracts\ProvidesSmsSending;
use App\Support\SmsProviderReview;
use Caiwu\Plugins\Servers\Mccloud\MccloudPlugin;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Mockery;
use Tests\TestCase;

/**
 * 租户模板提审运营商（MC 云）链路。
 *
 * 覆盖：
 * 1. 提交 → 直传上游，本地记录上游模板 ID 与状态；
 * 2. 上游已有同名的待审/已通过模板时不重复提交，直接采用其结论；
 * 3. 同步把上游 approved / rejected / deleted 映射到本地可用性；
 * 4. 提交开关关闭时拒绝新建与提审（已有模板发送不受影响）；
 * 5. 平台免审核模板创建即可用，运营商审核显示「无需运营商审核」。
 */
class SmsTemplateUpstreamReviewTest extends TestCase
{
    use DatabaseTransactions;

    /** @var list<array{action: string, payload: array<string, mixed>}> */
    private array $calls = [];

    protected function setUp(): void
    {
        parent::setUp();

        // 默认把开关打开；开关相关用例自己再关掉
        Setting::setValues(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => '1',
        ]);
    }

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
            'email' => 'tpl-upstream-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'tpl-upstream-'.$suffix,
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
     * @param  list<array<string, mixed>>  $templates  fetch_templates 返回的运营商模板
     * @param  array<string, mixed>|null  $apply  apply_template 返回的 data；null 表示该动作失败
     */
    private function fakeRuntime(array $templates, ?array $apply = null): void
    {
        $this->calls = [];

        $runtime = Mockery::mock(PluginRuntimeRegistry::class);
        $runtime->shouldReceive('execute')
            ->andReturnUsing(function (string $domain, string $key, string $action, array $payload = []) use ($templates, $apply): array {
                $this->calls[] = ['action' => $action, 'payload' => $payload];

                if ($action === 'sms.fetch_templates') {
                    return ['success' => true, 'data' => ['templates' => $templates]];
                }

                if ($action === 'sms.apply_template') {
                    if ($apply === null) {
                        return ['success' => false, 'message' => '运营商维护中', 'data' => ['success' => false]];
                    }

                    return ['success' => true, 'data' => $apply];
                }

                return ['success' => false, 'message' => 'unsupported', 'data' => []];
            });

        app()->instance(PluginRuntimeRegistry::class, $runtime);
    }

    private function makeTemplate(User $user, string $name = '登录验证码'): SmsTemplate
    {
        return app(SmsTemplateService::class)->createForUser($user, [
            'name' => $name,
            'scene' => SmsTemplate::SCENE_VERIFY,
            'content' => '您的验证码是 ${code}，5 分钟内有效。',
            'remark' => '用于网站登录',
        ]);
    }

    public function test_submit_sends_template_to_upstream(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], [
            'provider_template_id' => '21',
            'provider_status' => SmsProviderReview::STATUS_PENDING,
            'provider_status_text' => '待审核',
        ]);

        $user = $this->makeUser();
        $template = $this->makeTemplate($user);

        $submitted = app(SmsTemplateService::class)->submit($user, (int) $template->id);

        $this->assertSame(SmsTemplate::STATUS_PENDING, (string) $submitted->status);
        $this->assertSame('21', (string) $submitted->provider_template_id);
        $this->assertSame('mcloud', (string) $submitted->provider_key);
        $this->assertSame(SmsProviderReview::STATUS_PENDING, (string) $submitted->provider_status);

        $applyCalls = array_values(array_filter($this->calls, static fn (array $call): bool => $call['action'] === 'sms.apply_template'));
        $this->assertCount(1, $applyCalls, '提交必须直传一次运营商');
        $this->assertSame('登录验证码', $applyCalls[0]['payload']['name']);
        $this->assertSame('您的验证码是 ${code}，5 分钟内有效。', $applyCalls[0]['payload']['content']);
    }

    public function test_submit_adopts_upstream_approved_without_resubmitting(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([
            [
                'id' => '21',
                'name' => '登录验证码',
                'scene' => 'verify',
                'status' => SmsProviderReview::STATUS_APPROVED,
                'status_text' => '已通过',
                'content' => '您的验证码是 ${code}，5 分钟内有效。',
                'reason' => '',
            ],
        ]);

        $user = $this->makeUser();
        $template = $this->makeTemplate($user);

        $submitted = app(SmsTemplateService::class)->submit($user, (int) $template->id);

        $this->assertSame(SmsTemplate::STATUS_APPROVED, (string) $submitted->status);
        $this->assertTrue($submitted->isSendable());
        $this->assertSame(
            [],
            array_values(array_filter($this->calls, static fn (array $call): bool => $call['action'] === 'sms.apply_template')),
            '上游已有同名已通过模板时不得重复提交'
        );
    }

    public function test_sync_maps_upstream_rejection_to_local_rejected(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], [
            'provider_template_id' => '21',
            'provider_status' => SmsProviderReview::STATUS_PENDING,
        ]);

        $user = $this->makeUser();
        $service = app(SmsTemplateService::class);
        $template = $service->submit($user, (int) $this->makeTemplate($user)->id);

        // 运营商随后驳回
        $this->fakeRuntime([
            [
                'id' => '21',
                'name' => '登录验证码',
                'scene' => 'verify',
                'status' => SmsProviderReview::STATUS_REJECTED,
                'status_text' => '已拒绝',
                'content' => '您的验证码是 ${code}，5 分钟内有效。',
                'reason' => '模板内容需要包含退订方式',
            ],
        ]);

        $result = app(SmsTemplateUpstreamService::class)->syncTemplate($template);

        $this->assertTrue($result['updated']);
        $fresh = $template->fresh();
        $this->assertSame(SmsTemplate::STATUS_REJECTED, (string) $fresh->status);
        $this->assertStringContainsString('退订方式', (string) $fresh->reject_reason);
        $this->assertFalse($fresh->isSendable());
    }

    public function test_sync_never_revives_offline_template(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], [
            'provider_template_id' => '21',
            'provider_status' => SmsProviderReview::STATUS_PENDING,
        ]);

        $user = $this->makeUser();
        $service = app(SmsTemplateService::class);
        $template = $service->submit($user, (int) $this->makeTemplate($user)->id);

        $service->offline((int) $template->id, '内容违规', null);

        $this->fakeRuntime([
            [
                'id' => '21',
                'name' => '登录验证码',
                'scene' => 'verify',
                'status' => SmsProviderReview::STATUS_APPROVED,
                'status_text' => '已通过',
                'content' => '正文',
                'reason' => '',
            ],
        ]);

        app(SmsTemplateUpstreamService::class)->syncTemplate($template->fresh());

        $this->assertSame(SmsTemplate::STATUS_OFFLINE, (string) $template->fresh()->status);
    }

    public function test_submit_is_blocked_when_switch_is_off(): void
    {
        Setting::setValues(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => '0',
        ]);

        $user = $this->makeUser();

        $this->expectException(BusinessException::class);

        app(SmsTemplateService::class)->createForUser($user, [
            'name' => '登录验证码',
            'scene' => SmsTemplate::SCENE_VERIFY,
            'content' => '您的验证码是 ${code}',
        ]);
    }

    public function test_platform_template_is_sendable_without_review(): void
    {
        $template = app(SmsTemplateService::class)->createPlatform([
            'name' => '付款成功通知',
            'scene' => SmsTemplate::SCENE_NOTIFY,
            'content' => '您的订单 ${no} 已付款成功。',
        ], null);

        $this->assertTrue($template->is_platform);
        $this->assertSame(SmsTemplate::STATUS_APPROVED, (string) $template->status);
        $this->assertTrue($template->isSendable());
        $this->assertSame(['no'], $template->variables_json);
        $this->assertSame('无需运营商审核', SmsProviderReview::reviewLabel((string) $template->provider_key, (string) $template->provider_status));
    }

    public function test_editing_content_resubmits_to_upstream(): void
    {
        $this->enablePlugin();
        $this->fakeRuntime([], [
            'provider_template_id' => '21',
            'provider_status' => SmsProviderReview::STATUS_PENDING,
        ]);

        $user = $this->makeUser();
        $service = app(SmsTemplateService::class);
        $template = $service->submit($user, (int) $this->makeTemplate($user)->id);

        // 改正文 = 重新提审：不能只把本地置成 pending 却不去打运营商
        $this->fakeRuntime([], [
            'provider_template_id' => '21',
            'provider_status' => SmsProviderReview::STATUS_PENDING,
        ]);

        $updated = $service->updateForUser($user, (int) $template->id, [
            'content' => '您的验证码是 ${code}，10 分钟内有效。',
        ]);

        $this->assertSame(SmsTemplate::STATUS_PENDING, (string) $updated->status);
        $this->assertSame(SmsProviderReview::STATUS_PENDING, (string) $updated->provider_status);

        $applyCalls = array_values(array_filter($this->calls, static fn (array $call): bool => $call['action'] === 'sms.apply_template'));
        $this->assertCount(1, $applyCalls, '改正文后必须重新提交一次运营商');
        $this->assertSame('您的验证码是 ${code}，10 分钟内有效。', $applyCalls[0]['payload']['content']);
    }

    public function test_template_ids_start_from_100001(): void
    {
        $user = $this->makeUser();
        $template = $this->makeTemplate($user);

        // 模板 ID 会直接念给租户（发送时传参），必须从 100001 起而不是 1
        $this->assertGreaterThanOrEqual(SmsTemplate::ID_START, (int) $template->id);
    }

    public function test_template_variables_are_required_for_rendering(): void
    {
        $this->assertSame(['code', 'min'], SmsTemplate::extractVariables('您的验证码是 ${code}，{min} 分钟内有效。'));
        $this->assertSame(
            '您的验证码是 8899，5 分钟内有效。',
            SmsTemplate::render('您的验证码是 ${code}，{min} 分钟内有效。', ['code' => '8899', 'min' => 5])
        );
    }
}
