<?php

declare(strict_types=1);

use Illuminate\Database\Migrations\Migration;
use Illuminate\Database\Schema\Blueprint;
use Illuminate\Support\Facades\Schema;

/**
 * 开放 API 调用记录表。
 *
 * 只记 method/path/status 等元信息，不记请求体与 query（避免把密钥参数写进日志）。
 * 保留期由 config open_api.retention_days 控制，超期由 open-api:prune-call-logs 清理。
 * 使用可变主键 id 且不加时间戳约束：写入在响应之后由中间件完成，失败不得阻断业务。
 */
return new class extends Migration
{
    public function up(): void
    {
        if (Schema::hasTable('api_call_logs')) {
            return;
        }

        Schema::create('api_call_logs', function (Blueprint $table): void {
            $table->comment('开放 API 调用记录表，仅记录请求元信息与业务码，不保存请求体');
            $table->id();
            $table->unsignedBigInteger('api_key_id')->comment('调用的 API 密钥主键');
            $table->unsignedBigInteger('user_id')->comment('密钥归属客户用户主键');
            $table->char('method', 8)->comment('HTTP 方法，如 GET、POST、DELETE');
            $table->string('path', 120)->comment('请求路径，不含域名与 query 串');
            $table->smallInteger('status')->comment('HTTP 响应状态码');
            $table->integer('business_code')->default(0)->comment('响应信封中的业务码 code，0 表示成功');
            $table->string('ip_address', 45)->comment('客户端 IP，兼容 IPv6 最长 45 字符');
            $table->unsignedInteger('duration_ms')->default(0)->comment('服务端处理耗时（毫秒）');
            $table->string('request_id', 64)->default('')->comment('响应信封与响应头同源的链路标识');
            $table->dateTime('created_at')->comment('调用落库时间');

            $table->index('api_key_id', 'api_call_logs_api_key_id_index');
            $table->index('user_id', 'api_call_logs_user_id_index');
            $table->index(['api_key_id', 'created_at'], 'api_call_logs_key_time_index');
            $table->index(['user_id', 'created_at'], 'api_call_logs_user_time_index');
        });
    }

    public function down(): void
    {
        Schema::dropIfExists('api_call_logs');
    }
};
