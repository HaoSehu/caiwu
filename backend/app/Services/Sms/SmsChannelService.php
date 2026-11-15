<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsAccount;
use App\Models\SmsChannel;
use App\Models\SmsChannelRoute;
use App\Models\SmsSignature;
use App\Models\User;
use App\Support\SchemaMetadataCache;

/**
 * 通道解析与路由（售卖链路）。
 *
 * 解析顺序（逐级回落，任一级命中即停）：
 *   ① 租户显式选择的通道（要求：平台允许自选 + 通道启用 + 上游可用）
 *   ② 租户路由规则（按 priority 升序，match_type=all 无条件命中）
 *   ③ 全局路由规则
 *   ④ 抛 42207 —— 没有可用通道就不能发
 *
 * 第 ④ 级是破坏性的、刻意的：旧实现「没有通道就让上游用它自己配的默认通道」，
 * 在多个售卖上游并存之后等于「不知道从哪家进货就先把货发了」——成本、计费口径、
 * 对账全部失控。现在没有通道一律硬失败，运营必须先把通道配好。
 *
 * 通道的 `provider_key` 不再与「当前全局短信驱动」比较，而是要求它是
 * 一个可解析的售卖上游（{@see SmsUpstreamResolver}）。这解开了
 * 「一个平台只能有一个短信驱动」对售卖业务的束缚：同一平台可以并存多个
 * 售卖上游，每条通道各指一家。
 *
 * 管理端「短信通道」页面与写接口已于 2026-11-15 下线：通道只作为内部配置
 * 数据存在（存量行继续参与解析），本类只读，不再提供增删改入口。
 */
class SmsChannelService
{
    public function __construct(
        private readonly SmsUpstreamResolver $upstreams,
    ) {}

    /**
     * 发送时解析通道。
     *
     * @throws BusinessException 42207 通道不可用 / 无权限自选 / 上游不可用
     */
    public function resolveForSend(
        User $user,
        SmsAccount $account,
        ?int $channelId,
        SmsSignature $signature,
    ): SmsChannel {
        if (! SchemaMetadataCache::hasTable('sms_channels')) {
            throw new BusinessException('平台未配置可用的短信发送通道，请联系平台运维', 42207, 422);
        }

        if ($channelId !== null && $channelId > 0) {
            return $this->resolveExplicit((int) $user->id, $account, $channelId);
        }

        $channel = $this->resolveByRoutes($user, $signature);

        if ($channel instanceof SmsChannel) {
            return $channel;
        }

        throw new BusinessException('没有可用的短信发送通道，请联系平台运维', 42207, 422);
    }

    /**
     * 显式选择通道：三重校验缺一不可。
     */
    private function resolveExplicit(int $userId, SmsAccount $account, int $channelId): SmsChannel
    {
        if (! (bool) $account->allow_channel_choice) {
            throw new BusinessException('当前账户不允许自选发送通道', 42207, 422);
        }

        $channel = SmsChannel::query()->find($channelId);

        if (! $channel instanceof SmsChannel || ! (bool) $channel->status) {
            throw new BusinessException('发送通道不存在或已停用', 42207, 422);
        }

        $this->assertUpstreamAvailable($channel);

        return $channel;
    }

    /**
     * 按路由规则解析：租户规则优先于全局规则，同优先级按 priority、id 排序。
     */
    private function resolveByRoutes(User $user, SmsSignature $signature): ?SmsChannel
    {
        if (! SchemaMetadataCache::hasTable('sms_channel_routes')) {
            return null;
        }

        $routes = SmsChannelRoute::query()
            ->with('channel')
            ->where('status', true)
            ->where(function ($query) use ($user): void {
                $query->where('user_id', (int) $user->id)->orWhereNull('user_id');
            })
            ->orderByRaw('CASE WHEN user_id IS NULL THEN 1 ELSE 0 END')
            ->orderBy('priority')
            ->orderBy('id')
            ->get();

        foreach ($routes as $route) {
            $channel = $route->channel;

            if (! $channel instanceof SmsChannel || ! (bool) $channel->status) {
                continue;
            }

            if (! $this->matches($route, $signature)) {
                continue;
            }

            // 规则指向的上游当前不可用：跳过而不是报错，避免一条历史规则让整批发不出去
            if (! $this->upstreams->isAvailable((string) $channel->provider_key)) {
                continue;
            }

            return $channel;
        }

        return null;
    }

    private function matches(SmsChannelRoute $route, SmsSignature $signature): bool
    {
        return match ($route->match_type) {
            SmsChannelRoute::MATCH_ALL => true,
            SmsChannelRoute::MATCH_SIGNATURE => $route->match_value === (string) $signature->normalized_name,
            // 号码前缀匹配需要逐个号码判，通道级解析没有号码上下文，交由调用方按批处理
            SmsChannelRoute::MATCH_PHONE_PREFIX => false,
            default => false,
        };
    }

    /**
     * 通道声明的上游必须能承接售卖发送，否则消息会发到一个不存在的货源上。
     */
    private function assertUpstreamAvailable(SmsChannel $channel): void
    {
        $providerKey = trim((string) $channel->provider_key);

        if ($providerKey === '') {
            throw new BusinessException('该通道未指定短信上游，请联系平台运维补全通道配置', 42207, 422);
        }

        if (! $this->upstreams->isAvailable($providerKey)) {
            throw new BusinessException(
                sprintf('通道 [%s] 的上游 [%s] 不可用：插件未安装、未启用或未声明短信发送能力', $channel->name, $providerKey),
                42207,
                422,
            );
        }
    }

    /**
     * 用户端可选通道列表（只列允许自选、且上游可用的启用通道）。
     *
     * @return list<array{id: int, name: string}>
     */
    public function optionsForUser(SmsAccount $account): array
    {
        if (! (bool) $account->allow_channel_choice || ! SchemaMetadataCache::hasTable('sms_channels')) {
            return [];
        }

        return SmsChannel::query()
            ->where('status', true)
            ->orderBy('priority')
            ->orderBy('id')
            ->get(['id', 'name', 'provider_key'])
            ->filter(fn (SmsChannel $channel): bool => $this->upstreams->isAvailable((string) $channel->provider_key))
            ->map(static fn (SmsChannel $channel): array => [
                'id' => (int) $channel->id,
                'name' => (string) $channel->name,
            ])
            ->values()
            ->all();
    }
}
