<?php

declare(strict_types=1);

use App\Http\Controllers\Open\V1\BillingController;
use App\Http\Controllers\Open\V1\CallLogController;
use App\Http\Controllers\Open\V1\ServiceActionController;
use App\Http\Controllers\Open\V1\ServiceController;
use App\Http\Controllers\Open\V1\ServiceNetworkController;
use App\Http\Controllers\Open\V1\SmsController;
use Illuminate\Support\Facades\Route;

/*
 * 用户开放 API（/api/open/v1）：HMAC-SHA256 签名鉴权，接口实现复用既有 Client Service。
 *
 * 鉴权与调用记录：
 * - open.api：验签、每密钥限流、scope 校验。scope 以中间件参数传入，
 *   如 open.api:service:read；多个用逗号分隔（冒号只按第一个分割，scope 内的冒号原样保留）。
 *   **必须只挂一次**：把 open.api 同时挂在组级与子组会导致验签执行两遍，第二遍把第一遍
 *   刚消费的 nonce 判成重放，所有请求都会 401。因此组级只挂 log.open_api，
 *   每个子组各自声明带 scope 的 open.api；
 * - log.open_api：写入 api_call_logs，失败不阻断业务。
 *
 * 契约边界（有意不开放）：下单、支付、充值、提现、工单写入、实名、VNC Token、通知标记。
 * 本文件只暴露查询与实例运维；任何资金类端点都不得加进来。
 */
Route::middleware(['log.open_api'])->group(function (): void {
    // 实例（只读）
    Route::middleware('open.api:service:read')->group(function (): void {
        Route::get('/services', [ServiceController::class, 'index']);
        Route::get('/services/{id}', [ServiceController::class, 'show']);
        Route::get('/services/{id}/power-status', [ServiceController::class, 'powerStatus']);
        Route::get('/services/{id}/reinstallations/options', [ServiceController::class, 'reinstallOptions']);
    });

    // 实例运维（写）
    Route::middleware('open.api:service:operate')->group(function (): void {
        Route::post('/services/{id}/power-actions', [ServiceActionController::class, 'power']);
        Route::post('/services/{id}/password-resets', [ServiceActionController::class, 'resetPassword']);
        Route::post('/services/{id}/reinstallations', [ServiceActionController::class, 'reinstall']);
    });

    // 安全组与端口转发（只读）
    Route::middleware('open.api:network:read')->group(function (): void {
        Route::get('/services/{id}/security-groups', [ServiceNetworkController::class, 'securityGroups']);
        Route::get('/services/{id}/security-groups/{groupId}/rules', [ServiceNetworkController::class, 'securityGroupRules']);
        Route::get('/services/{id}/nat-forwardings', [ServiceNetworkController::class, 'natForwardings']);
    });

    // 安全组与端口转发（写）
    Route::middleware('open.api:network:write')->group(function (): void {
        Route::post('/services/{id}/security-groups', [ServiceNetworkController::class, 'createSecurityGroup']);
        Route::post('/services/{id}/security-groups/{groupId}/apply', [ServiceNetworkController::class, 'applySecurityGroup']);
        Route::delete('/services/{id}/security-groups/{groupId}', [ServiceNetworkController::class, 'deleteSecurityGroup']);
        Route::post('/services/{id}/security-groups/{groupId}/rules', [ServiceNetworkController::class, 'createSecurityRule']);
        Route::delete('/services/{id}/security-groups/{groupId}/rules/{ruleId}', [ServiceNetworkController::class, 'deleteSecurityRule']);
        Route::post('/services/{id}/nat-forwardings', [ServiceNetworkController::class, 'createNatForwarding']);
        Route::delete('/services/{id}/nat-forwardings/{forwardingId}', [ServiceNetworkController::class, 'deleteNatForwarding']);
    });

    // 账单 / 订单 / 流水（只读）
    Route::middleware('open.api:billing:read')->group(function (): void {
        Route::get('/invoices', [BillingController::class, 'invoices']);
        Route::get('/invoices/{id}', [BillingController::class, 'invoiceDetail']);
        Route::get('/orders', [BillingController::class, 'orders']);
        Route::get('/orders/{id}', [BillingController::class, 'orderDetail']);
        Route::get('/ledger', [BillingController::class, 'ledger']);
    });

    // 本密钥调用记录
    Route::middleware('open.api:key:read')->group(function (): void {
        Route::get('/call-logs', [CallLogController::class, 'index']);
    });

    /*
     * 短信（商品化短信）：发送与查询。
     *
     * 与参考文档（MCloud）的差别只有鉴权：那边是 X-Api-Key + X-Uid 静态头，
     * 这里是 api_id + apikey 的 HMAC 签名（apikey 永不上行）。
     * 字段 phones / content / signature / channel_id 与响应
     * success / failed / blocked / consumed / balance_cost 保持同构。
     *
     * sms:send 是「花钱的写操作」，与 sms:read 分开授予：
     * 只读密钥（对账脚本）不能发短信，这是最小权限的基本要求。
     */
    Route::middleware('open.api:sms:send')->group(function (): void {
        Route::post('/sms/messages', [SmsController::class, 'send']);
    });

    Route::middleware('open.api:sms:read')->group(function (): void {
        Route::get('/sms/messages', [SmsController::class, 'messages']);
        Route::get('/sms/messages/{message_id}', [SmsController::class, 'messageDetail']);
        Route::get('/sms/signatures', [SmsController::class, 'signatures']);
        Route::get('/sms/packages', [SmsController::class, 'packages']);
    });
});
