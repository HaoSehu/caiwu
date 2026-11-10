<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Schema;

/**
 * 恢复 100004/100048 的账号安全/绑定通知文案。
 *
 * 这两个模板曾被「从插件拉取验证码模板」写入验证码文案（{code}/{min}），
 * 但它们在 security_changed/account_bound 场景里承担的是通知，不是验证码，
 * 结果场景短信会渲染成「您的验证码为」的错位内容。
 *
 * 只覆盖仍含「验证码」的旧内容，避免手工改过的文案被回滚。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (! Schema::hasTable('notification_templates')) {
            return;
        }

        $templates = [
            '100004' => [
                'content' => '尊敬的{display_name}，您的账号安全信息（{bind_type}）已变更，时间{changed_at}，如非本人操作请立即更改登录密码。',
                'variables' => ['display_name', 'bind_type', 'changed_at'],
            ],
            '100048' => [
                'content' => '您好，您的账号已成功绑定！如有疑问，请联系客服。',
                'variables' => [],
            ],
        ];

        foreach ($templates as $code => $template) {
            DB::table('notification_templates')
                ->where('channel', 'sms')
                ->where('code', $code)
                ->where('content', 'like', '%验证码%')
                ->update([
                    'content' => $template['content'],
                    'variables_json' => json_encode($template['variables'], JSON_UNESCAPED_UNICODE),
                    'updated_at' => now(),
                ]);
        }
    }

    public function down(): void
    {
        // 内容修复不回滚：验证码文案写进通知模板本身就是错误状态。
    }
};
