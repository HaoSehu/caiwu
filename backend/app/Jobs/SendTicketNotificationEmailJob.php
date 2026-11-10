<?php

declare(strict_types=1);

namespace App\Jobs;

use App\Models\User;
use App\Services\Messaging\MessageDispatcher;
use App\Services\System\NotificationService;
use Illuminate\Bus\Queueable;
use Illuminate\Contracts\Queue\ShouldQueue;
use Illuminate\Foundation\Bus\Dispatchable;
use Illuminate\Queue\InteractsWithQueue;
use Illuminate\Queue\SerializesModels;
use Illuminate\Support\Facades\Log;

class SendTicketNotificationEmailJob implements ShouldQueue
{
    use Dispatchable;
    use InteractsWithQueue;
    use Queueable;
    use SerializesModels;

    public int $tries = 3;

    public int $timeout = 120;

    public array $backoff = [30, 120, 300];

    /** 工单模板码 → [场景, 受众]；未登记的回退旧发送路径 */
    private const SCENE_BY_TEMPLATE = [
        NotificationService::TEMPLATE_TICKET_OPENED => ['ticket_opened', 'customer'],
        NotificationService::TEMPLATE_TICKET_STAFF_REPLY => ['ticket_replied', 'customer'],
        NotificationService::TEMPLATE_TICKET_AUTO_CLOSED => ['ticket_auto_closed', 'customer'],
        NotificationService::TEMPLATE_TICKET_CREATED => ['admin_ticket_created', 'admin'],
        NotificationService::TEMPLATE_TICKET_CLIENT_REPLY => ['admin_ticket_replied', 'admin'],
        NotificationService::TEMPLATE_TICKET_PENDING_REMINDER => ['ticket_pending_reminder', 'customer'],
    ];

    /**
     * @param  array<string, string|int|float|bool|null>  $params
     * @param  array<string, mixed>  $context
     */
    public function __construct(
        public string $to,
        public string $templateCode,
        public array $params = [],
        public array $context = [],
    ) {
        $this->afterCommit();
    }

    /**
     * 已随业务下线、不再有邮件载体的模板码。
     *
     * 升级窗口内队列里可能还残留删除前派发的任务；它们若走下面的旧路径回退，
     * 会因为模板已被迁移删除而抛「邮件模板不存在」，把失败堆进 failed_jobs。
     * 这类任务直接丢弃并留痕即可，重试没有意义。
     *
     * @var list<string>
     */
    private const RETIRED_TEMPLATE_CODES = [
        '100064', // 工单重新开启：2026-11-07 起只发站内消息
    ];

    public function handle(MessageDispatcher $dispatcher): void
    {
        if (in_array($this->templateCode, self::RETIRED_TEMPLATE_CODES, true)) {
            Log::info('[工单通知] 模板已下线，丢弃残留队列任务', array_merge($this->context, [
                'to_email' => $this->to,
                'template_code' => $this->templateCode,
            ]));

            return;
        }

        $scene = self::SCENE_BY_TEMPLATE[$this->templateCode] ?? null;

        if ($scene === null) {
            // 未登记场景的模板码回退旧路径，保证行为不倒退。
            app(NotificationService::class)->sendTemplateEmail($this->to, $this->templateCode, $this->params);

            return;
        }

        [$sceneCode, $audience] = $scene;

        // 客户受众补手机号与账号 ID：本任务最初只承载邮件，收件人数组把
        // mobile 写死为空，导致场景短信渠道即使开启也不会生成投递目标。
        $accountId = 0;
        $mobile = '';
        if ($audience === 'customer') {
            $userId = (int) ($this->context['recipient_user_id'] ?? 0);
            $user = $userId > 0
                ? User::query()->find($userId, ['id', 'phone'])
                : User::query()->where('email', $this->to)->first(['id', 'phone']);

            if ($user instanceof User) {
                $accountId = (int) $user->id;
                $mobile = trim((string) $user->phone);
            }
        }

        // target_key 保持原有的 email 键：事件重试时能命中既有收件人与投递记录，
        // 避免因 key 变化把已成功的邮件再发一次。手机号只用于展开 SMS 渠道。
        $targetKey = 'email:'.$this->to;

        // event_key 必须含业务对象 id：同一邮箱同一模板的不同工单是两个独立事件，
        // 只按邮箱哈希会让它们塌缩成同一条投递记录（payload 永远是第一次的，attempts 累加）。
        $businessId = (int) ($this->context['ticket_id'] ?? 0);

        $dispatcher->sendNow(
            'template.'.$this->templateCode.'.'.$businessId.'.'.md5($this->to),
            $sceneCode,
            'ticket',
            $businessId,
            [[
                'audience' => $audience,
                'account_id' => $accountId,
                'target_key' => $targetKey,
                'email' => $this->to,
                'mobile' => $mobile,
                'name' => (string) ($this->params['display_name'] ?? $this->to),
            ]],
            $this->params,
            $audience,
            $this->templateCode
        );
    }

    public function failed(\Throwable $exception): void
    {
        Log::warning('异步发送工单通知邮件失败', array_merge($this->context, [
            'to_email' => $this->to,
            'template_code' => $this->templateCode,
            'message' => $exception->getMessage(),
        ]));
    }
}
