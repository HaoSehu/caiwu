<?php

declare(strict_types=1);

use App\Services\Finance\Core\FinanceAccountService;
use Illuminate\Database\Events\QueryExecuted;
use Illuminate\Events\Dispatcher;
use Illuminate\Support\Facades\DB;

// Private subprocess protocol for the disposable MySQL test. No DSN, option file or application bootstrap.
if (PHP_SAPI !== 'cli' || ! class_exists(PDO::class) || PDO::getAvailableDrivers() !== ['mysql'] || $argc !== 3
    || ! in_array($argv[1], ['install', 'seed', 'first', 'second', 'observe', 'shutdown'], true)
    || ! in_array($argv[2], ['a_first', 'b_first', 'first_credits'], true)) {
    fwrite(STDERR, "Run the mysql_baseline Go test with only pdo_mysql enabled.\n");
    exit(2);
}

function receiveFrame(): array
{
    $line = fgets(STDIN, 8192);
    if ($line === false) {
        throw new RuntimeException('Coordinator disconnected');
    }

    return json_decode($line, true, 8, JSON_THROW_ON_ERROR);
}

function sendFrame(array $frame): void
{
    echo json_encode($frame, JSON_THROW_ON_ERROR), "\n";
    fflush(STDOUT);
}

function requireFixture(bool $valid, string $message): void
{
    if (! $valid) {
        throw new RuntimeException($message);
    }
}

function verifyInstance(PDO $pdo, array $spec, ?string $database, string $user): void
{
    $row = $pdo->query('SELECT @@version AS version, @@server_uuid AS uuid, @@datadir AS dir, @@port AS port,
        @@bind_address AS addr, DATABASE() AS db, CURRENT_USER() AS account')->fetch(PDO::FETCH_OBJ);
    requireFixture(str_starts_with($row->version, '8.') && $row->uuid === $spec['uuid'] && (int) $row->port === $spec['port']
        && $row->addr === '127.0.0.1' && realpath($row->dir) === realpath($spec['dataDir'])
        && $row->db === $database && $row->account === $user.'@127.0.0.1', 'Unexpected instance, database or account');
}

function verifyMarker(PDO $pdo, string $token): void
{
    requireFixture($pdo->query('SELECT token FROM b00_marker')->fetchAll(PDO::FETCH_COLUMN) === [$token], 'Wrong database marker');
}

function observeWait(int $first, int $second): object
{
    $until = hrtime(true) + 8_000_000_000;
    do {
        $row = DB::selectOne(<<<'SQL'
            SELECT t.PROCESSLIST_ID AS waiting, u.PROCESSLIST_ID AS blocking,
                   l.OBJECT_NAME AS tableName, l.INDEX_NAME AS indexName, l.LOCK_TYPE AS lockType,
                   l.LOCK_MODE AS waitingMode, b.LOCK_MODE AS blockingMode, l.LOCK_DATA AS rowKey
              FROM performance_schema.data_lock_waits w
              JOIN performance_schema.threads t ON t.THREAD_ID = w.REQUESTING_THREAD_ID
              JOIN performance_schema.threads u ON u.THREAD_ID = w.BLOCKING_THREAD_ID
              JOIN performance_schema.data_locks l ON l.ENGINE = w.ENGINE AND l.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
              JOIN performance_schema.data_locks b ON b.ENGINE = w.ENGINE AND b.ENGINE_LOCK_ID = w.BLOCKING_ENGINE_LOCK_ID
             WHERE t.PROCESSLIST_ID = ? AND u.PROCESSLIST_ID = ? AND w.ENGINE = 'INNODB'
               AND l.OBJECT_SCHEMA = DATABASE() AND b.OBJECT_SCHEMA = l.OBJECT_SCHEMA
               AND b.OBJECT_NAME = l.OBJECT_NAME AND b.INDEX_NAME = l.INDEX_NAME
               AND l.LOCK_STATUS = 'WAITING' AND b.LOCK_STATUS = 'GRANTED'
            SQL, [$second, $first]);
        if ($row !== null) {
            return $row;
        }
        usleep(25_000);
    } while (hrtime(true) < $until);

    throw new RuntimeException('No matching InnoDB wait edge observed');
}

[$script, $mode, $scenario] = $argv;
$firstCredits = $scenario === 'first_credits';
$spec = receiveFrame();
$token = $spec['token'];
$root = dirname($spec['dataDir']);
requireFixture(preg_match('/^[a-f0-9]{16}$/D', $token) === 1 && basename($root) === 'b00_'.$token
    && basename($spec['dataDir']) === 'data' && file_get_contents($root.'/marker') === $token
    && (int) file_get_contents($spec['dataDir'].'/b00.pid') === $spec['pid'] && $spec['pid'] > 0
    && (parse_ini_file($spec['dataDir'].'/auto.cnf')['server-uuid'] ?? '') === $spec['uuid']
    && is_int($spec['port']) && $spec['port'] >= 1024 && $spec['port'] <= 65535, 'Unverified local fixture');

$database = 'b00_'.$token.'_'.$scenario;
$user = match ($mode) {
    'install', 'shutdown' => 'b00_loader',
    'observe' => 'b00_reader',
    default => 'b00_writer',
};
if ($user === 'b00_loader') {
    $pdo = new PDO('mysql:host=127.0.0.1;port='.$spec['port'].';charset=utf8mb4', $user, $spec['password'], [
        PDO::ATTR_ERRMODE => PDO::ERRMODE_EXCEPTION, PDO::MYSQL_ATTR_MULTI_STATEMENTS => $mode === 'install',
    ]);
    verifyInstance($pdo, $spec, null, $user);
    if ($mode === 'shutdown') {
        $pdo->exec('SHUTDOWN');
        exit(0);
    }
    // No IF NOT EXISTS: refuse to load over any existing schema, even on this instance.
    $pdo->exec("CREATE DATABASE `{$database}` CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci");
    $pdo->exec("USE `{$database}`");
    verifyInstance($pdo, $spec, $database, $user);
    requireFixture($pdo->query('SHOW TABLES')->fetchAll() === [], 'Database not empty');
    $pdo->exec('CREATE TABLE b00_marker (token CHAR(16) PRIMARY KEY) ENGINE=InnoDB');
    $pdo->prepare('INSERT INTO b00_marker VALUES (?)')->execute([$token]);
    verifyMarker($pdo, $token);
    $schema = file_get_contents(dirname(__DIR__, 2).'/database/schema/mysql-schema.sql');
    $stmt = $pdo->query($schema);
    while ($stmt->nextRowset()) {
        // Advance through the dump so later SQL errors are not mistaken for a successful install.
    }
    $stmt->closeCursor();
    verifyMarker($pdo, $token);
    $tables = ['users', 'finance_accounts', 'finance_ledger_entries', 'finance_funding_lots'];
    if (! $firstCredits) {
        array_push($tables, 'orders', 'invoices', 'payments', 'finance_consumptions');
    }
    foreach ($tables as $table) {
        $pdo->exec("GRANT INSERT, UPDATE ON `{$database}`.`{$table}` TO 'b00_writer'@'127.0.0.1'");
    }
    exit(0);
}

require dirname(__DIR__, 2).'/vendor/autoload.php';
require __DIR__.'/cash_snapshot_fixture.php';
$container = cashFixtureContainer(['driver' => 'mysql', 'host' => '127.0.0.1', 'port' => $spec['port'],
    'database' => $database, 'username' => $user, 'password' => $spec['password'], 'charset' => 'utf8mb4',
    'collation' => 'utf8mb4_unicode_ci', 'options' => [PDO::MYSQL_ATTR_MULTI_STATEMENTS => false]]);
$connection = DB::connection();
$connection->setReconnector(static fn () => throw new RuntimeException('Fixture connection lost'));
$pdo = $connection->getPdo();
verifyInstance($pdo, $spec, $database, $user);
verifyMarker($pdo, $token);
$connectionId = (int) $pdo->query('SELECT CONNECTION_ID()')->fetchColumn();
$attempts = cashFixtureAttempts($scenario);
if ($mode === 'seed') {
    seedCashFixture($container, $scenario, 'INV_'.substr($token, 0, 8).'_'.$scenario[0].'_');
    exit(0);
}
if ($mode === 'observe') {
    DB::statement('SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY');
    $opening = DB::transaction(static function () use ($container, $firstCredits, $attempts): array {
        if (! $firstCredits) {
            return readCashSnapshot(array_fill_keys(array_keys($attempts), false));
        }
        // An absent account cannot be represented by a synthetic zero-balance CashSnapshot.
        $userId = (int) DB::table('users')->sole()->id;
        requireFixture($container->make(FinanceAccountService::class)->balanceCents($userId) === 0, 'Opening balance is not zero');
        foreach (['finance_accounts', 'finance_ledger_entries', 'finance_funding_lots', 'finance_consumptions'] as $table) {
            requireFixture(! DB::table($table)->exists(), 'Expected empty '.$table);
        }

        return ['unopenedUserId' => $userId];
    });
    sendFrame(['observer' => $connectionId, 'opening' => $opening]);
    $workers = receiveFrame();
    sendFrame((array) observeWait($workers['first'], $workers['second']));
    requireFixture(receiveFrame() === ['readCommitted' => true], 'Final read not authorized');
    sendFrame(DB::transaction(fn () => readCashSnapshot($attempts)));
    exit(0);
}

$holds = $mode === 'first';
if ($firstCredits) {
    $amountCents = $holds ? 4000 : 6000;
    $subject = 'recharge_'.$amountCents;
} else {
    $id = $holds ? array_key_first($attempts) : array_key_last($attempts);
    $subject = DB::table('invoices')->where('id', $id)->sole()->invoice_no;
}
$ready = ['connectionId' => $connectionId, 'subject' => $subject];
if ($holds) {
    $connection->setEventDispatcher(new Dispatcher($container));
    $paused = false;
    DB::listen(static function (QueryExecuted $event) use (&$paused, $ready): void {
        if (! $paused && str_contains($event->sql, 'from `users`') && str_ends_with($event->sql, 'for update')) {
            requireFixture($event->connection->transactionLevel() === 1, 'User lock outside cash transaction');
            $paused = true;
            sendFrame($ready);
            requireFixture(receiveFrame() === ['release' => true], 'Lock release not authorized');
        }
    });
} else {
    sendFrame($ready);
}
if ($firstCredits) {
    $credit = $container->make(FinanceAccountService::class)->credit(7, $amountCents, 'recharge');
    sendFrame(['accountId' => (string) $credit->accountId, 'entryId' => (string) $credit->entryId, 'balanceCents' => $credit->balanceCents]);
} else {
    sendFrame(['calls' => payCashFixture($container, $id, $holds)]);
}
