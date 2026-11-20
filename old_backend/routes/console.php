<?php

use Illuminate\Support\Facades\Schedule;

/**
 * 唯一时钟源：Laravel Schedule 每分钟驱动一次全局心跳与队列消费。
 * 心跳负责按 15 分钟槽位规则去重派发定时任务，不再内联消费队列；
 * 队列由独立的 queue:drain 后台消费，二者互不阻塞（对应参考系统 cron/task 分离）。
 */
$shouldUseScheduleMutex = ! (
    PHP_OS_FAMILY === 'Windows'
    && (string) config('cache.default', 'file') === 'file'
);

config([
    'idc.schedule_runtime' => array_replace_recursive(
        (array) config('idc.schedule_runtime', []),
        [
            'mutex' => [
                'enabled' => $shouldUseScheduleMutex,
                'degraded' => ! $shouldUseScheduleMutex,
                'mode' => $shouldUseScheduleMutex ? 'without_overlapping' : 'degraded',
                'reason' => $shouldUseScheduleMutex ? '' : 'windows_file_cache_lock_unreliable',
                'cache_store' => (string) config('cache.default', 'file'),
                'os_family' => PHP_OS_FAMILY,
            ],
            'automation_config' => [
                'status' => 'loaded',
                'fallback_reason' => '',
            ],
        ],
    ),
]);

$heartbeat = Schedule::command('scheduler:heartbeat')
    ->everyMinute()
    ->name('scheduler-heartbeat');

// 队列消费与心跳解耦：queue:drain 在后台子进程中运行，长任务不会阻塞
// schedule:run 与心跳派发；drain 锁保证同一队列不并发消费。
Schedule::command('queue:drain')
    ->everyMinute()
    ->name('queue-drain')
    ->runInBackground();

// 存活探针与心跳解耦：即使心跳命令抛异常，探针仍能发现并告警。
Schedule::command('scheduler:liveness')
    ->everyMinute()
    ->name('scheduler-liveness');

// 优惠券活动发放与心跳解耦：活动时间按分钟级精度匹配（如每周五 18:05），
// 每 1 分钟后台执行一次；服务层 AutomationLog 幂等去重，重复执行安全。
Schedule::command('coupon:dispatch-due-campaigns')
    ->everyMinute()
    ->name('coupon-campaign-dispatch')
    ->runInBackground();

// 消息投递补投：数据库是待投递队列真源，Redis 只是加速通道；
// 每轮先把到期的 pending 任务推入队列，并回收过期租约（外部渠道记 unknown，不重发）。
Schedule::command('messages:dispatch')
    ->everyMinute()
    ->name('message-dispatch')
    ->runInBackground();

// 短信模块维护：智能检查（只告警）+ 购包补偿发放 + 资源包过期。
// 5 分钟一轮：告警判定窗口是「本小时」，5 分钟延迟对告警语义无影响；
// 补偿与过期都是幂等的，多跑一次不会重复发放或重复清零。
Schedule::command('sms:maintain')
    ->everyFiveMinutes()
    ->name('sms-maintain')
    ->runInBackground();

// 签名上游审核同步：MC 云异步审核，10 分钟一轮足够。
// 插件未启用时命令以 --scheduled 静默成功（上游账号没开通是常态，不该每分钟记失败）。
Schedule::command('sms:sync-signatures', ['--scheduled' => true, '--execute' => true])
    ->everyTenMinutes()
    ->name('sms-signature-sync')
    ->runInBackground();

if ($shouldUseScheduleMutex) {
    $heartbeat->withoutOverlapping(2);
}
