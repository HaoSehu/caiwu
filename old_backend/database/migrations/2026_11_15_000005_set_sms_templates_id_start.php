<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 模板 ID 从 100001 起分配（2026-11-15）。
 *
 * 既然模板改成用 ID 引用，这个 ID 就是租户在列表/发送接口里要念出来的数字：
 * 从 1 开始既短得像序号、又容易和租户 ID / 消息 ID 混淆。
 * 统一从 100001 起分配，与平台通知短信的模板编号（100001~100045）同一观感，
 * 但两套编号互不相关：这里只是自增起点，不承诺语义。
 *
 * 已存在的行（只有开发期测试数据，全表 id < 100001）按原顺序重排到 100001 起，
 * 同步迁移 `sms_messages.template_id` 引用；已经出现 ≥100001 的行时不动数据，只调自增起点。
 */
return new class extends Migration
{
    private const START = 100001;

    public function up(): void
    {
        if (! Schema::hasTable('sms_templates')) {
            return;
        }

        $maxId = (int) DB::table('sms_templates')->max('id');

        if ($maxId > 0 && $maxId < self::START) {
            $ids = DB::table('sms_templates')->orderBy('id')->pluck('id')->all();
            $hasMessages = Schema::hasTable('sms_messages');

            DB::transaction(function () use ($ids, $hasMessages): void {
                $next = self::START;

                foreach ($ids as $id) {
                    $newId = $next++;

                    if ((int) $id === $newId) {
                        continue;
                    }

                    if ($hasMessages) {
                        DB::table('sms_messages')
                            ->where('template_id', (int) $id)
                            ->update(['template_id' => $newId]);
                    }

                    DB::table('sms_templates')->where('id', (int) $id)->update(['id' => $newId]);
                }
            });
        }

        $nextId = max(self::START, (int) DB::table('sms_templates')->max('id') + 1);

        DB::statement('ALTER TABLE `sms_templates` AUTO_INCREMENT = '.$nextId);
    }

    public function down(): void
    {
        // 已分配的 ID 不回退：回滚只需把自增起点调回 1，存量数据的引用关系仍自洽。
        if (! Schema::hasTable('sms_templates')) {
            return;
        }

        DB::statement('ALTER TABLE `sms_templates` AUTO_INCREMENT = 1');
    }
};
