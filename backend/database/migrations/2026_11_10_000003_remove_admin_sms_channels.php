<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\Crypt;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 管理员通知不需要短信：移除管理员场景的短信渠道与已存配置。
 *
 * 管理员账号没有手机号字段，保留 sms 渠道只会让管理端出现永远发不出的开关。
 * 邮件渠道与历史短信模板保留，仅解除管理员场景的 sms 关联。
 */
return new class extends Migration
{
    private const ADMIN_SCENES = [
        'admin_order_created',
        'admin_order_paid',
        'admin_ticket_created',
        'admin_ticket_replied',
        'admin_login_alert',
    ];

    public function up(): void
    {
        if (Schema::hasTable('message_scene_templates')) {
            DB::table('message_scene_templates')
                ->where('audience', 'admin')
                ->where('channel', 'sms')
                ->whereIn('scene_code', self::ADMIN_SCENES)
                ->delete();
        }

        if (! Schema::hasTable('message_configurations')) {
            return;
        }

        $rows = DB::table('message_configurations')
            ->where('audience', 'admin')
            ->whereIn('message_type', self::ADMIN_SCENES)
            ->get(['id', 'configuration_encrypted', 'revision']);

        foreach ($rows as $row) {
            try {
                $config = json_decode(
                    Crypt::decryptString((string) $row->configuration_encrypted),
                    true,
                    512,
                    JSON_THROW_ON_ERROR
                );
            } catch (Throwable) {
                continue;
            }

            if (! is_array($config)) {
                continue;
            }

            unset($config['sms']);

            if (isset($config['_groups']) && is_array($config['_groups'])) {
                foreach ($config['_groups'] as &$group) {
                    if (is_array($group) && isset($group['configurations']) && is_array($group['configurations'])) {
                        unset($group['configurations']['sms']);
                    }
                }
                unset($group);
            }

            DB::table('message_configurations')
                ->where('id', (int) $row->id)
                ->update([
                    'configuration_encrypted' => Crypt::encryptString(json_encode($config, JSON_UNESCAPED_UNICODE | JSON_THROW_ON_ERROR)),
                    'revision' => (int) $row->revision + 1,
                    'updated_at' => now(),
                ]);
        }
    }

    public function down(): void
    {
        // 管理员短信渠道下线为产品决策，不恢复。
    }
};
