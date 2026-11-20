<?php

declare(strict_types=1);

namespace App\Console\Commands;

use Illuminate\Console\Command;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 支付域结构缺陷巡检（只读，不改数据）。
 *
 * 覆盖两项已知缺陷的「应用层兜底 + 可观测」：
 *
 * 1. **三元唯一键覆盖不足**（DB-06）
 *    `payments_plugin_trade_unique(plugin_id, gateway_key, trade_no)` 因两个前导列可空
 *    而只对三元全非空的行生效。实测 472 行里只有 138 行（29%）受 DB 级保护；其余
 *    （手工入账等）只靠应用层 exists 检查。本巡检报告覆盖率与「同三元重复」事实。
 *    结构性修复（部分唯一约束/生成列）需动 payments 唯一键，属结构改造，未执行。
 *
 * 2. **订单实收投影漂移**（DB-18 / 2-2A）
 *    `orders.paid_amount` 是账单实收的投影（单一写者 TradeLifecycleService）。
 *    历史数据存在与关联账单合计不一致的行（实测 28 例，全部在 2026-03 之前，
 *    切换日 2026-11-06 之后为 0）。本巡检按时间窗口区分「历史遗留」与「新发生漂移」，
 *    后者才需要立即处理。
 *
 * 3. **`payments.order_id` 冗余列不一致**（DB-06 相邻）
 *    该列模型已标 @deprecated，推荐经 payment → invoice → order 追溯。本巡检报告
 *    「payments.order_id 与 invoices.order_id 不一致」的行数，为后续停止写入/删列提供依据。
 *
 * 退出码：默认 0（只报告）；`--strict` 时若存在「切换日之后的新增漂移」返回失败。
 * 历史遗留不计入 strict——否则存量数据会让告警永久红灯。
 */
class AuditPaymentStructureCommand extends Command
{
    protected $signature = 'finance:audit-payment-structure
        {--json : 以 JSON 输出结果}
        {--strict : 存在切换日之后的投影漂移时返回非零退出码}
        {--since=2026-11-06 : 切换日，晚于该日期的漂移才算新增}';

    protected $description = '只读巡检支付域结构缺陷：三元唯一键覆盖、订单实收投影漂移、payments.order_id 冗余列';

    public function handle(): int
    {
        $since = trim((string) $this->option('since'));
        $report = $this->buildReport($since);

        if ((bool) $this->option('json')) {
            $this->line(json_encode($report, JSON_UNESCAPED_UNICODE | JSON_UNESCAPED_SLASHES | JSON_PRETTY_PRINT));
        } else {
            $this->renderText($report);
        }

        if ((bool) $this->option('strict') && (int) $report['summary']['order_paid_drift_since_cutover'] > 0) {
            return self::FAILURE;
        }

        return self::SUCCESS;
    }

    /**
     * @return array<string, mixed>
     */
    private function buildReport(string $since): array
    {
        $total = (int) DB::table('payments')->count();
        $protected = (int) DB::table('payments')
            ->whereNotNull('plugin_id')
            ->whereNotNull('gateway_key')
            ->whereNotNull('trade_no')
            ->count();

        // 受保护子集里是否有重复三元组（DB 唯一键未覆盖含 NULL 的行，这里是应用层事实）
        $dupGroups = DB::select(
            'SELECT plugin_id, gateway_key, trade_no, COUNT(*) c
             FROM payments
             WHERE plugin_id IS NOT NULL AND gateway_key IS NOT NULL AND trade_no IS NOT NULL
             GROUP BY plugin_id, gateway_key, trade_no
             HAVING COUNT(*) > 1
             ORDER BY c DESC
             LIMIT 10'
        );

        $orderDriftTotal = (int) DB::selectOne(
            'SELECT COUNT(*) c FROM orders o
             WHERE ABS(COALESCE(o.paid_amount,0) - COALESCE((SELECT SUM(i.paid_amount) FROM invoices i WHERE i.order_id=o.id),0)) > 0.011'
        )->c;

        $orderDriftNew = 0;
        if (Schema::hasColumn('orders', 'created_at')) {
            $orderDriftNew = (int) DB::selectOne(
                'SELECT COUNT(*) c FROM orders o
                 WHERE o.created_at >= ?
                   AND ABS(COALESCE(o.paid_amount,0) - COALESCE((SELECT SUM(i.paid_amount) FROM invoices i WHERE i.order_id=o.id),0)) > 0.011',
                [$since]
            )->c;
        }

        $orderIdMismatch = (int) DB::selectOne(
            'SELECT COUNT(*) c FROM payments p
             JOIN invoices i ON i.id = p.invoice_id
             WHERE p.order_id IS NOT NULL AND i.order_id IS NOT NULL AND p.order_id <> i.order_id'
        )->c;

        $orderIdNullButInvoiceHas = (int) DB::selectOne(
            'SELECT COUNT(*) c FROM payments p
             JOIN invoices i ON i.id = p.invoice_id
             WHERE p.order_id IS NULL AND i.order_id IS NOT NULL'
        )->c;

        return [
            'dry_run' => true,
            'checked_at' => now()->toDateTimeString(),
            'cutover_since' => $since,
            'summary' => [
                'payments_total' => $total,
                'unique_key_protected_rows' => $protected,
                'unique_key_coverage_pct' => $total > 0 ? round($protected / $total * 100, 1) : 0.0,
                'unique_key_duplicate_groups' => count($dupGroups),
                'order_paid_drift_total' => $orderDriftTotal,
                'order_paid_drift_since_cutover' => $orderDriftNew,
                'payment_order_id_mismatch' => $orderIdMismatch,
                'payment_order_id_null_but_invoice_has' => $orderIdNullButInvoiceHas,
            ],
            'samples' => [
                'unique_key_duplicates' => $dupGroups,
            ],
        ];
    }

    /**
     * @param  array<string, mixed>  $report
     */
    private function renderText(array $report): void
    {
        $s = $report['summary'];
        $this->info('支付域结构缺陷巡检');
        $this->line('- 支付单总数: '.$s['payments_total']);
        $this->line('- 三元唯一键受 DB 保护: '.$s['unique_key_protected_rows'].' 行（'.$s['unique_key_coverage_pct'].'%）');
        $this->line('- 受保护子集中的重复三元组: '.$s['unique_key_duplicate_groups']);
        $this->line('- 订单实收投影漂移: '.$s['order_paid_drift_total'].' 行；其中切换日（'.$report['cutover_since'].'）之后: '.$s['order_paid_drift_since_cutover'].' 行');
        $this->line('- payments.order_id 与账单不一致: '.$s['payment_order_id_mismatch']);
        $this->line('- payments.order_id 为空但账单有: '.$s['payment_order_id_null_but_invoice_has']);

        if ($s['unique_key_duplicate_groups'] > 0) {
            $this->newLine();
            $this->warn('存在重复三元组（DB 唯一键未覆盖，需人工核对手工入账）：');
            foreach ($report['samples']['unique_key_duplicates'] as $dup) {
                $this->line(sprintf(
                    '  plugin_id=%s gateway_key=%s trade_no=%s × %d',
                    $dup->plugin_id ?? 'NULL',
                    $dup->gateway_key ?? 'NULL',
                    $dup->trade_no,
                    $dup->c
                ));
            }
        }
    }
}
