<?php

declare(strict_types=1);

use App\Models\Setting;
use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 实例规格「备注」下线（2026-11-11）。
 *
 * 官网套餐表与移动端规格抽屉不再展示规格备注，管理端规格编辑也不再维护该字段，
 * 服务端不再读写这个键。已存目录里的 note 一并清掉，避免：
 *   1. 旧值继续躺在设置表里无人消费、却能在数据排查时被误认为有效配置；
 *   2. 后续按旧快照回灌时把字段带回来。
 *
 * 只处理 settings 表 group_key=product / item_key=instance_spec_catalog 这一行，
 * 没有该行或 JSON 无法解析时直接跳过（幂等）。写回走 Setting::setValue，
 * 顺带清掉设置分组的缓存，避免迁移后 10 分钟内仍读到旧目录。
 */
return new class extends Migration
{
    private const GROUP = 'product';

    private const KEY = 'instance_spec_catalog';

    public function up(): void
    {
        if (! Schema::hasTable('settings')) {
            return;
        }

        // 必须直读库：Setting::getValue 会命中分组缓存
        $row = DB::table('settings')
            ->where('group_key', self::GROUP)
            ->where('item_key', self::KEY)
            ->first(['item_value']);

        if ($row === null) {
            return;
        }

        $catalog = json_decode((string) ($row->item_value ?? ''), true);

        if (! is_array($catalog)) {
            return;
        }

        $changed = false;

        foreach ($catalog as $index => $item) {
            if (! is_array($item) || ! array_key_exists('note', $item)) {
                continue;
            }

            unset($catalog[$index]['note']);
            $changed = true;
        }

        if (! $changed) {
            return;
        }

        Setting::setValue(
            self::GROUP,
            self::KEY,
            json_encode(array_values($catalog), JSON_UNESCAPED_UNICODE | JSON_UNESCAPED_SLASHES)
        );
    }

    public function down(): void
    {
        // 备注内容已从产品下线，不做回填；需要历史值时从备份库取。
    }
};
