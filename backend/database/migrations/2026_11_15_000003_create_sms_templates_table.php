<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 租户短信模板 + 平台免审核模板（2026-11-15）。
 *
 * 背景：售卖短信此前只有签名有「租户提审 → 运营商审核」闭环，模板只能在正文里手打；
 * MC 云开放接口已提供模板能力（GET/POST /sms/templates），因此补一张与 sms_signatures
 * 同构的表：状态机、运营商回写字段、审核留痕口径全部对齐，避免两套心智。
 *
 * 命名纪律：
 * - `sms_templates`           = 租户/平台**售卖**模板（本表，发送时按 code 引用）
 * - `sms_provider_templates`  = 平台通知短信的**运营商模板映射**（另一套机制，互不读写）
 *
 * 同迁移顺带两处小改：
 * - `sms_messages.template_id`：命中模板发送时快照模板主键，便于对账与排查；
 * - `sms_accounts.allow_template_submit`：租户级提交开关覆盖（null=跟随平台设置）。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_templates')) {
            Schema::create('sms_templates', function (Blueprint $table): void {
                $table->comment('租户/平台短信模板：租户提交后经插件推送运营商审核；平台模板免审核直接可用');
                $table->id();
                $table->unsignedBigInteger('user_id')->comment('所属租户；0=平台免审核模板（全租户可用）');
                $table->boolean('is_platform')->default(false)->comment('是否平台预置免审核模板');
                $table->string('code', 32)->comment('模板编码：租户内唯一，发送时作为 template_code 引用');
                $table->string('name', 64)->comment('模板名称，提审时作为模板名');
                $table->string('scene', 16)->default('notify')->comment('场景：verify 验证码、notify 通知、marketing 营销');
                $table->text('content')->comment('模板正文，变量用 ${name} 占位');
                $table->json('variables_json')->nullable()->comment('正文中解析出的变量名列表');
                $table->string('remark', 255)->default('')->comment('申请说明');
                $table->string('status', 16)->default('draft')->comment('状态：draft 草稿、pending 审核中、approved 通过、rejected 驳回、offline 已下线');
                $table->string('reject_reason', 500)->default('')->comment('驳回原因');
                $table->string('provider_key', 64)->default('')->comment('承接提审的上游插件 key');
                $table->string('provider_template_id', 120)->default('')->comment('上游（运营商/短信平台）模板 ID');
                $table->string('provider_status', 24)->default('')->comment('运营商审核状态：空/not_required/pending/approved/rejected/deleted/failed');
                $table->string('provider_status_text', 32)->default('')->comment('运营商状态原文');
                $table->string('provider_reason', 500)->default('')->comment('运营商驳回/失败原因');
                $table->dateTime('provider_submitted_at')->nullable()->comment('最近一次提交运营商时间');
                $table->dateTime('provider_synced_at')->nullable()->comment('最近一次同步运营商状态时间');
                $table->dateTime('submitted_at')->nullable()->comment('最近一次提交审核时间');
                $table->unsignedBigInteger('reviewed_by')->nullable()->comment('审核管理员主键');
                $table->dateTime('reviewed_at')->nullable()->comment('审核时间');
                $table->unsignedInteger('usage_count')->default(0)->comment('累计使用条数，仅用于展示');
                $table->timestamps();

                $table->unique(['user_id', 'code'], 'sms_templates_user_code_unique');
                $table->index(['user_id', 'status'], 'sms_templates_user_status_idx');
                $table->index(['status', 'submitted_at'], 'sms_templates_status_submitted_idx');
            });
        }

        if (Schema::hasTable('sms_messages') && ! Schema::hasColumn('sms_messages', 'template_id')) {
            Schema::table('sms_messages', function (Blueprint $table): void {
                $table->unsignedBigInteger('template_id')->nullable()->after('template_code')
                    ->comment('命中的租户/平台模板主键，正文直发时为空');
            });
        }

        if (Schema::hasTable('sms_accounts') && ! Schema::hasColumn('sms_accounts', 'allow_template_submit')) {
            Schema::table('sms_accounts', function (Blueprint $table): void {
                $table->boolean('allow_template_submit')->nullable()->after('allow_channel_choice')
                    ->comment('是否允许该租户提交模板；null=跟随平台开关');
            });
        }
    }

    public function down(): void
    {
        if (Schema::hasTable('sms_accounts') && Schema::hasColumn('sms_accounts', 'allow_template_submit')) {
            Schema::table('sms_accounts', function (Blueprint $table): void {
                $table->dropColumn('allow_template_submit');
            });
        }

        if (Schema::hasTable('sms_messages') && Schema::hasColumn('sms_messages', 'template_id')) {
            Schema::table('sms_messages', function (Blueprint $table): void {
                $table->dropColumn('template_id');
            });
        }

        Schema::dropIfExists('sms_templates');
    }
};
