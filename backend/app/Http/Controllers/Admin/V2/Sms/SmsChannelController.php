<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\SaveSmsChannelRequest;
use App\Http\Resources\Admin\V2\Sms\AdminSmsChannelResource;
use App\Models\SmsChannel;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\SmsUpstreamResolver;
use App\Services\System\OperationLogService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 管理端通道管理（对应参考文档的 channel_id）。
 *
 * 通道的 `provider_key` 指向一个**售卖上游**（upstream 域、声明了
 * ProvidesSmsSending 的插件）。这里在建/改时就校验它可解析，让运营当场知道
 * 配错了，而不是等客户发送时才发现「怎么都发不出去」。
 *
 * 注意这与旧实现不同：以前校验的是「必须等于当前绑定的短信驱动」，
 * 那条约束来自「全平台只有一个短信驱动」的旧前提，已随售卖上游拆分移除。
 */
class SmsChannelController extends Controller
{
    public function __construct(
        private readonly SmsUpstreamResolver $upstreams,
        private readonly OperationLogService $operationLogs,
    ) {}

    public function index(Request $request): JsonResponse
    {
        $query = SmsChannel::query()->orderBy('priority')->orderBy('id');

        if ($request->filled('status')) {
            $query->where('status', (bool) $request->boolean('status'));
        }
        if ($request->filled('provider_key')) {
            $query->where('provider_key', (string) $request->input('provider_key'));
        }

        return $this->paginate($query->paginate(20), AdminSmsChannelResource::class);
    }

    public function store(SaveSmsChannelRequest $request): JsonResponse
    {
        $payload = $request->payload();
        $this->assertProviderMatchesBinding((string) $payload['provider_key']);

        $code = trim((string) ($payload['code'] ?? ''));
        if ($code === '') {
            $code = 'CH'.strtoupper(bin2hex(random_bytes(4)));
        }

        if (SmsChannel::query()->where('code', $code)->exists()) {
            throw new BusinessException('通道编码已存在', 42200, 422);
        }

        $channel = SmsChannel::query()->create([
            'code' => $code,
            'name' => (string) $payload['name'],
            'provider_key' => (string) $payload['provider_key'],
            'provider_channel_id' => (int) ($payload['provider_channel_id'] ?? 0),
            'status' => (bool) ($payload['status'] ?? true),
            'priority' => (int) ($payload['priority'] ?? 100),
            'weight' => (int) ($payload['weight'] ?? 100),
            'price_cents_per_segment' => (int) ($payload['price_cents_per_segment'] ?? 0),
            'daily_cap' => (int) ($payload['daily_cap'] ?? 0),
        ]);

        $this->audit($request, 'sms.channel.create', (int) $channel->id, ['code' => $code]);

        return $this->success((new AdminSmsChannelResource($channel))->resolve(), '通道已创建');
    }

    public function update(SaveSmsChannelRequest $request, int $id): JsonResponse
    {
        $channel = $this->findOrFail($id);
        $payload = $request->payload();

        if (isset($payload['provider_key'])) {
            $this->assertProviderMatchesBinding((string) $payload['provider_key']);
        }

        $updates = array_intersect_key($payload, array_flip([
            'name',
            'provider_key',
            'provider_channel_id',
            'status',
            'priority',
            'weight',
            'price_cents_per_segment',
            'daily_cap',
        ]));

        if ($updates !== []) {
            $channel->forceFill($updates)->save();
            $this->audit($request, 'sms.channel.update', (int) $channel->id, ['updates' => array_keys($updates)]);
        }

        return $this->success((new AdminSmsChannelResource($channel->fresh() ?? $channel))->resolve(), '通道已更新');
    }

    /**
     * 停用：立即从路由候选中移除（SmsChannelService 只取 status=true 的通道）。
     */
    public function disable(Request $request, int $id): JsonResponse
    {
        $channel = $this->findOrFail($id);
        $channel->forceFill(['status' => false])->save();

        $this->audit($request, 'sms.channel.disable', (int) $channel->id, [
            'reason' => (string) $request->input('reason', ''),
        ]);

        return $this->success((new AdminSmsChannelResource($channel->fresh() ?? $channel))->resolve(), '通道已停用');
    }

    public function enable(Request $request, int $id): JsonResponse
    {
        $channel = $this->findOrFail($id);
        $channel->forceFill(['status' => true])->save();

        $this->audit($request, 'sms.channel.enable', (int) $channel->id, []);

        return $this->success((new AdminSmsChannelResource($channel->fresh() ?? $channel))->resolve(), '通道已启用');
    }

    /**
     * 测试发送：走通道声明的售卖上游，不写售卖批次、不计费。
     *
     * 签名必须由调用方显式指定（`signature`）：上游要求每条短信带签名，
     * 而签名是运营在上游审核通过的资源，属于租户/平台业务数据，不能存在插件配置里。
     * 缺这个参数时提前拒绝，而不是发一条没有签名的请求让上游返回难以定位的错误。
     */
    public function testSend(Request $request, int $id): JsonResponse
    {
        $channel = $this->findOrFail($id);
        $phone = trim((string) $request->input('phone', ''));
        $signature = trim((string) $request->input('signature', ''));

        if ($phone === '') {
            throw new BusinessException('请填写测试号码', 42200, 422);
        }

        if ($signature === '') {
            throw new BusinessException('请填写上游已审核通过的短信签名', 42200, 422);
        }

        try {
            $sender = $this->upstreams->require((string) $channel->provider_key);
            $result = $sender->sendMessage(new SmsMessageRequest(
                phone: $phone,
                templateCode: '',
                content: '短信通道连通性测试，请忽略。',
                options: array_filter([
                    'sign_name' => $signature,
                    // provider_channel_id=0 表示「不传 channel_id、由上游选默认通道」，
                    // 与售卖链路的口径保持一致。
                    'channel' => $channel->provider_channel_id > 0
                        ? (string) $channel->provider_channel_id
                        : null,
                ], static fn (mixed $value): bool => $value !== null),
            ));

            $channel->forceFill(['last_health_at' => now()])->save();

            return $this->success([
                'status' => $result->status,
                'request_id' => (string) ($result->requestId ?? ''),
            ], '测试短信已提交');
        } catch (BusinessException $exception) {
            throw $exception;
        } catch (\Throwable $exception) {
            throw new BusinessException('通道测试失败：'.$exception->getMessage(), 42200, 422);
        }
    }

    /**
     * 通道声明的上游必须能承接售卖发送，否则消息会落到不存在的货源上。
     */
    private function assertProviderMatchesBinding(string $providerKey): void
    {
        if (! $this->upstreams->isKnownProvider($providerKey)) {
            throw new BusinessException(
                sprintf('短信上游 [%s] 不可用：请先在「集成插件 → 上游开通」安装并启用带短信发送能力的插件', $providerKey),
                42200,
                422,
            );
        }
    }

    private function findOrFail(int $id): SmsChannel
    {
        $channel = SmsChannel::query()->find($id);

        if (! $channel instanceof SmsChannel) {
            throw new BusinessException('通道不存在', 40400, 404);
        }

        return $channel;
    }

    /**
     * @param  array<string, mixed>  $detail
     */
    private function audit(Request $request, string $action, int $channelId, array $detail): void
    {
        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: $action,
            module: 'sms_channel',
            targetId: $channelId,
            detail: $detail,
            ipAddress: (string) $request->ip(),
        );
    }
}
