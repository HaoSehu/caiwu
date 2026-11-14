<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * sms_signatures 增加「短信通道类型」与「签名类型」（2026-11-15）。
 *
 * 背景：上游（运营商/短信平台）报备签名时要求区分：
 * - 通道类型：个人（personal）/ 企业（enterprise），决定报备主体与所需资质；
 * - 签名类型：APP（app）/ 网站（website）/ 其他（other），决定报备用途说明的口径。
 *
 * 缺这两个信息，运营在审核时无法判断该去哪个上游通道报备，
 * 只能反复找租户确认。申请说明继续复用既有 remark 列（模板里叫「申请说明」），
 * 因此这里不新增说明列。
 *
 * 默认空串而不是 nullable：历史数据（含上游同步命令写入的记录）保持「未填写」语义，
 * 前端按空串展示为「未填写」，避免 null 与 '' 两套判空。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_signatures')) {
            return;
        }

        if (! Schema::hasColumn('sms_signatures', 'channel_type')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->string('channel_type', 16)->default('')->after('status')
                    ->comment('短信通道类型：personal 个人、enterprise 企业；空=未填写');
            });
        }

        if (! Schema::hasColumn('sms_signatures', 'sign_type')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->string('sign_type', 16)->default('')->after('channel_type')
                    ->comment('签名类型：app、website、other；空=未填写');
            });
        }
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_signatures')) {
            return;
        }

        if (Schema::hasColumn('sms_signatures', 'sign_type')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dropColumn('sign_type');
            });
        }

        if (Schema::hasColumn('sms_signatures', 'channel_type')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dropColumn('channel_type');
            });
        }
    }
};
