<?php

use App\Http\Middleware\AppendSecurityHeaders;
use App\Http\Middleware\AuthenticateOpenApi;
use App\Http\Middleware\CheckPermission;
use App\Http\Middleware\ConfigureTrustedProxies;
use App\Http\Middleware\EnsureAdminAuthenticated;
use App\Http\Middleware\EnsureClientAuthenticated;
use App\Http\Middleware\EnsureEmailIsVerified;
use App\Http\Middleware\LogOpenApiCall;
use App\Http\Middleware\LogOperation;
use App\Http\Middleware\SetJsonEncodingOptions;
use App\Http\Middleware\VerifyAlipayCallbackSignature;
use App\Http\Middleware\VerifyCallbackSignature;
use App\Http\Middleware\VerifyPaymentCallbackSignature;
use App\Support\ApiResponseBuilder;
use Illuminate\Auth\AuthenticationException;
use Illuminate\Contracts\Cache\LockTimeoutException;
use Illuminate\Database\Eloquent\ModelNotFoundException;
use Illuminate\Foundation\Application;
use Illuminate\Foundation\Configuration\Exceptions;
use Illuminate\Foundation\Configuration\Middleware;
use Illuminate\Http\Exceptions\ThrottleRequestsException;
use Illuminate\Http\Middleware\TrustProxies;
use Illuminate\Http\Request;
use Illuminate\Support\Facades\Route;
use Illuminate\Validation\ValidationException;
use Symfony\Component\HttpKernel\Exception\HttpExceptionInterface;
use Symfony\Component\HttpKernel\Exception\NotFoundHttpException;

// 新建文件/目录为组可写（664/775），避免 root cron 先创建当日日志后 PHP-FPM(www) 因 644 写入失败
umask(0002);

return Application::configure(basePath: dirname(__DIR__))
    ->withRouting(
        web: __DIR__.'/../routes/web.php',
        api: __DIR__.'/../routes/api.php',
        commands: __DIR__.'/../routes/console.php',
        health: '/up',
        then: function () {
            Route::middleware('api')
                ->prefix('api/v2/admin')
                ->group(base_path('routes/v2-admin.php'));

            Route::middleware('api')
                ->prefix('api/v2/client')
                ->group(base_path('routes/v2-client.php'));

            // 用户开放 API（API ID + API Key）：独立路由文件，鉴权由 open.api 中间件内做，
            // 不挂 auth:sanctum，与会话/Token 链路完全隔离。
            Route::middleware('api')
                ->prefix('api/open/v1')
                ->group(base_path('routes/open-v1.php'));

        },
    )
    ->withMiddleware(function (Middleware $middleware) {
        $middleware->api(
            prepend: [
                SetJsonEncodingOptions::class,
            ],
            append: [
                AppendSecurityHeaders::class,
                LogOperation::class,
            ]
        );

        // api 组全局限流兜底（限流器定义在 AppServiceProvider，120 次/分钟按 IP），
        // 防止公开端点被滥用时绕过端点级缓存直击应用与 DB；细粒度限流仍按路由保留。
        $middleware->throttleApi();

        $middleware->redirectGuestsTo(function (Request $request) {
            if ($request->is('api/*') || $request->expectsJson()) {
                return null;
            }

            return '/';
        });

        // 可信代理（B-10，M-42）：生产在 Nginx 反代之后，未声明可信代理时 $request->ip() 恒为
        // 反代地址，按 IP 的限流（含支付回调 60/min）退化为全站共用一个桶，轮询凭证的
        // IP 绑定也形同虚设。只信任 .env 显式列出的反代地址，不信任任意来源的 XFF。
        //
        // 必须在 handle 期读 config 而不是这里读 env：withMiddleware 回调在容器
        // make(HttpKernel) 时执行，此时 .env 尚未加载，env('TRUSTED_PROXIES') 恒为空。
        // 同时要替换框架默认的全局 TrustProxies——它在本中间件之后执行，
        // 会把可信列表重置为空，prepend 自己写的中间件等于被立刻抹掉。
        $middleware->replace(
            TrustProxies::class,
            ConfigureTrustedProxies::class,
        );

        // 维护模式豁免支付回调：窗口期 php artisan down 期间，网关回调必须仍能到达控制器，
        // 按正常链路落库并向网关 ack（否则网关重试耗尽、回调永久丢失）；业务端点仍返回 503。
        $middleware->preventRequestsDuringMaintenance(except: [
            'api/v2/client/payment/notify/*',
            'api/v2/client/payment/alipay/notify',
        ]);

        // api/* 走 api 中间件组本身不含 CSRF 校验，回调等路径无需任何例外配置。
        $middleware->validateCsrfTokens();

        $middleware->alias([
            'verified' => EnsureEmailIsVerified::class,
            'permission' => CheckPermission::class,
            'ensure.admin' => EnsureAdminAuthenticated::class,
            'ensure.client' => EnsureClientAuthenticated::class,
            'log.operation' => LogOperation::class,
            'verify.alipay.callback' => VerifyAlipayCallbackSignature::class,
            'verify.payment.callback' => VerifyPaymentCallbackSignature::class,
            'verify.callback' => VerifyCallbackSignature::class,
            'open.api' => AuthenticateOpenApi::class,
            'log.open_api' => LogOpenApiCall::class,
        ]);
    })
    ->withExceptions(function (Exceptions $exceptions) {
        $exceptions->render(function (AuthenticationException $exception, Request $request) {
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(40100, '未登录或登录已过期', null, 401);
            }

            return null;
        });

        $exceptions->render(function (ValidationException $exception, Request $request) {
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(42200, '参数验证失败', [
                    'errors' => $exception->errors(),
                ], 422);
            }

            return null;
        });

        $exceptions->render(function (ModelNotFoundException $exception, Request $request) {
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(40400, '请求的资源不存在', null, 404);
            }

            return null;
        });

        $exceptions->render(function (NotFoundHttpException $exception, Request $request) {
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(40400, '请求的接口不存在', null, 404);
            }

            return null;
        });

        // 限流触发统一返回中文 429 消息，避免 Symfony 默认英文文案。
        $exceptions->render(function (ThrottleRequestsException $exception, Request $request) {
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(42900, '请求过于频繁，请稍后再试', null, 429);
            }

            return null;
        });

        // 拿不到分布式锁统一回 409，而不是让它落到兜底 500。
        //
        // Cache::lock()->block() 超时抛的是 LockTimeoutException，语义是「同一动作正在
        // 处理中」——这是预期内的并发保护结果，不是服务端故障。此前只有在自己 catch
        // 了它的调用点（如 ServiceActionLock）才能得到 409，资金路径（充值下单、返佣
        // 结算）漏 catch 就会以 500 返回，前端只能提示「服务器内部错误」，用户会重试
        // 并再次撞锁。统一在这里转换，同时保留原始消息便于排查，但不把锁内部细节
        // （键名、owner）回给客户端。
        //
        // 业务码用 40901 而不是 40900：40900 在存量代码里承担了多种含义（邮箱已注册、
        // 余额不足、账户余额被并发修改、操作处理中），其中 FinanceAccountService 还拿
        // 40900 当乐观锁重试判据，锁超时挤进同一码会让「是不是并发写冲突」不可判定。
        // 40901 与 ProvisionLeaseBusyException 一致，专指「资源状态冲突 / 处理中」。
        $exceptions->render(function (LockTimeoutException $exception, Request $request) {
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(40901, '操作处理中，请稍后重试', null, 409);
            }

            return null;
        });

        // 维护模式必须原样保留 503：用 php artisan down 时，业务端点要返回可识别的 503
        // （而不是被兜底渲染成 500）；支付回调则显式豁免维护模式（见 withMiddleware 的
        // preventRequestsDuringMaintenance），由 PaymentCallbackController 正常落库并 ack。
        $exceptions->render(function (Throwable $exception, Request $request) {
            if (! $exception instanceof HttpExceptionInterface || $exception->getStatusCode() !== 503) {
                return null;
            }

            // api 侧显式回 503 信封：兜底 renderer 会把任何 Throwable 吞成 500，
            // 客户端与网关都无法区分「维护中」和「服务器炸了」。
            if ($request->is('api/*')) {
                return ApiResponseBuilder::error(50300, '系统维护中，请稍后再试', null, 503);
            }

            // 非 api 交给框架默认维护页。
            return null;
        });

        // 兜底渲染：未被上方专用渲染命中的异常统一转为标准 JSON 信封，
        // 避免 API 调用方拿到 Laravel 默认的 HTML 错误页或调试页。
        // debug 关闭时固定返回通用文案，防止异常消息、SQL 等细节泄漏；debug 开启时保留原始消息便于排查。
        $exceptions->render(function (Throwable $exception, Request $request) {
            if (! $request->is('api/*')) {
                return null;
            }

            $message = config('app.debug') === true && $exception->getMessage() !== ''
                ? $exception->getMessage()
                : '服务器内部错误，请稍后再试';

            return ApiResponseBuilder::error(50000, $message, null, 500);
        });

        // 首次部署时允许执行生成密钥和 Composer 发现命令，其余场景仍强制要求 APP_KEY 已配置。
        if (empty(config('app.key'))) {
            $currentCommand = PHP_SAPI === 'cli'
                ? trim((string) ($_SERVER['argv'][1] ?? ''))
                : '';

            $allowedCommands = [
                'key:generate',
                'package:discover',
                'config:clear',
                'cache:clear',
                'optimize:clear',
            ];

            if (! in_array($currentCommand, $allowedCommands, true)) {
                throw new RuntimeException('APP_KEY is not set. Run: php artisan key:generate');
            }
        }

        // 生产环境强制 APP_DEBUG=false，防止异常堆栈泄漏数据库凭证等敏感信息。
        // 使用 config() 而非 env()，确保 config:cache 后仍能正确检测。
        if (config('app.env') === 'production' && config('app.debug') === true) {
            throw new RuntimeException('APP_DEBUG must be false in production.');
        }

        // 生产环境禁止 sync 队列：sync 会在 HTTP 请求进程内直接执行 Job，
        // 支付回调里的履约兜底 Job 会退化为同步上游开通调用并拖死 worker，
        // 且 QueueDrainService 只认 database 队列，静默 skipped 不会有任何报错。
        if (config('app.env') === 'production' && config('queue.default') === 'sync') {
            throw new RuntimeException('生产环境 QUEUE_CONNECTION 禁止使用 sync。');
        }

        // 生产环境禁止 single 日志通道：single 不做轮转，日志文件会无限增长；
        // 既检查默认通道，也检查 stack 的直接子通道，避免通过 stack 间接绕过。
        if (config('app.env') === 'production') {
            $loggingDefault = (string) config('logging.default', 'daily');
            $loggingChannels = (array) config('logging.channels', []);
            $stackChannels = array_values(array_filter(array_map(
                static fn (mixed $channel): string => trim((string) $channel),
                (array) ($loggingChannels['stack']['channels'] ?? []),
            )));
            $dailyDays = (int) ($loggingChannels['daily']['days'] ?? 0);
            $apiLogDays = (int) ($loggingChannels['api-json']['handler_with']['maxFiles'] ?? 0);

            if ($loggingDefault === 'single' || in_array('single', $stackChannels, true)) {
                throw new RuntimeException('生产环境日志必须使用轮转通道，禁止 single。');
            }

            if ($dailyDays < 1) {
                throw new RuntimeException('生产环境 daily 日志保留天数必须大于 0。');
            }

            if ($apiLogDays < 1) {
                throw new RuntimeException('生产环境 API 日志保留天数必须大于 0。');
            }
        }
    })->create();
