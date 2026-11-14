<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 用户开放 API 密钥表。
 *
 * 语义要点：
 * - api_id 对外公开（形如 AKID + 16 位 base62），用于定位密钥；
 * - secret_ciphertext 是可解密密文（HMAC 校验必须拿到明文），绝不可哈希；
 * - secret_hint 只存末 4 位，供列表提示，明文只在创建响应出现一次；
 * - disabled_at 为空即启用；expires_at 为空即长期有效；
 * - 不建软删除：删除即物理删除（对齐腾讯云「不可恢复」口径），审计留在 activity_logs。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (Schema::hasTable('api_keys')) {
            return;
        }

        Schema::create('api_keys', function (Blueprint $table): void {
            $table->comment('用户开放 API 密钥表，保存签名校验所需密文与授权、限流、有效期配置');
            $table->id();
            $table->unsignedBigInteger('user_id')->comment('归属客户用户主键');
            $table->string('name', 50)->comment('密钥名称，用户自定义的可读标识');
            $table->char('api_id', 20)->comment('对外公开的 API ID，形如 AKID + 16 位 base62');
            $table->string('secret_ciphertext', 512)->comment('API Key 明文的加密密文，签名校验需解密，禁止哈希或回显');
            $table->char('secret_hint', 4)->comment('API Key 末 4 位，仅用于控制台列表提示');
            $table->json('scopes')->comment('授权范围枚举数组，如 service:read、network:write');
            $table->text('allowed_ips')->nullable()->comment('IP 白名单，换行或逗号分隔，空表示不限制');
            $table->unsignedSmallInteger('rate_limit_per_minute')->default(60)->comment('每密钥每分钟请求上限，服务端会再夹到全局上限');
            $table->dateTime('expires_at')->nullable()->comment('过期时间，空表示长期有效');
            $table->dateTime('last_used_at')->nullable()->comment('最近一次验签成功调用时间');
            $table->string('last_used_ip', 45)->nullable()->comment('最近一次验签成功调用的客户端 IP');
            $table->dateTime('disabled_at')->nullable()->comment('禁用时间，空表示启用中');
            $table->timestamps();

            $table->index('user_id', 'api_keys_user_id_index');
            $table->unique('api_id', 'api_keys_api_id_unique');
        });
    }

    public function down(): void
    {
        Schema::dropIfExists('api_keys');
    }
};
