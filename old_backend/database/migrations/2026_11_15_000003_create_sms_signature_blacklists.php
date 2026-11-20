<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 短信签名黑名单（2026-11-15）。
 *
 * 用途：租户新建或修改签名名称时，按平台维护的关键词拦截违规/高风险签名，
 * 避免把「银行/公安/运营商」这类主体名直接送到上游审核，浪费审核资源，
 * 也给平台留出事前风控口子。
 *
 * 两种匹配方式（`match_type`）：
 * - `contains`「包含字段型」：签名名包含关键词即命中，适合「银行」「公安」这类通用禁词；
 * - `exact`「精准匹配型」：签名名与关键词完全一致才命中，适合封死某个具体名称，
 *   而不误伤含该词的正常签名（如只封「创欧云」但不封「创欧云科技」）。
 *
 * `keyword` 存归一化后的值（去【】〖〗与空白、英文小写），与
 * `SmsSignature::normalizeName()` 同口径，否则「【银行】」与「银行」不会命中同一条规则。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (Schema::hasTable('sms_signature_blacklists')) {
            return;
        }

        Schema::create('sms_signature_blacklists', function (Blueprint $table): void {
            $table->comment('短信签名黑名单：租户新建/修改签名时按关键词拦截');
            $table->id();
            $table->string('keyword', 64)->comment('归一化关键词（去括号与空白、英文小写）');
            $table->string('match_type', 16)->default('contains')
                ->comment('匹配方式：contains 包含即命中、exact 完全相等才命中');
            $table->string('reason', 255)->default('')->comment('命中提示，作为拒绝原因展示给租户');
            $table->boolean('status')->default(true)->comment('是否启用');
            $table->unsignedBigInteger('created_by')->nullable()->comment('创建管理员主键');
            $table->timestamps();

            // 同一个词允许分别配「包含」与「精准」两条规则，语义不同不能互相覆盖
            $table->unique(['match_type', 'keyword'], 'sms_sign_blacklists_type_keyword_unique');
            $table->index(['status', 'match_type'], 'sms_sign_blacklists_status_type_idx');
        });
    }

    public function down(): void
    {
        Schema::dropIfExists('sms_signature_blacklists');
    }
};
