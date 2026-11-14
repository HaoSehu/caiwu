<?php

namespace App\Providers;

use App\Listeners\HeartbeatTaskTimedOutListener;
use App\Models\Setting;
use App\Services\Auth\LegacyPasswordVerifier;
use App\Services\Automation\Heartbeat\HeartbeatTaskRegistry;
use App\Services\ProductCatalog\ProductDisplayNameResolver;
use App\Services\ProductCatalog\ProductFullPathResolver;
use App\Services\ProductCatalog\ProductTypeResolver;
use App\Services\ProductCatalog\ReleaseResolver;
use App\Services\ProductCatalog\TemplateRegistry;
use App\Services\System\UploadedAssetReferenceService;
use Carbon\CarbonInterface;
use Illuminate\Cache\RateLimiting\Limit;
use Illuminate\Http\Request;
use Illuminate\Queue\Events\JobTimedOut;
use Illuminate\Support\Facades\Event;
use Illuminate\Support\Facades\RateLimiter;
use Illuminate\Support\ServiceProvider;
use Laravel\Sanctum\PersonalAccessToken;
use Laravel\Sanctum\Sanctum;

class AppServiceProvider extends ServiceProvider
{
    /**
     * 收敛数据库连接并注册若干单例。
     *
     * 连接部分把 database.connections 收敛到 mysql，防止误用其他驱动；
     * 但队列若被配置到独立连接（.env.example 公开的 DB_QUEUE_CONNECTION），
     * 必须把该连接定义一并保留：连接名被抹掉后 Schema::connection() 抛异常，
     * QueueDrainService 会误判为 jobs 表缺失并跳过消费，导致队列静默停摆。
     */
    public function register(): void
    {
        $connections = (array) config('database.connections', []);
        $keptConnections = ['mysql' => (array) ($connections['mysql'] ?? [])];

        // 队列被配置到独立数据库连接时保留其定义，避免「填了一个文档里公开的
        // 合法配置项 → 队列整体静默停摆」；未配置或指向 mysql 时行为不变。
        $queueConnection = trim((string) config('queue.connections.database.connection', ''));
        if ($queueConnection !== '' && $queueConnection !== 'mysql' && isset($connections[$queueConnection])) {
            $keptConnections[$queueConnection] = (array) $connections[$queueConnection];
        }

        config([
            'database.default' => 'mysql',
            'database.connections' => $keptConnections,
        ]);

        $this->app->singleton(UploadedAssetReferenceService::class);
        $this->app->singleton(
            LegacyPasswordVerifier::class,
            fn (): LegacyPasswordVerifier => new LegacyPasswordVerifier($this->app->tagged('auth.legacy_password_verifiers'))
        );
        // 任务注册表跨请求/跨 Job 复用：避免每个心跳 Job 重复扫描全部 Provider（插件清单、任务类实例化、契约校验）。
        $this->app->singleton(HeartbeatTaskRegistry::class);

        $this->app->singleton(ProductDisplayNameResolver::class);
        // 进程内缓存类型注册表，避免同一请求内反复查 product_types
        $this->app->singleton(ProductTypeResolver::class);
        $this->app->singleton(TemplateRegistry::class);
        $this->app->singleton(ReleaseResolver::class);
        $this->app->singleton(ProductFullPathResolver::class);
    }

    public function boot(): void
    {
        $this->loadSiteNameFromSettings();

        // 公开询价接口按 IP 收敛阈值：默认 throttle:60,1 不足以限制竞品批量抓取价格。
        // 但阈值也不能压太低：配置页每次改系统/版本/带宽都会触发询价，
        // 10/分钟会让正常用户连续选配置就被 429 打断（表现为价格error + 操作卡顿），
        // 这里取 60/分钟（约 1 次/秒），仍低于批量抓取的可持续速率。
        RateLimiter::for('product-quote', fn (Request $request) => Limit::perMinute(60)->by('product-quote:'.$request->ip()));

        // 公开目录/详情/库存接口按 IP 收敛：这些端点会联动上游实时库存拉取（浏览覆盖），
        // 过高的单 IP 频率会放大为对供应商接口的请求压力。60/分钟远高于正常浏览节奏。
        RateLimiter::for('site-product-browse', fn (Request $request) => Limit::perMinute(60)->by('site-product-browse:'.$request->ip()));

        // api 组全局限流兜底：防止公开端点被滥用时绕过缓存直击 DB。
        //
        // 事故背景：原实现一律按 IP 计 120/分钟。收银台每 5 秒轮询支付状态、
        // 充值页同频轮询、实名认证每 3 秒轮询，叠加列表/详情/资产刷新，正常用户
        // 3–5 分钟打满额度后，连余额/支付宝/微信/组合支付请求也一起 429
        // （四种支付方式共用同一全局桶）——这就是「用户付款被阻断」的根因。
        // 且按 IP 计数在 NAT/公司出口下会把互不相干的用户压进同一个桶。
        //
        // 现口径：已登录按用户 id、匿名按 IP 分桶计数。
        // throttle:api 位于 api 组最前，正常情况下早于 Authenticate:sanctum，
        // 此处 $request->user() 通常为 null；但 Sanctum 在部分入口（stateful /
        // 网关回调）会先行解析，且中间件顺序可随配置变化——所以这里按「能拿到
        // 用户就按用户、拿不到按 IP」自适应，两种情形都不会退化成 IP 共享桶。
        //
        // 阈值：已登录 600/分钟（轮询 + 页面切换 + 常规操作留足余量）；
        // 匿名 120/分钟（与原防刷口径一致）。
        //
        // 匿名键沿用原来的 `api:{IP}` 前缀：改名会让滚动发布期间新旧实例各用一个桶，
        // 同一 IP 的匿名额度短暂翻倍；键名本身不承载语义，保持原值即可平滑升级。
        RateLimiter::for('api', function (Request $request) {
            // 开放 API 由 AuthenticateOpenApi 在验签通过后按密钥计数（§2.4），
            // 因此不能落进这里的匿名 IP 桶，否则会与「每密钥独立配额」冲突；
            // 判定只看 URL，不依赖中间件顺序（ThrottleRequests 早于自定义路由中间件）。
            //
            // 但也绝不能直接 Limit::none()：验签失败不计入密钥配额，若开放路径完全不受
            // IP 约束，攻击者可用错误签名无限次打满验签与 DB 查询。这里给一个 IP 级前置
            // 桶挡住签名爆破与 api_id 枚举，通过验签后再叠加每密钥配额。
            if ($request->is('api/open/v1', 'api/open/v1/*')) {
                return Limit::perMinute(120)->by('open-api-ip:'.$request->ip());
            }

            $userId = (int) ($request->user()?->getAuthIdentifier() ?? 0);

            return $userId > 0
                ? Limit::perMinute(600)->by('authenticated-api:user:'.$userId)
                : Limit::perMinute(120)->by('api:'.$request->ip());
        });

        // 未认证前端入口按 IP 收敛：实名回调/二维码跳转与密码修改属于可被脚本化利用的端点，
        // 全局 120/分钟过宽，这里单独压到与业务节奏匹配的水平。
        RateLimiter::for('client-verification-callback', fn (Request $request) => Limit::perMinute(30)->by('client-verification-callback:'.$request->ip()));
        RateLimiter::for('client-verification-scan', fn (Request $request) => Limit::perMinute(30)->by('client-verification-scan:'.$request->ip()));
        RateLimiter::for('client-verification-init', fn (Request $request) => Limit::perMinute(5)->by('client-verification-init:'.$request->ip()));
        RateLimiter::for('client-password', fn (Request $request) => Limit::perMinute(5)->by('client-password:'.$request->ip()));

        // 管理端敏感写接口（人员、角色权限、数据库运维、系统设置、插件与推广）按操作者收敛，
        // 防止会话被盗后脚本化批量改权限/导出备份；已登录用户按 id 计数避免共享出口 IP 互相影响。
        // 阈值取 30/分钟：批量排序、逐条保存的常规后台操作不会被误伤，同时挡掉脚本化枚举。
        $adminSensitiveKey = static function (Request $request, string $prefix): string {
            $userId = (int) ($request->user()?->getAuthIdentifier() ?? 0);

            return $prefix.':'.($userId > 0 ? 'user:'.$userId : 'ip:'.$request->ip());
        };
        RateLimiter::for('admin-privilege-write', fn (Request $request) => Limit::perMinute(30)->by($adminSensitiveKey($request, 'admin-privilege-write')));

        // 心跳任务超时被杀时，Worker 在 SIGKILL 前同步派发 JobTimedOut；
        // 监听器把运行台账收敛为 retrying/failed，避免队列重试被状态 CAS 永久拒绝。
        Event::listen(JobTimedOut::class, HeartbeatTaskTimedOutListener::class);

        Sanctum::authenticateAccessTokensUsing(function (PersonalAccessToken $accessToken, bool $isValid): bool {
            if (! $isValid) {
                return false;
            }

            $idleTimeout = max((int) config('sanctum.idle_timeout', 0), 0);
            if ($idleTimeout <= 0) {
                return true;
            }

            $lastActiveAt = $accessToken->last_used_at ?? $accessToken->created_at;
            if (! $lastActiveAt instanceof CarbonInterface) {
                return true;
            }

            if ($lastActiveAt->lt(now()->subSeconds($idleTimeout))) {
                $accessToken->delete();

                return false;
            }

            return true;
        });
    }

    /**
     * 从数据库 settings 表加载管理员设置的站点名称，覆盖 config('app.name')。
     * Setting::getGroupRawValues 内部已有表存在性检查与进程内缓存（首迁移前静默返回空），
     * 这里不再预查 information_schema，避免每个请求固定多付一次元数据查询。
     */
    private function loadSiteNameFromSettings(): void
    {
        $siteName = trim((string) Setting::getValue('basic', 'site_name', ''));
        if ($siteName === '') {
            return;
        }

        config(['app.name' => $siteName]);
    }
}
