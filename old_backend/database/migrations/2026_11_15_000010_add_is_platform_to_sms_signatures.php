<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * sms_signatures 增加「平台预留签名」标识（2026-11-15）。
 *
 * 背景：租户签名必须自己提审、等平台/运营商通过才能发送，新租户第一次发短信
 * 往往先卡在审核上。平台可以提前在上游（MC 云）报备好一批通用签名，
 * 作为「预留签名」放进签名池：租户不用再提审，直接在发送页选用。
 *
 * 复用同一张表（与 `sms_templates` 的 `is_platform` 同构）：
 * - 租户签名：`user_id` = 租户 ID、`is_platform` = false；
 * - 平台预留签名：`user_id` = 0（`SmsSignature::PLATFORM_USER_ID`）、`is_platform` = true。
 *
 * 平台行不参与运营商审核状态机：运营登记时上游已经报备完成，
 * 因此只要求填上游签名文本/ID 即可发送。唯一约束沿用
 * `(user_id, normalized_name)`：平台行之间同名互斥，不会与租户签名冲突。
 */
return new class extends Migration
{
    private const INDEX = 'sms_signatures_platform_status_idx';

    public function up(): void
    {
        if (! Schema::hasTable('sms_signatures')) {
            return;
        }

        if (! Schema::hasColumn('sms_signatures', 'is_platform')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->boolean('is_platform')->default(false)->after('user_id')
                    ->comment('是否平台预留签名（user_id=0，全租户可选用）');
            });
        }

        if (! Schema::hasIndex('sms_signatures', self::INDEX)) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->index(['is_platform', 'status'], self::INDEX);
            });
        }
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_signatures')) {
            return;
        }

        if (Schema::hasIndex('sms_signatures', self::INDEX)) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dropIndex(self::INDEX);
            });
        }

        if (Schema::hasColumn('sms_signatures', 'is_platform')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dropColumn('is_platform');
            });
        }
    }
};
