<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Models\SmsAccount;
use App\Models\SmsChannel;
use App\Models\SmsChannelRoute;
use App\Models\SmsMessage;
use App\Models\SmsPricingRule;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\Data\SmsSendResult;
use App\Services\Sms\SmsPackageGrantService;
use App\Services\Sms\SmsUpstreamResolver;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\RateLimiter;
use Mockery;
use Tests\Feature\OpenApi\OpenApiTestCase;

/**
 * 开放 API 短信接口：scope 隔离、鉴权、字段契约与幂等。
 *
 * 重点验证两件客户最容易踩的事：
 * 1. 只读密钥（只有 sms:read）不能发送——否则任何「对账脚本」的密钥泄漏都能变刷卡机；
 * 2. 同 request_key 重放返回同一条批次，不会重复发送（客户重试是常态）。
 */
class OpenApiSmsTest extends OpenApiTestCase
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

    private function makeTenant(array $keyOverrides = []): array
    {
        $suffix = bin2hex(random_bytes(4));

        $user = User::query()->create([
            'email' => 'open-sms-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'open-sms-'.$suffix,
        ]);

        SmsAccount::query()->create([
            'user_id' => (int) $user->id,
            'status' => SmsAccount::STATUS_ACTIVE,
            'payg_enabled' => true,
            'anti_abuse_enabled' => false,
        ]);

        SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '创欧云',
            'normalized_name' => '创欧云',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => 'SIGN-OPEN',
            'provider_sign_name' => '创欧云',
            'is_default' => true,
        ]);

        // 资源包：直接发放，避免测试依赖购包链路
        app(SmsPackageGrantService::class)->grantByAdmin($user, 100, 30, null, '测试发放');

        [$apiKey, $secret] = $this->makeApiKey($user, array_merge([
            'scopes' => ['service:read', 'sms:read', 'sms:send', 'key:read'],
        ], $keyOverrides));

        return [$user, $apiKey, $secret];
    }

    /**
     * 绑一个假售卖上游 + 一条指向它的全局通道（含路由）。
     *
     * 破坏性重构后：售卖链路按通道 provider_key 解析 upstream 域上游，
     * 不再读 sms 域的短信驱动；没有通道会直接 42207。
     */
    private function bindFakeDriver(): void
    {
        $sender = Mockery::mock(SmsUpstreamSender::class);
        $sender->shouldReceive('key')->andReturn('mcloud');
        $sender->shouldReceive('label')->andReturn('假售卖上游');
        $sender->shouldReceive('sendMessage')->andReturnUsing(
            static fn (SmsMessageRequest $request): SmsSendResult => new SmsSendResult(
                status: 'success',
                requestId: 'REQ-'.substr(md5($request->phone), 0, 8),
            )
        );

        app()->forgetInstance(SmsUpstreamResolver::class);
        app(SmsUpstreamResolver::class)->register($sender);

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

        SmsChannelRoute::query()->firstOrCreate(
            ['user_id' => null, 'channel_id' => (int) $channel->id, 'match_type' => SmsChannelRoute::MATCH_ALL],
            ['priority' => 10, 'match_value' => '', 'status' => true],
        );
    }

    public function test_send_requires_sms_send_scope(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant(['scopes' => ['sms:read']]);
        $this->bindFakeDriver();

        $this->signedPost($apiKey, $secret, '/api/open/v1/sms/messages', [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'request_key' => 'scope-check-1',
        ])->assertStatus(403)->assertJsonPath('code', 40300);
    }

    public function test_read_scope_cannot_send_but_can_query(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant(['scopes' => ['sms:read']]);

        $this->signedGet($apiKey, $secret, '/api/open/v1/sms/packages')->assertOk()->assertJsonPath('code', 0);
        $this->signedGet($apiKey, $secret, '/api/open/v1/sms/signatures')->assertOk()->assertJsonPath('code', 0);
    }

    public function test_send_returns_reference_compatible_payload(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant();
        $this->bindFakeDriver();
        RateLimiter::clear('open-api:'.$apiKey->id);

        $response = $this->signedPost($apiKey, $secret, '/api/open/v1/sms/messages', [
            'phones' => ['13800138000', '13900139000'],
            'content' => '您的验证码为 ${code}',
            'variables' => ['code' => '123456'],
            'request_key' => 'ref-shape-1',
        ])->assertOk()->assertJsonPath('code', 0);

        $data = (array) $response->json('data');

        // 参考文档的成功/失败/拦截/计费字段必须同构存在
        foreach (['message_id', 'status', 'success', 'failed', 'blocked', 'consumed', 'balance_cost', 'balance_cost_cents'] as $field) {
            $this->assertArrayHasKey($field, $data, "响应缺少 {$field} 字段");
        }

        $this->assertSame(2, $data['success']);
        $this->assertSame(0, $data['failed']);
        $this->assertSame(0, $data['blocked']);
        $this->assertSame(2, $data['consumed']);
        $this->assertSame('0.00', $data['balance_cost'], '资源包充足时不应产生按量扣费');
        $this->assertStringStartsWith('SMS', (string) $data['message_id']);
    }

    public function test_idempotent_replay_returns_same_message_id(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant();
        $this->bindFakeDriver();
        RateLimiter::clear('open-api:'.$apiKey->id);

        $payload = [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'request_key' => 'idem-open-1',
        ];

        $first = $this->signedPost($apiKey, $secret, '/api/open/v1/sms/messages', $payload)->assertOk();
        $second = $this->signedPost($apiKey, $secret, '/api/open/v1/sms/messages', $payload)->assertOk();

        $this->assertSame(
            $first->json('data.message_id'),
            $second->json('data.message_id'),
            '同 request_key 重放必须返回同一批次，不能重复发送'
        );
        $this->assertSame(1, SmsMessage::query()->where('user_id', (int) $user->id)->count());
    }

    public function test_rejects_more_than_one_thousand_phones(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant();
        $this->bindFakeDriver();

        $phones = [];
        for ($i = 0; $i < 1001; $i++) {
            $phones[] = '138'.str_pad((string) $i, 8, '0', STR_PAD_LEFT);
        }

        $this->signedPost($apiKey, $secret, '/api/open/v1/sms/messages', [
            'phones' => $phones,
            'content' => '测试正文',
            'request_key' => 'too-many',
        ])->assertStatus(422);
    }

    public function test_message_detail_is_tenant_scoped(): void
    {
        [$owner, $ownerKey, $ownerSecret] = $this->makeTenant();
        [, $otherKey, $otherSecret] = $this->makeTenant();
        $this->bindFakeDriver();
        RateLimiter::clear('open-api:'.$ownerKey->id);

        $response = $this->signedPost($ownerKey, $ownerSecret, '/api/open/v1/sms/messages', [
            'phones' => ['13800138000'],
            'content' => '测试正文',
            'request_key' => 'detail-scope',
        ])->assertOk();

        $messageId = (string) $response->json('data.message_id');

        $this->signedGet($ownerKey, $ownerSecret, '/api/open/v1/sms/messages/'.$messageId)
            ->assertOk()
            ->assertJsonPath('code', 0);

        // 另一个租户的密钥查不到：404 而不是 403（不承认该号存在）
        $this->signedGet($otherKey, $otherSecret, '/api/open/v1/sms/messages/'.$messageId)
            ->assertStatus(404)
            ->assertJsonPath('code', 40400);
    }

    public function test_signatures_endpoint_only_returns_sendable(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant();

        // 一个 approved 但缺上游 ID 的签名：不应出现在开放 API 列表里
        SmsSignature::query()->create([
            'user_id' => (int) $user->id,
            'name' => '缺上游',
            'normalized_name' => '缺上游',
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
            'is_default' => false,
        ]);

        $response = $this->signedGet($apiKey, $secret, '/api/open/v1/sms/signatures')->assertOk();
        $names = array_column((array) $response->json('data.list'), 'name');

        $this->assertContains('创欧云', $names);
        $this->assertNotContains('缺上游', $names, '不可发送的签名不能下发给客户');
    }

    public function test_packages_endpoint_reports_remaining_and_price(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant();

        SmsPricingRule::query()->create([
            'scope' => SmsPricingRule::SCOPE_GLOBAL,
            'user_id' => null,
            'min_count' => 0,
            'unit_price_cents' => 6,
            'status' => true,
        ]);

        $this->signedGet($apiKey, $secret, '/api/open/v1/sms/packages')
            ->assertOk()
            ->assertJsonPath('data.available_remaining', 100)
            ->assertJsonPath('data.metered_enabled', true)
            ->assertJsonPath('data.unit_price_cents', 6);
    }

    public function test_messages_list_supports_pagination(): void
    {
        [$user, $apiKey, $secret] = $this->makeTenant();
        $this->bindFakeDriver();
        RateLimiter::clear('open-api:'.$apiKey->id);

        foreach (['page-p1', 'page-p2', 'page-p3'] as $key) {
            $post = $this->signedPost($apiKey, $secret, '/api/open/v1/sms/messages', [
                'phones' => ['13800138000'],
                'content' => '正文',
                'request_key' => 'page-'.$key,
            ]);
            $this->assertSame(0, (int) $post->json('code'), '第 '.$key.' 次发送失败：'.$post->getContent());
        }

        $response = $this->signedGet($apiKey, $secret, '/api/open/v1/sms/messages', [
            'page' => 1,
            'page_size' => 2,
        ]);

        // 失败时把响应体带进断言消息，避免只看到「422」而不知道哪个字段不合法
        $this->assertSame(0, (int) $response->json('code'), '响应不是成功：'.$response->getContent());

        $this->assertSame(3, (int) $response->json('data.total'));
        $this->assertCount(2, (array) $response->json('data.list'));
        $this->assertSame(2, (int) $response->json('data.page_size'));
    }
}
