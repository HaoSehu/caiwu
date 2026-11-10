<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 管理员短信渠道已下线，删除不再有场景载体的管理员短信模板，
 * 避免消息配置/测试发送里出现永远无法投递的模板。邮件模板保留。
 */
return new class extends Migration
{
    private const ADMIN_SMS_TEMPLATE_CODES = ['100021', '100022', '100026', '100027', '100028'];

    public function up(): void
    {
        if (! Schema::hasTable('notification_templates')) {
            return;
        }

        DB::table('notification_templates')
            ->where('channel', 'sms')
            ->whereIn('code', self::ADMIN_SMS_TEMPLATE_CODES)
            ->delete();
    }

    public function down(): void
    {
        // 产品决策下线管理员短信，不恢复模板。
    }
};
