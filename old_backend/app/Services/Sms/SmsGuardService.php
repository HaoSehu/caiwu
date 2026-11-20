<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Models\SmsAccount;
use App\Models\SmsGuardEvent;
use App\Models\SmsMessageRecipient;
use App\Support\Cache\VolatileStore;
use App\Support\PhoneMasker;
use Illuminate\Cache\ArrayStore;
use Illuminate\Cache\DatabaseStore;
use Illuminate\Cache\RedisStore;
use Illuminate\Contracts\Cache\Repository;
use Illuminate\Support\Carbon;

/**
 * 防刷设置（**拦截型**，发送前置同步执行）。
 *
 * 与智能检查的分工（务必不要混）：
 * - 本服务在调用上游之前逐号判定，命中即「不发送、不计费」，并在
 *   sms_message_recipients 记 status=blocked / blocked_by=anti_abuse + 原因码；
 * - 智能检查（SmsAnomalyService）在发送**之后**异步判定，只发邮件、不改结果。
 *
 * 计数存储：优先 Redis（原子 INCR / SET NX），不可用时降级到数据库
 * sms_guard_events 按时间窗计数——宁可慢一点，也不能在缓存故障时失去拦截能力。
 *
 * 规则（0 = 不限）：
 * - 同号最小间隔（默认 30 秒）；
 * - 同号每小时上限（默认 5）与每天上限（默认 10）；
 * - 本账号每天上限（默认 0=不限），命中时整批拒绝。
 */
class SmsGuardService
{
    /** 计数键前缀；测试与运维清理按此前缀整组删除。 */
    private const KEY_PREFIX = 'sms-guard';

    /** 降级窗口：Redis 完全不可用时的最长回看（避免全表扫描）。 */
    private const FALLBACK_LOOKBACK_HOURS = 48;

    /**
     * 规则文案（用户端、管理端、开放 API reason_text 共用一份，避免三处漂移）。
     *
     * @return array<string, string>
     */
    public static function ruleLabels(): array
    {
        return [
            SmsGuardEvent::RULE_INTERVAL => '同一号码发送过于频繁，请稍后再试',
            SmsGuardEvent::RULE_PHONE_HOUR => '该号码一小时内发送次数已达上限',
            SmsGuardEvent::RULE_PHONE_DAY => '该号码今日发送次数已达上限',
            SmsGuardEvent::RULE_ACCOUNT_DAY => '本账号今日发送量已达上限',
        ];
    }

    /**
     * 单号码判定：间隔 → 小时 → 天（顺序即优先级，先命中的原因更贴近用户直觉）。
     *
     * @return array{allowed: bool, reason_code: string, reason_text: string, limit_value: int, current_value: int}
     */
    public function checkPhone(int $userId, SmsAccount $account, string $phone): array
    {
        if (! (bool) $account->anti_abuse_enabled) {
            return $this->allow();
        }

        $hash = SmsMessageRecipient::hashPhone($phone);
        $masked = PhoneMasker::mask($phone);

        $interval = max(0, (int) $account->anti_abuse_interval_seconds);
        if ($interval > 0 && $this->intervalHit($userId, $hash)) {
            return $this->deny($userId, SmsGuardEvent::RULE_INTERVAL, $interval, 1, $hash, $masked);
        }

        $hourLimit = max(0, (int) $account->anti_abuse_phone_hour_limit);
        if ($hourLimit > 0) {
            $count = $this->countInWindow($userId, $hash, 'hour');
            if ($count >= $hourLimit) {
                return $this->deny($userId, SmsGuardEvent::RULE_PHONE_HOUR, $hourLimit, $count, $hash, $masked);
            }
        }

        $dayLimit = max(0, (int) $account->anti_abuse_phone_day_limit);
        if ($dayLimit > 0) {
            $count = $this->countInWindow($userId, $hash, 'day');
            if ($count >= $dayLimit) {
                return $this->deny($userId, SmsGuardEvent::RULE_PHONE_DAY, $dayLimit, $count, $hash, $masked);
            }
        }

        return $this->allow();
    }

    /**
     * 账号日上限判定：本批全部号码都算，剩余额度不足该批则整批拒绝。
     *
     * @return array{allowed: bool, reason_code: string, reason_text: string, limit_value: int, current_value: int}
     */
    public function checkAccountDaily(int $userId, SmsAccount $account, int $batchSize): array
    {
        if (! (bool) $account->anti_abuse_enabled) {
            return $this->allow();
        }

        $limit = max(0, (int) $account->anti_abuse_account_day_limit);
        if ($limit <= 0) {
            return $this->allow();
        }

        $current = $this->accountCountToday($userId);
        if ($current + max(0, $batchSize) > $limit) {
            return $this->deny($userId, SmsGuardEvent::RULE_ACCOUNT_DAY, $limit, $current, '', '');
        }

        return $this->allow();
    }

    /**
     * 成功发送后占用间隔窗口（只有真正发出去才占用，被拦的号码不占）。
     */
    public function recordPhoneHit(int $userId, string $phone): void
    {
        $hash = SmsMessageRecipient::hashPhone($phone);
        $cache = $this->cache();

        // 间隔：SET NX EX，天然幂等且不会把窗口越推越远
        $cache->put($this->key($userId, 'interval', $hash), 1, max(1, (int) config('sms.guard.interval_ttl_seconds', 3600)));

        // 窗口计数必须自带过期：裸 INCRBY 不会过期，号码/账号一旦累计到上限就永久被拦，
        // 且 countInWindow 只要读到 >0 就用缓存值，永远不会回落到按时间窗过滤的数据库计数。
        // 有效期取窗口本身（小时桶 1 小时、日桶到今日 24 点），多留一点余量避免临界丢失。
        //
        // 注意：这里只累加「号码维度」的两个计数。账号日额度由 recordAccountHits 统一累加，
        // 若这里也加 account_day，一个 10 条的批次会把账号计数抬到 20，限额提前一半耗尽。
        $this->bumpCounter($this->key($userId, 'hour', $hash), 1, 3600 + 60);
        $this->bumpCounter($this->key($userId, 'day', $hash), 1, $this->secondsUntilDayEnd());
    }

    /**
     * 账号级批量占用（一次成功的批次按实际成功条数累加）。
     */
    public function recordAccountHits(int $userId, int $count): void
    {
        if ($count <= 0) {
            return;
        }

        $this->bumpCounter($this->key($userId, 'account_day', 'all'), $count, $this->secondsUntilDayEnd());
    }

    /**
     * 自增计数并保证键有到期时间。
     *
     * 固定窗口语义：先 INCRBY，再只在「键永不过期」时补一次窗口到期时间。
     * 不能每次自增都刷新 TTL——那会让窗口被不断往后推，等于永远不清零。
     */
    private function bumpCounter(string $key, int $delta, int $ttlSeconds): void
    {
        $cache = $this->cache();
        $cache->increment($key, $delta);

        $ttl = max(1, $ttlSeconds);

        try {
            $store = $cache->getStore();

            if ($store instanceof RedisStore) {
                $connection = $store->connection();
                // TTL -1 = 键存在但永不过期（历史裸 INCRBY 留下的），此时补上窗口到期时间；
                // 已有正 TTL 时不动，保持固定窗口语义。用 TTL 判断而非 EXPIRE NX，
                // 后者要 phpredis 6+，而部署基线不保证。
                if ((int) $connection->ttl($key) < 0) {
                    $connection->expire($key, $ttl);
                }
            } elseif ($store instanceof ArrayStore) {
                if ($this->arrayStoreTtl($store, $key) <= 0) {
                    // Array 只是测试替身：把当前值读回并以带 TTL 的方式写回即可
                    $cache->put($key, (int) $cache->get($key, 0), $ttl);
                }
            } elseif ($store instanceof DatabaseStore) {
                $cache->add($key, 0, $ttl);
            }
        } catch (\Throwable) {
            // 缓存实现差异或连接异常不应阻断发送；最坏情况回到「计数值累积」的旧语义
        }
    }

    /**
     * 读取 ArrayStore 条目的剩余 TTL（秒）；0 表示永不过期或不存在。
     */
    private function arrayStoreTtl(ArrayStore $store, string $key): int
    {
        $storage = (function (): array {
            return $this->storage;
        })->call($store);

        $expiresAt = (float) ($storage[$key]['expiresAt'] ?? 0);

        return $expiresAt <= 0 ? 0 : max(0, (int) ($expiresAt - microtime(true)));
    }

    /**
     * 距今日结束的秒数（+60 秒余量）：日窗口计数在这个时点自然重置。
     */
    private function secondsUntilDayEnd(): int
    {
        return max(60, (int) now()->diffInSeconds(now()->endOfDay()) + 60);
    }

    private function intervalHit(int $userId, string $hash): bool
    {
        return $this->cache()->has($this->key($userId, 'interval', $hash));
    }

    /**
     * 窗口内计数：Redis 优先，异常/空值时回落到数据库事件表。
     */
    private function countInWindow(int $userId, string $hash, string $window): int
    {
        try {
            $value = (int) $this->cache()->get($this->key($userId, $window, $hash), 0);
            if ($value > 0) {
                return $value;
            }
        } catch (\Throwable) {
            // 缓存层故障不阻断判定，继续走数据库兜底
        }

        $since = $window === 'hour' ? now()->subHour() : now()->startOfDay();

        return (int) SmsGuardEvent::query()
            ->where('user_id', $userId)
            ->where('scope', SmsGuardEvent::SCOPE_PHONE)
            ->where('recipient_hash', $hash)
            ->where('hit_at', '>=', $since)
            ->where('hit_at', '>=', now()->subHours(self::FALLBACK_LOOKBACK_HOURS))
            ->count() + $this->fallbackRecipientCount($userId, $hash, $since);
    }

    /**
     * 降级计数：从发送明细里数「真正发出去的条数」（不含被拦的）。
     *
     * 事件表只记「被拦」，所以仅靠它数不出「已发多少」；这里把成功明细也纳入，
     * 否则缓存清空后限额会被重置。
     */
    private function fallbackRecipientCount(int $userId, string $hash, Carbon $since): int
    {
        return (int) SmsMessageRecipient::query()
            ->where('recipient_hash', $hash)
            ->where('status', SmsMessageRecipient::STATUS_SUCCESS)
            ->where('created_at', '>=', $since)
            ->count();
    }

    private function accountCountToday(int $userId): int
    {
        try {
            $value = (int) $this->cache()->get($this->key($userId, 'account_day', 'all'), 0);
            if ($value > 0) {
                return $value;
            }
        } catch (\Throwable) {
            // 继续走数据库兜底
        }

        return (int) SmsMessageRecipient::query()
            ->whereHas('batch', fn ($query) => $query->where('user_id', $userId))
            ->where('status', SmsMessageRecipient::STATUS_SUCCESS)
            ->where('created_at', '>=', now()->startOfDay())
            ->count();
    }

    /**
     * @return array{allowed: bool, reason_code: string, reason_text: string, limit_value: int, current_value: int}
     */
    private function allow(): array
    {
        return [
            'allowed' => true,
            'reason_code' => '',
            'reason_text' => '',
            'limit_value' => 0,
            'current_value' => 0,
        ];
    }

    /**
     * @return array{allowed: bool, reason_code: string, reason_text: string, limit_value: int, current_value: int}
     */
    private function deny(
        int $userId,
        string $ruleCode,
        int $limit,
        int $current,
        string $hash,
        string $masked,
    ): array {
        $scope = $ruleCode === SmsGuardEvent::RULE_ACCOUNT_DAY
            ? SmsGuardEvent::SCOPE_ACCOUNT
            : SmsGuardEvent::SCOPE_PHONE;

        // 命中即落事件：这是用户端「为什么被拦」与客服排障的唯一依据
        SmsGuardEvent::query()->create([
            'user_id' => $userId,
            'batch_id' => null,
            'scope' => $scope,
            'rule_code' => $ruleCode,
            'recipient_hash' => $hash,
            'recipient_masked' => $masked,
            'limit_value' => $limit,
            'current_value' => $current,
            'hit_at' => now(),
        ]);

        return [
            'allowed' => false,
            'reason_code' => $ruleCode,
            'reason_text' => self::ruleLabels()[$ruleCode] ?? '发送已被限流',
            'limit_value' => $limit,
            'current_value' => $current,
        ];
    }

    private function cache(): Repository
    {
        return VolatileStore::store();
    }

    private function key(int $userId, string $window, string $hash): string
    {
        return self::KEY_PREFIX.':'.$userId.':'.$window.':'.$hash;
    }
}
