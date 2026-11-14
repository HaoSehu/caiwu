<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * sms_signatures 增加「上游提审状态」（2026-11-15）。
 *
 * 背景：MC 云开放 API 提供了提交签名接口（POST /api/v1/sms/signatures），
 * 租户提交签名后平台要直传上游审核，而不再是「平台审完、运营手工去上游建」。
 * 上游审核是异步的（先 pending，之后 approved / rejected），平台必须为每条签名
 * 记录「提交给了谁、上游当前结论是什么、上游给的原因是什么」，否则：
 * - 无法展示「上游审核中」与「上游驳回：xxx」；
 * - 无法把上游结论回写到本地状态，签名永远停在待审；
 * - 重新提交时无法带上游 id 做「修改」而非重复新建。
 *
 * provider_sign_id / provider_sign_name 复用既有列（存上游返回的签名 ID 与名称），
 * 这里只补状态与时间戳，避免再加一套并行的「上游签名」概念。
 *
 * 默认空串而不是 nullable：历史数据保持「未提交上游」语义，与 status/channel_type 口径一致。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('sms_signatures')) {
            return;
        }

        if (! Schema::hasColumn('sms_signatures', 'provider_key')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->string('provider_key', 64)->default('')->after('provider_sign_name')
                    ->comment('承接提审的上游插件 key（如 mcloud）；空=尚未提交上游');
            });
        }

        if (! Schema::hasColumn('sms_signatures', 'provider_status')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->string('provider_status', 16)->default('')->after('provider_key')
                    ->comment('上游审核状态：pending 待审、approved 通过、rejected 驳回、deleted 删除、failed 提交失败');
            });
        }

        if (! Schema::hasColumn('sms_signatures', 'provider_status_text')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->string('provider_status_text', 32)->default('')->after('provider_status')
                    ->comment('上游状态原文（如「待审核」「已通过」），直接展示给租户');
            });
        }

        if (! Schema::hasColumn('sms_signatures', 'provider_reason')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->string('provider_reason', 500)->default('')->after('provider_status_text')
                    ->comment('上游驳回/失败原因原文');
            });
        }

        if (! Schema::hasColumn('sms_signatures', 'provider_submitted_at')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dateTime('provider_submitted_at')->nullable()->after('provider_reason')
                    ->comment('最近一次提交上游审核的时间');
            });
        }

        if (! Schema::hasColumn('sms_signatures', 'provider_synced_at')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dateTime('provider_synced_at')->nullable()->after('provider_submitted_at')
                    ->comment('最近一次从上游同步状态的时间');
            });
        }

        Schema::table('sms_signatures', function (Blueprint $table): void {
            // 定时同步只扫「已提上游且非终态」的行；单列索引足够，避免多写一个组合索引。
            if (! $this->hasIndex('sms_signatures_provider_status_idx')) {
                $table->index('provider_status', 'sms_signatures_provider_status_idx');
            }
        });
    }

    public function down(): void
    {
        if (! Schema::hasTable('sms_signatures')) {
            return;
        }

        if ($this->hasIndex('sms_signatures_provider_status_idx')) {
            Schema::table('sms_signatures', function (Blueprint $table): void {
                $table->dropIndex('sms_signatures_provider_status_idx');
            });
        }

        foreach (['provider_synced_at', 'provider_submitted_at', 'provider_reason', 'provider_status_text', 'provider_status', 'provider_key'] as $column) {
            if (Schema::hasColumn('sms_signatures', $column)) {
                Schema::table('sms_signatures', function (Blueprint $table) use ($column): void {
                    $table->dropColumn($column);
                });
            }
        }
    }

    /**
     * 索引存在性检查：迁移可能因半途失败重跑，重复建索引会直接报错。
     */
    private function hasIndex(string $name): bool
    {
        foreach (Schema::getIndexes('sms_signatures') as $index) {
            if (($index['name'] ?? '') === $name) {
                return true;
            }
        }

        return false;
    }
};
