<?php

declare(strict_types=1);

namespace App\Console\Commands;

use App\Models\SmsAccount;
use App\Models\SmsPackTransaction;
use App\Models\SmsResourcePack;
use App\Services\Sms\SmsAnomalyService;
use App\Services\Sms\SmsPackageGrantService;
use Illuminate\Console\Command;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Log;

/**
 * 短信模块定时任务（单个命令覆盖三件事，避免三个新调度项抢同一时间槽）。
 *
 * 1. --anomaly：逐个启用智能检查的租户跑四类规则（只写事件 + 发通知，不改发送结果）；
 * 2. --grant：扫描「已付 + kind=sms_package + 无资源包」的账单并补发放；
 * 3. --expire：把已过期但仍有剩余的包置为 expired 并把剩余清零（写 expire 流水，不退款）。
 *
 * 为什么合在一个命令里：三者都是「低频、幂等、失败可重跑」，拆成三个命令需要
 * 三份调度登记与三条运维手册条目，收益为零。默认参数执行全部三项。
 */
class SmsMaintenanceCommand extends Command
{
    protected $signature = 'sms:maintain
        {--anomaly : 只跑智能检查}
        {--grant : 只补发放已付账单的资源包}
        {--expire : 只处理过期资源包}
        {--limit=200 : 单次每类最多处理的租户/账单数}';

    protected $description = '短信模块维护：智能检查扫描、购包补偿发放、资源包过期处理';

    public function handle(SmsAnomalyService $anomaly, SmsPackageGrantService $grant): int
    {
        $limit = max(1, (int) $this->option('limit'));
        $only = array_filter([
            'anomaly' => (bool) $this->option('anomaly'),
            'grant' => (bool) $this->option('grant'),
            'expire' => (bool) $this->option('expire'),
        ]);
        $runAll = $only === [];

        $exitCode = self::SUCCESS;

        if ($runAll || isset($only['anomaly'])) {
            $created = $this->runAnomaly($anomaly, $limit);
            $this->line(sprintf('智能检查：扫描租户后新建 %d 条异常事件。', $created));
        }

        if ($runAll || isset($only['grant'])) {
            $granted = $this->runGrant($grant, $limit);
            $this->line(sprintf('购包补偿：补发放 %d 个资源包。', $granted));
        }

        if ($runAll || isset($only['expire'])) {
            $expired = $this->expirePacks($limit);
            $this->line(sprintf('资源包过期：处理 %d 个已过期包。', $expired));
        }

        return $exitCode;
    }

    private function runAnomaly(SmsAnomalyService $anomaly, int $limit): int
    {
        $created = 0;

        SmsAccount::query()
            ->where('smart_check_enabled', true)
            ->where('status', SmsAccount::STATUS_ACTIVE)
            ->orderBy('id')
            ->limit($limit)
            ->get()
            ->each(function (SmsAccount $account) use ($anomaly, &$created): void {
                try {
                    $created += $anomaly->evaluate($account);
                } catch (\Throwable $exception) {
                    // 单个租户失败不能中断整轮：其它租户的告警不该被一条脏数据拖住
                    Log::warning('[短信智能检查] 单租户判定失败', [
                        'user_id' => (int) $account->user_id,
                        'message' => $exception->getMessage(),
                        'exception' => $exception::class,
                    ]);
                }
            });

        return $created;
    }

    private function runGrant(SmsPackageGrantService $grant, int $limit): int
    {
        $granted = 0;

        foreach ($grant->findPaidInvoicesWithoutPack($limit) as $invoice) {
            try {
                if ($grant->grantForPaidInvoice($invoice) !== null) {
                    $granted++;
                }
            } catch (\Throwable $exception) {
                Log::error('[短信资源包] 补发放失败', [
                    'invoice_id' => (int) $invoice->id,
                    'message' => $exception->getMessage(),
                    'exception' => $exception::class,
                ]);
            }
        }

        return $granted;
    }

    /**
     * 过期处理：只有「已过期且仍有剩余」的包需要动，耗尽的不处理。
     *
     * 剩余清零而不是保留：过期的条数不可用，留在 remaining_count 里会污染
     * 「可用余量」的统计口径；写一条 expire 流水保住审计链（不退款）。
     */
    private function expirePacks(int $limit): int
    {
        $packs = SmsResourcePack::query()
            ->where('status', SmsResourcePack::STATUS_ACTIVE)
            ->where('remaining_count', '>', 0)
            ->where('expires_at', '<=', now())
            ->orderBy('id')
            ->limit($limit)
            ->get();

        $processed = 0;

        foreach ($packs as $pack) {
            DB::transaction(function () use ($pack, &$processed): void {
                /** @var SmsResourcePack|null $locked */
                $locked = SmsResourcePack::query()->lockForUpdate()->find((int) $pack->id);

                if (! $locked instanceof SmsResourcePack || $locked->status !== SmsResourcePack::STATUS_ACTIVE) {
                    return;
                }

                $remaining = (int) $locked->remaining_count;

                $locked->forceFill([
                    'remaining_count' => 0,
                    'status' => SmsResourcePack::STATUS_EXPIRED,
                ])->save();

                if ($remaining > 0) {
                    SmsPackTransaction::query()->create([
                        'pack_id' => (int) $locked->id,
                        'user_id' => (int) $locked->user_id,
                        'type' => SmsPackTransaction::TYPE_EXPIRE,
                        'delta_count' => -$remaining,
                        'count_after' => 0,
                        'message_id' => null,
                        'operator_type' => 'system',
                        'operator_id' => null,
                        'remark' => '资源包到期，剩余条数失效（不退款）',
                        'created_at' => now(),
                    ]);
                }

                $processed++;
            });
        }

        return $processed;
    }
}
