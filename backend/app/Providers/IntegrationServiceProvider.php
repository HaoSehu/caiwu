<?php

declare(strict_types=1);

namespace App\Providers;

use App\Contracts\Integrations\Payments\PaymentGatewayInterface;
use App\Services\Integrations\Payments\PaymentGatewayManager;
use App\Services\Integrations\Payments\PaymentGatewayRegistry;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Mail\Contracts\MailDriver;
use App\Services\Mail\MailDriverManager;
use App\Services\Sms\Contracts\SmsDriver;
use App\Services\Sms\SmsDriverManager;
use App\Services\Sms\SmsUpstreamResolver;
use App\Services\Verification\Contracts\VerificationDriver;
use App\Services\Verification\VerificationDriverManager;
use Illuminate\Support\ServiceProvider;

class IntegrationServiceProvider extends ServiceProvider
{
    public function register(): void
    {
        $this->app->singleton(PaymentGatewayRegistry::class, function ($app): PaymentGatewayRegistry {
            return new PaymentGatewayRegistry(
                $app->make(PluginRuntimeRegistry::class)->resolveEntries(
                    PluginDomain::PAYMENT,
                    PaymentGatewayInterface::class,
                )
            );
        });

        $this->app->singleton(PaymentGatewayManager::class);

        $this->app->singleton(VerificationDriverManager::class, function ($app): VerificationDriverManager {
            return new VerificationDriverManager(
                $app->make(PluginRuntimeRegistry::class)->resolveEntries(
                    PluginDomain::VERIFICATION,
                    VerificationDriver::class,
                )
            );
        });

        $this->app->singleton(SmsDriverManager::class, function ($app): SmsDriverManager {
            return new SmsDriverManager(
                $app->make(PluginRuntimeRegistry::class)->resolveEntries(
                    PluginDomain::SMS,
                    SmsDriver::class,
                )
            );
        });

        // 售卖链路的上游解析，与上面的 SmsDriverManager（平台通知短信）完全分离：
        // 前者按通道 provider_key 取 upstream 域插件，后者只有一个全局驱动位。
        // 用 scoped 而非 singleton：解析结果依赖插件启用状态与磁盘清单，
        // 请求/任务边界重新解析，避免长驻进程读到旧的上游集合。
        $this->app->scoped(SmsUpstreamResolver::class);

        $this->app->singleton(MailDriverManager::class, function ($app): MailDriverManager {
            return new MailDriverManager(
                $app->make(PluginRuntimeRegistry::class)->resolveEntries(
                    PluginDomain::MAIL,
                    MailDriver::class,
                )
            );
        });
    }
}
