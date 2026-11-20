<?php

use App\Constants\PaymentGatewayCode;
use App\Http\Controllers\Client\V2\ApiKeyController;
use App\Http\Controllers\Client\V2\AuthController;
use App\Http\Controllers\Client\V2\ContentController;
use App\Http\Controllers\Client\V2\CouponController;
use App\Http\Controllers\Client\V2\InvoiceController;
use App\Http\Controllers\Client\V2\InvoiceWorkflowController;
use App\Http\Controllers\Client\V2\LedgerController;
use App\Http\Controllers\Client\V2\NotificationController;
use App\Http\Controllers\Client\V2\OrderController;
use App\Http\Controllers\Client\V2\PaymentCallbackController;
use App\Http\Controllers\Client\V2\PaymentController;
use App\Http\Controllers\Client\V2\RechargeController;
use App\Http\Controllers\Client\V2\ReferralController;
use App\Http\Controllers\Client\V2\ServiceBillingController;
use App\Http\Controllers\Client\V2\ServiceConsoleController;
use App\Http\Controllers\Client\V2\ServiceController;
use App\Http\Controllers\Client\V2\ServiceNetworkController;
use App\Http\Controllers\Client\V2\Sms\SmsMessageController;
use App\Http\Controllers\Client\V2\Sms\SmsPackageController;
use App\Http\Controllers\Client\V2\Sms\SmsSettingController;
use App\Http\Controllers\Client\V2\Sms\SmsSignatureController;
use App\Http\Controllers\Client\V2\Sms\SmsTemplateController;
use App\Http\Controllers\Client\V2\Sms\SmsTestSendController;
use App\Http\Controllers\Client\V2\TicketWorkflowController;
use App\Http\Controllers\Client\V2\VerificationController;
use App\Models\CustomerMenuProfile;
use Illuminate\Http\Request;
use Illuminate\Support\Facades\Route;

Route::post('/login', [AuthController::class, 'login'])->middleware('throttle:5,1,client-auth-login');
Route::post('/register', [AuthController::class, 'register'])->middleware('throttle:5,1,client-auth-register');
Route::get('/auth/captcha-config', [AuthController::class, 'captchaConfig']);
Route::get('/auth/captcha-script', [AuthController::class, 'captchaScript']);
Route::post('/auth/login-as/exchange', [AuthController::class, 'exchangeLoginAsCode'])->middleware('throttle:10,1,client-auth-login-as');
Route::post('/auth/phone-code', [AuthController::class, 'sendPhoneCode'])->middleware('throttle:3,1,client-auth-phone-code');
Route::post('/auth/email-code', [AuthController::class, 'sendEmailCode'])->middleware('throttle:3,1,client-auth-email-code');
Route::post('/auth/reset-password', [AuthController::class, 'resetPassword'])->middleware('throttle:5,1,client-auth-reset-password');
Route::post('/auth/login-by-code', [AuthController::class, 'loginByCode'])->middleware('throttle:5,1,client-auth-login-by-code');
Route::match(['GET', 'POST'], '/verification/callback', [VerificationController::class, 'callback'])
    ->middleware(['throttle:client-verification-callback', 'verify.callback']);
Route::get('/verification/scan', [VerificationController::class, 'scan'])->middleware('throttle:client-verification-scan');
// 支付回调为未认证入口：限流放在验签之前，避免高频请求打穿验签与 DB 写入。
// 60/分钟按 IP 计数，足以覆盖网关正常重试（支付宝异步通知最多 8 次递增退避），
// 又能挡住脚本化高频刷回调造成的写放大。
Route::post('/payment/alipay/notify', [PaymentCallbackController::class, 'alipayNotify'])
    ->middleware(['throttle:60,1,client-payment-alipay-notify', 'verify.alipay.callback']);
// 网关别名（ali_pay/alipay_f2f 等）不属第三方网关编码，直接 404，避免进入未认证处理链路。
Route::match(['GET', 'POST'], '/payment/notify/{gateway}', [PaymentCallbackController::class, 'notify'])
    ->whereIn('gateway', PaymentGatewayCode::thirdPartyGateways())
    ->middleware(['throttle:60,1,client-payment-notify', 'verify.payment.callback']);
Route::get('/vnc-tokens/{token}', [ServiceConsoleController::class, 'vncToken'])->middleware('throttle:30,1,client-vnc-token');

Route::middleware(['auth:sanctum', 'ensure.client'])->group(function (): void {
    Route::get('/auth/info', [AuthController::class, 'info']);
    // 控制台菜单：后端按客户类型下发菜单键，前端按 key 映射静态路由。
    // 菜单隐藏不等于授权，动作仍由 ConsoleActionPolicy 判定。
    Route::get('/menu', function (Request $request) {
        $user = $request->user();
        $customerType = (string) ($user?->customer_type ?? 'personal');

        return response()->json([
            'code' => 0,
            'message' => 'ok',
            'data' => [
                'customer_type' => $customerType,
                'menu_keys' => CustomerMenuProfile::menuKeysFor($customerType),
                'action_whitelist' => CustomerMenuProfile::actionWhitelistFor($customerType),
            ],
        ]);
    });
    Route::post('/auth/logout', [AuthController::class, 'logout']);
    Route::put('/password', [AuthController::class, 'updatePassword'])->middleware('throttle:client-password');
    Route::put('/auth/profile', [AuthController::class, 'updateProfile']);
    Route::get('/auth/alipay-account', [AuthController::class, 'alipayAccount']);
    Route::put('/auth/alipay-account', [AuthController::class, 'updateAlipayAccount']);
    Route::get('/auth/notification-preferences', [AuthController::class, 'notificationPreferences']);
    Route::put('/auth/notification-preferences', [AuthController::class, 'updateNotificationPreferences']);
    Route::put('/auth/phone', [AuthController::class, 'updatePhone']);
    Route::put('/auth/email', [AuthController::class, 'updateEmail']);
    Route::post('/auth/phone/verify-bound-code', [AuthController::class, 'verifyBoundPhoneCode'])
        ->middleware('throttle:10,1,client-auth-phone-verify');
    Route::post('/auth/email/verify-bound-code', [AuthController::class, 'verifyBoundEmailCode'])
        ->middleware('throttle:10,1,client-auth-email-verify');

    /*
     * 短信服务（商品化短信）：8 个模块。
     *
     * 与「平台通知短信」的区别：这里发出的是客户自己的业务短信，按条计费
     * （先扣资源包、缺口按量扣余额）。平台自身的验证码/工单提醒仍走 SmsService，
     * 不进本组路由，也不计费。
     *
     * 限流按「写操作独立桶」拆分：发送、签名写、购包、设置写各自的频率差异极大，
     * 共用一个桶会让高频的发送把低频的设置写一起打满。
     */
    Route::prefix('sms')->group(function (): void {
        // 1 概览
        Route::get('/overview', [SmsMessageController::class, 'overview']);

        // 2 在线发送测试（服务端硬限 10 个号码）
        Route::get('/send-options', [SmsTestSendController::class, 'options']);
        Route::post('/test-sends', [SmsTestSendController::class, 'store'])
            ->middleware('throttle:10,1,client-sms-test-send');

        // 3 签名管理
        Route::get('/signatures', [SmsSignatureController::class, 'index']);
        Route::post('/signatures', [SmsSignatureController::class, 'store'])
            ->middleware('throttle:6,1,client-sms-signature-write');
        Route::get('/signatures/{id}', [SmsSignatureController::class, 'show']);
        Route::patch('/signatures/{id}', [SmsSignatureController::class, 'update'])
            ->middleware('throttle:6,1,client-sms-signature-write');
        Route::delete('/signatures/{id}', [SmsSignatureController::class, 'destroy']);
        Route::post('/signatures/{id}/submissions', [SmsSignatureController::class, 'submit'])
            ->middleware('throttle:6,1,client-sms-signature-write');
        // 上游审核状态刷新：读型操作但会打上游，限流比写入宽一点
        Route::post('/signatures/{id}/upstream-syncs', [SmsSignatureController::class, 'syncUpstream'])
            ->middleware('throttle:12,1,client-sms-signature-sync');
        Route::post('/signatures/{id}/offlinings', [SmsSignatureController::class, 'offline']);

        // 3' 模板管理（状态机与提交开关与签名同构）
        Route::get('/templates', [SmsTemplateController::class, 'index']);
        Route::get('/templates/platform', [SmsTemplateController::class, 'platform']);
        Route::post('/templates', [SmsTemplateController::class, 'store'])
            ->middleware('throttle:6,1,client-sms-template-write');
        Route::get('/templates/{id}', [SmsTemplateController::class, 'show']);
        Route::patch('/templates/{id}', [SmsTemplateController::class, 'update'])
            ->middleware('throttle:6,1,client-sms-template-write');
        Route::delete('/templates/{id}', [SmsTemplateController::class, 'destroy']);
        Route::post('/templates/{id}/submissions', [SmsTemplateController::class, 'submit'])
            ->middleware('throttle:6,1,client-sms-template-write');
        Route::post('/templates/{id}/upstream-syncs', [SmsTemplateController::class, 'syncUpstream'])
            ->middleware('throttle:12,1,client-sms-template-sync');

        // 4 发送记录
        Route::get('/messages', [SmsMessageController::class, 'index']);
        Route::get('/messages/aggregates', [SmsMessageController::class, 'aggregates']);
        Route::get('/messages/{message_id}', [SmsMessageController::class, 'show']);
        Route::get('/messages/{message_id}/recipients', [SmsMessageController::class, 'recipients']);

        // 5 资源包
        Route::get('/packages/catalog', [SmsPackageController::class, 'catalog']);
        Route::get('/packages', [SmsPackageController::class, 'index']);
        Route::post('/packages/orders', [SmsPackageController::class, 'storeOrder'])
            ->middleware('throttle:6,1,client-sms-package-order');
        Route::get('/packages/{id}/transactions', [SmsPackageController::class, 'transactions']);

        // 6 智能检查（告警型）
        Route::get('/settings/smart-check', [SmsSettingController::class, 'smartCheck']);
        Route::put('/settings/smart-check', [SmsSettingController::class, 'updateSmartCheck'])
            ->middleware('throttle:10,1,client-sms-settings-write');
        Route::get('/smart-check/events', [SmsSettingController::class, 'anomalyEvents']);

        // 7 防刷设置（拦截型）
        Route::get('/settings/anti-abuse', [SmsSettingController::class, 'antiAbuse']);
        Route::put('/settings/anti-abuse', [SmsSettingController::class, 'updateAntiAbuse'])
            ->middleware('throttle:10,1,client-sms-settings-write');
        Route::get('/anti-abuse/events', [SmsSettingController::class, 'guardEvents']);

        // 8 接入信息（只读；凭证操作复用 /api-keys）
        Route::get('/access-info', [SmsSettingController::class, 'accessInfo']);
    });

    // 开放 API 密钥：用户自助管理自己的签名凭证（明文只在创建响应里出现一次）。
    // 动作型端点沿用 /cancellations 的名词复数风格；创建单独限流，避免脚本刷配额。
    Route::get('/api-keys', [ApiKeyController::class, 'index']);
    Route::post('/api-keys', [ApiKeyController::class, 'store'])
        ->middleware('throttle:10,1,client-api-key-create');
    Route::patch('/api-keys/{id}', [ApiKeyController::class, 'update']);
    Route::post('/api-keys/{id}/disablings', [ApiKeyController::class, 'disable']);
    Route::post('/api-keys/{id}/enablings', [ApiKeyController::class, 'enable']);
    Route::delete('/api-keys/{id}', [ApiKeyController::class, 'destroy']);
    Route::get('/api-keys/{id}/call-logs', [ApiKeyController::class, 'callLogs']);

    Route::get('/verification/fee-config', [VerificationController::class, 'feeConfig']);
    Route::post('/verification/init', [VerificationController::class, 'init'])->middleware('throttle:client-verification-init');
    Route::post('/verification/qrcode', [VerificationController::class, 'qrcode'])->middleware('throttle:client-verification-init');
    Route::post('/verification/close', [VerificationController::class, 'close']);
    Route::get('/verification/status', [VerificationController::class, 'status']);
    Route::post('/verification/restart', [VerificationController::class, 'restart'])->middleware('throttle:client-verification-init');

    Route::get('/invoices', [InvoiceController::class, 'index']);
    Route::get('/invoices/summary', [InvoiceWorkflowController::class, 'summary']);
    Route::post('/invoices', [InvoiceWorkflowController::class, 'store'])->middleware('throttle:8,1,client-invoices-store');
    Route::get('/invoices/{id}', [InvoiceController::class, 'show']);
    Route::post('/invoices/{id}/cancellations', [InvoiceController::class, 'cancel'])
        ->middleware('throttle:10,1,client-invoices-cancel');
    Route::post('/invoices/{id}/pay/balance', [InvoiceWorkflowController::class, 'payByBalance'])->middleware('throttle:10,1,client-invoices-pay-balance');
    Route::post('/invoices/{id}/pay/mix', [InvoiceWorkflowController::class, 'payByBalanceAndAlipay'])->middleware('throttle:10,1,client-invoices-pay-mix');
    Route::post('/invoices/{id}/pay/alipay', [InvoiceWorkflowController::class, 'payByAlipay'])->middleware('throttle:12,1,client-invoices-pay-alipay');
    Route::get('/invoices/{id}/pay/alipay/status', [InvoiceWorkflowController::class, 'queryAlipayStatus'])->middleware('throttle:30,1,client-invoices-pay-alipay-status');

    Route::get('/ledger', [LedgerController::class, 'index']);

    Route::get('/coupons', [CouponController::class, 'index']);
    Route::get('/coupons/summary', [CouponController::class, 'summary']);
    Route::get('/coupons/public', [CouponController::class, 'publicIndex']);
    Route::get('/coupons/public/summary', [CouponController::class, 'publicSummary']);
    Route::post('/coupons/{couponId}/claim', [CouponController::class, 'claim'])->middleware('throttle:6,1,client-coupons-claim');

    Route::get('/recharge/gateways', [RechargeController::class, 'gateways']);
    Route::post('/recharge', [RechargeController::class, 'store'])->middleware('throttle:6,1,client-recharge-store');
    Route::get('/recharge/{paymentNo}/status', [RechargeController::class, 'status'])->middleware('throttle:30,1,client-recharge-status');

    Route::get('/payments', [PaymentController::class, 'index']);
    Route::get('/payments/{id}', [PaymentController::class, 'show']);

    Route::get('/orders', [OrderController::class, 'index']);
    Route::get('/orders/{id}', [OrderController::class, 'show']);
    Route::post('/orders/{id}/cancellations', [OrderController::class, 'cancel'])
        ->middleware('throttle:10,1,client-orders-cancel');

    Route::get('/content/overview', [ContentController::class, 'overview']);
    Route::get('/notices', [ContentController::class, 'notices']);
    Route::get('/notices/unread-count', [ContentController::class, 'noticeUnreadCount']);
    Route::post('/notices/mark-all-read', [ContentController::class, 'markAllNoticesRead']);
    Route::get('/notices/{article}', [ContentController::class, 'noticeDetail']);
    Route::put('/notices/{article}/read-state', [ContentController::class, 'markNoticeRead']);
    Route::get('/help-articles', [ContentController::class, 'helpArticles']);
    Route::get('/help-articles/{article}', [ContentController::class, 'helpDetail']);
    Route::get('/notifications/unread-count', [NotificationController::class, 'unreadCount']);
    Route::get('/notifications/feed', [NotificationController::class, 'feed']);
    Route::get('/notifications', [NotificationController::class, 'index']);
    Route::post('/notifications/mark-all-read', [NotificationController::class, 'markAllRead']);
    Route::put('/notifications/{notification}/read-state', [NotificationController::class, 'markRead']);

    Route::get('/referral/overview', [ReferralController::class, 'overview']);
    Route::get('/referral/rewards', [ReferralController::class, 'rewards']);
    Route::get('/referral/account-logs', [ReferralController::class, 'accountLogs']);
    Route::get('/referral/withdrawals', [ReferralController::class, 'withdrawals']);
    Route::get('/referral/direct-referrals', [ReferralController::class, 'directReferrals']);
    Route::post('/referral/withdrawals', [ReferralController::class, 'applyWithdrawal'])->middleware('throttle:3,1,client-referral-withdraw');

    Route::get('/services', [ServiceConsoleController::class, 'index']);
    Route::get('/services/grouped-overview', [ServiceConsoleController::class, 'groupedOverview']);
    Route::get('/services/{id}/config', [ServiceConsoleController::class, 'config']);
    Route::put('/services/{id}/name', [ServiceConsoleController::class, 'updateName']);
    Route::put('/services/{id}/remark', [ServiceConsoleController::class, 'updateRemark']);
    Route::get('/services/{id}/traffic-packages', [ServiceBillingController::class, 'trafficPackages']);
    Route::post('/services/{id}/traffic-packages/quote', [ServiceBillingController::class, 'quoteTrafficPackage'])->middleware('throttle:12,1,client-service-traffic-package-quote');
    Route::post('/services/{id}/traffic-packages/orders', [ServiceBillingController::class, 'createTrafficPackageOrder'])->middleware('throttle:6,1,client-service-traffic-package-order');
    Route::get('/services/{id}/upgrades', [ServiceBillingController::class, 'hostUpgradePreview']);
    Route::post('/services/{id}/upgrades/quotes', [ServiceBillingController::class, 'quoteHostUpgrade'])->middleware('throttle:12,1,client-service-host-upgrade-quote');
    Route::post('/services/{id}/upgrades/orders', [ServiceBillingController::class, 'createHostUpgradeOrder'])->middleware('throttle:6,1,client-service-host-upgrade-order');
    Route::get('/services/{id}/renewals', [ServiceBillingController::class, 'renewPreview']);
    Route::post('/services/{id}/renewals', [ServiceBillingController::class, 'createRenewOrder'])->middleware('throttle:6,1,client-service-renew');
    Route::put('/services/{id}/renewals/auto', [ServiceBillingController::class, 'updateAutoRenew'])->middleware('throttle:6,1,client-service-renew-auto');
    Route::get('/services/{id}/module-status', [ServiceConsoleController::class, 'moduleStatus']);
    Route::get('/services/{id}/power-status', [ServiceConsoleController::class, 'powerStatus'])->middleware('throttle:12,1,client-service-power-status');
    Route::get('/services/{id}/reinstallations/options', [ServiceConsoleController::class, 'reinstallOptions']);
    Route::get('/services/{id}/operation-logs', [ServiceConsoleController::class, 'operationLogs']);
    Route::get('/services/{id}/monitor', [ServiceConsoleController::class, 'monitor']);
    Route::get('/services/{id}/monitor/batch', [ServiceConsoleController::class, 'monitorBatch']);
    Route::get('/services/{id}/nat-forwardings', [ServiceNetworkController::class, 'natForwardings']);
    Route::post('/services/{id}/nat-forwardings', [ServiceNetworkController::class, 'createNatForwarding'])->middleware('throttle:10,1,client-service-nat-create');
    Route::delete('/services/{id}/nat-forwardings/{forwardingId}', [ServiceNetworkController::class, 'deleteNatForwarding'])->middleware('throttle:10,1,client-service-nat-delete');
    Route::get('/services/{id}/security-groups', [ServiceNetworkController::class, 'securityGroups']);
    Route::post('/services/{id}/security-groups', [ServiceNetworkController::class, 'createSecurityGroup'])->middleware('throttle:10,1,client-service-security-group-create');
    Route::get('/services/{id}/security-groups/{groupId}/rules', [ServiceNetworkController::class, 'securityGroupRules']);
    Route::post('/services/{id}/security-groups/{groupId}/apply', [ServiceNetworkController::class, 'applySecurityGroup'])->middleware('throttle:10,1,client-service-security-group-apply');
    Route::delete('/services/{id}/security-groups/{groupId}', [ServiceNetworkController::class, 'deleteSecurityGroup'])->middleware('throttle:10,1,client-service-security-group-delete');
    Route::post('/services/{id}/security-groups/{groupId}/rules', [ServiceNetworkController::class, 'createSecurityRule'])->middleware('throttle:10,1,client-service-security-rule-create');
    Route::delete('/services/{id}/security-groups/{groupId}/rules/{ruleId}', [ServiceNetworkController::class, 'deleteSecurityRule'])->middleware('throttle:10,1,client-service-security-rule-delete');
    Route::get('/services/{id}/vnc', [ServiceConsoleController::class, 'vnc']);
    Route::get('/services/{id}/connection', [ServiceController::class, 'connection']);
    Route::get('/services/{id}/runtime', [ServiceController::class, 'runtime']);
    Route::get('/services/{id}', [ServiceController::class, 'show']);
    Route::post('/services/{id}/power-actions', [ServiceConsoleController::class, 'power'])
        ->middleware('throttle:10,1,client-service-power');
    Route::post('/services/{id}/password-resets', [ServiceConsoleController::class, 'resetPassword'])
        ->middleware('throttle:6,1,client-service-password-reset');
    Route::post('/services/{id}/reinstallations', [ServiceConsoleController::class, 'reinstall'])
        ->middleware('throttle:6,1,client-service-reinstall');

    Route::get('/tickets', [TicketWorkflowController::class, 'index']);
    Route::get('/tickets/service-options', [TicketWorkflowController::class, 'serviceOptions']);
    Route::post('/tickets', [TicketWorkflowController::class, 'store'])->middleware('throttle:10,1,client-ticket-store');
    Route::post('/tickets/upload-images', [TicketWorkflowController::class, 'uploadImage'])->middleware('throttle:12,1,client-ticket-upload-image');
    Route::get('/tickets/{id}/replies', [TicketWorkflowController::class, 'replies']);
    Route::get('/tickets/{id}', [TicketWorkflowController::class, 'show']);
    Route::post('/tickets/{id}/replies', [TicketWorkflowController::class, 'reply'])->middleware('throttle:10,1,client-ticket-reply');
    Route::post('/tickets/{id}/replies/{reply}/recalls', [TicketWorkflowController::class, 'recallReply'])
        ->middleware('throttle:10,1,client-ticket-recall');
    Route::post('/tickets/{id}/closures', [TicketWorkflowController::class, 'close'])->middleware('throttle:10,1,client-ticket-close');
    Route::post('/tickets/{id}/reopen', [TicketWorkflowController::class, 'reopen'])->middleware('throttle:10,1,client-ticket-reopen');
});
