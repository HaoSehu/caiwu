<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 移除租户模板的「编码」，统一用主键 ID 引用（2026-11-15）。
 *
 * 背景：模板编码只是我们自己的引用键，让租户再想一个短码属于多余心智负担；
 * 发送时直接传模板 ID 即可（列表/表单里展示的也是 ID）。
 * `sms_messages.template_code` 保留：平台通知短信的业务码仍走该列，两者不是同一概念。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_templates') || ! Schema::hasColumn('sms_templates', 'code')) {
            return;
        }

        Schema::table('sms_templates', function (Blueprint $table): void {
            // 唯一索引先于列删除，避免 MySQL 报「索引依赖的列不存在」
            $table->dropUnique('sms_templates_user_code_unique');
            $table->dropColumn('code');
        });
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_templates') || Schema::hasColumn('sms_templates', 'code')) {
            return;
        }

        Schema::table('sms_templates', function (Blueprint $table): void {
            $table->string('code', 32)->default('')->after('is_platform')
                ->comment('模板编码（已废弃，保留列占位以便回滚）');
        });
    }
};
