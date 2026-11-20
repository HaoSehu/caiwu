<?php

declare(strict_types=1);

use Illuminate\Support\Facades\DB;

// 只允许 SQLite 内存样本；没有外部连接参数或 Laravel 应用启动过程。
if (PHP_SAPI !== 'cli' || ! class_exists(PDO::class) || PDO::getAvailableDrivers() !== ['sqlite']
    || $argc !== 2 || ! in_array($argv[1], ['a_first', 'b_first', 'split_and_zero'], true)) {
    fwrite(STDERR, "需要仅启用 pdo_sqlite 的 PHP CLI；参数为 a_first、b_first 或 split_and_zero。\n");
    exit(2);
}
$backend = dirname(__DIR__, 2);
require $backend.'/vendor/autoload.php';
require __DIR__.'/cash_snapshot_fixture.php';

$container = cashFixtureContainer(['driver' => 'sqlite', 'database' => ':memory:', 'foreign_key_constraints' => true]);
$databases = DB::select('PRAGMA database_list');
if (count($databases) !== 1 || $databases[0]->name !== 'main' || $databases[0]->file !== '') {
    throw new RuntimeException('只允许无文件的内存库');
}
DB::statement('CREATE TABLE users (id INTEGER PRIMARY KEY, password TEXT, deleted_at TEXT)');
DB::statement('CREATE TABLE orders (id INTEGER PRIMARY KEY, order_no TEXT, user_id INTEGER, type TEXT, amount NUMERIC, status INTEGER, paid_amount NUMERIC, paid_at TEXT, updated_at TEXT)');
DB::statement('CREATE TABLE invoices (id INTEGER PRIMARY KEY, user_id INTEGER, order_id INTEGER, invoice_no TEXT, type TEXT, amount NUMERIC, paid_amount NUMERIC, status INTEGER, trace_id TEXT, paid_at TEXT, updated_at TEXT)');
DB::statement('CREATE TABLE payments (id INTEGER PRIMARY KEY, invoice_id INTEGER, status INTEGER)');
foreach (['000004_create_finance_accounts', '000005_create_finance_ledger_entries', '000006_create_finance_funding_lots', '000007_create_finance_consumptions'] as $migration) {
    (require $backend.'/database/migrations/2026_10_20_'.$migration.'_table.php')->up();
}

$attempts = cashFixtureAttempts($argv[1]);
seedCashFixture($container, $argv[1], 'INV_');
foreach ($attempts as $id => $shouldSettle) {
    payCashFixture($container, $id, $shouldSettle);
}
DB::statement('PRAGMA query_only=ON');
echo json_encode(DB::transaction(fn () => readCashSnapshot($attempts)), JSON_THROW_ON_ERROR), "\n";
