<?php

declare(strict_types=1);

use Illuminate\Contracts\Console\Kernel;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 退役表数据归档（一次性脚本，产物进 storage/app/archives/，不入库）。
 * 用法：php backend/scripts/archive_retired_tables.php [--execute]
 * 默认 dry-run，只报告行数与目标路径。
 */
define('LARAVEL_START', microtime(true));

$basePath = dirname(__DIR__);

require $basePath.'/vendor/autoload.php';

$app = require $basePath.'/bootstrap/app.php';
$app->make(Kernel::class)->bootstrap();

$archivesDir = $basePath.'/storage/app/archives';

$execute = in_array('--execute', $argv, true);
$dir = $archivesDir;
$tables = ['operation_logs', 'product_groups', 'agent_applications'];

if (! is_dir($dir) && $execute && ! mkdir($dir, 0750, true) && ! is_dir($dir)) {
    fwrite(STDERR, "无法创建归档目录：$dir\n");
    exit(1);
}

$summary = [];
foreach ($tables as $table) {
    if (! Schema::hasTable($table)) {
        $summary[] = [$table, 'MISSING', 0, '-'];

        continue;
    }
    $count = (int) DB::table($table)->count();
    $file = $dir.'/'.$table.'_'.date('Ymd_His').'.json';
    if ($execute && $count > 0) {
        $fh = fopen($file, 'w');
        if ($fh === false) {
            fwrite(STDERR, "无法写入 $file\n");
            exit(1);
        }
        fwrite($fh, '[');
        $first = true;
        foreach (DB::table($table)->orderBy('id')->cursor() as $row) {
            if (! $first) {
                fwrite($fh, ",\n");
            }
            fwrite($fh, json_encode($row, JSON_UNESCAPED_UNICODE | JSON_UNESCAPED_SLASHES));
            $first = false;
        }
        fwrite($fh, "]\n");
        fclose($fh);
        $size = is_file($file) ? filesize($file) : 0;
        $summary[] = [$table, 'ARCHIVED', $count, $file.' ('.$size.' bytes)'];
    } elseif ($execute) {
        $summary[] = [$table, 'EMPTY-SKIP', 0, '-'];
    } else {
        $summary[] = [$table, 'DRY-RUN', $count, $file];
    }
}

echo ($execute ? '执行' : 'dry-run')." 归档结果：\n";
foreach ($summary as [$t, $status, $c, $path]) {
    printf("  %-22s %-10s %6d  %s\n", $t, $status, $c, $path);
}
