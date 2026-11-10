<?php

namespace App\Services\Auth;

use App\Constants\FinanceLedgerEventType;
use App\Exceptions\BusinessException;
use App\Jobs\SendTemplateEmailJob;
use App\Models\IntegrationPlugin;
use App\Models\User;
use App\Models\VerificationHistory;
use App\Services\Finance\Core\FinanceAccountService;
use App\Services\Integrations\Plugins\IntegrationDriverBindingResolver;
use App\Services\Integrations\Plugins\PluginConfigRepository;
use App\Services\Integrations\Plugins\PluginDomain;
use App\Services\Notification\UserNotificationService;
use App\Services\System\NotificationService;
use App\Services\Verification\Contracts\ProvidesVerificationFeeConfig;
use App\Services\Verification\Contracts\VerificationDriver;
use App\Services\Verification\Data\VerificationInitializeRequest;
use App\Services\Verification\Data\VerificationInitializeResult;
use App\Services\Verification\Data\VerificationScanUrlResult;
use App\Services\Verification\Data\VerificationStatusResult;
use App\Services\Verification\VerificationDriverManager;
use App\Support\CacheKey;
use App\Support\Money;
use App\Support\PublicUrl;
use App\Support\SchemaMetadataCache;
use App\Support\TextSanitizer;
use Illuminate\Support\Facades\Cache;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Log;
use Illuminate\Support\Str;

class VerificationService
{
    private const API_STATUS_SUCCESS = 200;

    private const API_STATUS_FAILED = 400;

    private const API_STATUS_NETWORK_ERROR = 500;

    private const RESULT_STATUS_SUCCESS = 1;

    private const RESULT_STATUS_FAILED = 2;

    private const RESULT_STATUS_NETWORK_ERROR = 3;

    private const RESULT_STATUS_PENDING = 4;

    private const RESULT_STATUS_UNBOUND = 5;

    private const VERIFICATION_TYPE_PERSONAL = 'personal';

    private const QR_CODE_URL_CACHE_PREFIX = 'verification:qrcode_url:';

    private const QR_CODE_URL_CACHE_TTL_SECONDS = 300;

    /** 认证状态轮询微缓存（秒）：pending/失败结果只压住 1 秒一次的重复查询。 */
    private const STATUS_CACHE_PENDING_TTL_SECONDS = 3;

    /** 认证状态轮询微缓存（秒）：成功态已落库，延长缓存只是减少重复上游查询。 */
    private const STATUS_CACHE_SUCCESS_TTL_SECONDS = 60;

    private VerificationDriverManager $driverManager;

    private ?bool $verificationHistoryTableAvailable = null;

    private ?array $verificationPluginConfigCache = null;

    /** @var array{plugin_id: int|null, plugin_key: string|null, plugin_name: string|null, driver_key: string|null}|null */
    private ?array $verificationChannelCache = null;

    private ?FinanceAccountService $financeAccounts = null;

    public function __construct(
        VerificationDriverManager $driverManager,
        private ?PluginConfigRepository $pluginConfigRepository = null,
        private ?IntegrationDriverBindingResolver $driverBindingResolver = null,
    ) {
        $this->driverManager = $driverManager;
    }

    public function initVerification(User $user, string $realname, string $idcard, string $certType = 'IDENTITY_CARD'): array
    {
        $verification = $this->getVerificationSnapshot($user);
        $previousCertifyId = $verification['certify_id'];

        $response = $this->getCertifyId($realname, $idcard, $certType);
        $this->assertSourceResponseSuccess($response, '认证初始化失败');

        $certifyId = $response->certifyId;

        DB::transaction(function () use ($user, $realname, $idcard, $certifyId): void {
            // 实名收费：免费次数内免费，超出后按插件配置扣余额（与状态持久化同事务保证原子）。
            $this->chargeVerificationIfNeeded($user);

            $updatedUser = $this->persistVerificationState($user, [
                'verification_status' => self::RESULT_STATUS_PENDING,
                'real_name' => $realname,
                'id_card' => $idcard,
                'certify_id' => $certifyId,
                'verification_message' => '等待认证',
                'last_submitted_at' => now(),
                'verified_at' => null,
            ]);

            $this->createHistoryEntry($updatedUser, $certifyId);
        });

        if ($previousCertifyId !== '' && $previousCertifyId !== $certifyId) {
            $this->forgetQrCodeUrlCache($previousCertifyId);
        }

        return [
            'certify_id' => $certifyId,
            'status' => self::RESULT_STATUS_SUCCESS,
            'message' => '实名认证初始化成功',
        ];
    }

    public function startVerificationSession(User $user, string $realname, string $idcard, string $certType = 'IDENTITY_CARD'): array
    {
        $result = $this->initVerification($user, $realname, $idcard, $certType);
        $qrcode = $this->generateQrCode($result['certify_id']);

        return array_merge($result, $qrcode);
    }

    public function generateQrCode(string $certifyId): array
    {
        $response = $this->generateScanForm($certifyId);
        $this->assertSourceResponseSuccess($response, '获取认证链接失败');

        $remoteUrl = trim($response->url);
        if (! $this->isValidRemoteUrl($remoteUrl)) {
            throw new BusinessException('生成认证链接失败', 42200);
        }

        $expiresAt = now()->addSeconds(self::QR_CODE_URL_CACHE_TTL_SECONDS);
        $proxyUrl = $this->buildQrCodeProxyUrl($certifyId);
        $this->cacheQrCodeUrl($certifyId, $remoteUrl, $expiresAt);

        return [
            'url' => $proxyUrl,
            'qrcode_url' => $proxyUrl,
            'expires_at' => $expiresAt->toIso8601String(),
            'expires_in_seconds' => self::QR_CODE_URL_CACHE_TTL_SECONDS,
        ];
    }

    public function resolveQrCodeRedirectUrl(string $certifyId): string
    {
        $certifyId = trim($certifyId);
        if ($certifyId === '') {
            throw new BusinessException('认证会话不存在或已失效', 42200);
        }

        $cachedUrl = Cache::get($this->buildQrCodeUrlCacheKey($certifyId));
        if (is_string($cachedUrl) && $this->isValidRemoteUrl($cachedUrl)) {
            return $cachedUrl;
        }

        $this->forgetQrCodeUrlCache($certifyId);

        throw new BusinessException('认证二维码已失效，请重新生成', 42200);
    }

    public function closeQrCodeSession(string $certifyId): void
    {
        $certifyId = trim($certifyId);
        if ($certifyId === '') {
            return;
        }

        $this->forgetQrCodeUrlCache($certifyId);
    }

    public function queryStatus(string $certifyId): array
    {
        // 前端每 1 秒轮询认证状态：按 certify_id 做服务端微缓存，把高频轮询收敛为
        // 对第三方的低频查询；pending 结果缓存 3 秒、终态成功缓存 60 秒（成功状态
        // 已由 syncUserStatus 落库，延长缓存只是减少无意义的重复上游查询）。
        // 网络错误不缓存，且不再做请求内 3 次重试 + usleep——轮询本身就是重试机制，
        // 立即返回网络错误状态由前端下一轮轮询兜底，避免第三方抖动时单请求挂起 90 秒。
        $cacheKey = CacheKey::verificationStatus($certifyId);
        $cached = Cache::get($cacheKey);
        if (is_array($cached)) {
            return $cached;
        }

        $result = $this->getAliyunAuthStatus($certifyId);

        if ($result->status === self::RESULT_STATUS_NETWORK_ERROR) {
            return [
                'status' => self::RESULT_STATUS_NETWORK_ERROR,
                'msg' => '网络请求失败，请刷新页面重试',
            ];
        }

        $payload = $result->toArray();
        $ttlSeconds = (int) ($payload['status'] ?? null) === self::RESULT_STATUS_SUCCESS
            ? self::STATUS_CACHE_SUCCESS_TTL_SECONDS
            : self::STATUS_CACHE_PENDING_TTL_SECONDS;
        Cache::put($cacheKey, $payload, now()->addSeconds($ttlSeconds));

        return $payload;
    }

    public function syncUserStatus(User $user, array $result, ?string $certifyId = null): User
    {
        $verification = $this->getVerificationSnapshot($user);
        $updatedUser = $user;

        DB::transaction(function () use ($user, $result, $certifyId, $verification, &$updatedUser): void {
            $payload = [
                'verification_message' => (string) ($result['msg'] ?? ''),
            ];

            if ($certifyId) {
                $payload['certify_id'] = $certifyId;
            }

            if (($result['status'] ?? null) === self::RESULT_STATUS_SUCCESS) {
                $payload['verification_status'] = User::VERIFICATION_STATUS_VERIFIED;
                $payload['verification_message'] = (string) ($result['msg'] ?? '审核通过');
                $payload['verified_at'] = now();
                // 实名通过即把用户名落成真实姓名（真实姓名 > 自定义）；用户之后在个人中心
                // 改回自定义昵称仍然生效，解绑不回滚。只在「未认证 → 已认证」的跃迁上写，
                // 已认证用户再次触发查询时不得把用户改过的昵称覆盖回真实姓名。
                if ($verification['verification_status'] !== User::VERIFICATION_STATUS_VERIFIED) {
                    $realNameNickname = $this->resolvedRealNameNickname($verification);
                    if ($realNameNickname !== null) {
                        $payload['nickname'] = $realNameNickname;
                    }
                }
            } elseif (($result['status'] ?? null) === self::RESULT_STATUS_NETWORK_ERROR) {
                $payload['verification_status'] = $verification['verification_status'] > 0
                    ? $verification['verification_status']
                    : self::RESULT_STATUS_PENDING;
                // 网络错误保留原认证状态与消息：不得把 pending 用户的文案覆盖为"网络请求失败"。
                $payload['verification_message'] = (string) ($verification['verification_message'] ?? '');
            } elseif (($result['status'] ?? null) === self::RESULT_STATUS_PENDING) {
                $payload['verification_status'] = self::RESULT_STATUS_PENDING;
            } else {
                $payload['verification_status'] = User::VERIFICATION_STATUS_FAILED;
                $payload['verified_at'] = null;
            }

            if (! $this->verificationPayloadDiffersFromSnapshot($verification, $payload)) {
                // 轮询期间状态与消息均未变化：跳过写库，避免每 1 秒一次的无意义 UPDATE 放大。
                return;
            }

            $updatedUser = $this->persistVerificationState($user, $payload);
            $this->syncHistoryEntry($updatedUser, $certifyId);

            // 实名认证结果站内消息：仅在状态真正跃迁时发一次，避免轮询重复写入
            $previousStatus = (int) ($verification['verification_status'] ?? 0);
            $nextStatus = (int) ($updatedUser->verification_status ?? 0);

            if ($nextStatus === 2 && $previousStatus !== 2) {
                app(UserNotificationService::class)->createForScene(
                    (int) $updatedUser->id,
                    'real_name_approved',
                    '实名认证已通过',
                    '您提交的实名认证审核已通过，可以正常使用全部服务。',
                    '/client/profile',
                    ['display_name' => (string) ($updatedUser->display_name ?? '')],
                    []
                );

                // 实名通过同时有邮件/短信模板；此前只写了站内消息，
                // 邮件与短信场景没有被调用。纯手机号用户没有邮箱，任务也支持
                // 直接携带 mobile/accountId 只发短信。
                $approvalEmail = trim((string) ($updatedUser->email ?? ''));
                $approvalMobile = trim((string) ($updatedUser->phone ?? ''));
                if ($approvalEmail !== '' || $approvalMobile !== '') {
                    SendTemplateEmailJob::dispatch(
                        $approvalEmail,
                        NotificationService::TEMPLATE_REAL_NAME_APPROVED,
                        [
                            'display_name' => (string) ($updatedUser->display_name ?? ''),
                            'username' => (string) ($updatedUser->username ?? ''),
                        ],
                        $approvalMobile,
                        (int) $updatedUser->id,
                    );
                }
            } elseif ($nextStatus === 3 && $previousStatus !== 3) {
                $rejectReason = (string) ($updatedUser->verification_message ?? '');
                $rejectReason = $rejectReason !== '' ? $rejectReason : '资料不符合要求';

                app(UserNotificationService::class)->createForScene(
                    (int) $updatedUser->id,
                    'real_name_rejected',
                    '实名认证未通过',
                    "您提交的实名认证审核未通过，原因：{$rejectReason}。请补充资料后重新提交。",
                    '/client/profile',
                    ['reason' => $rejectReason],
                    []
                );
            }
        });

        return $updatedUser->fresh() ?? $updatedUser;
    }

    public function restartVerificationSession(User $user): array
    {
        $verification = $this->getVerificationSnapshot($user);
        $realName = $verification['real_name'];
        $idCard = $verification['id_card'];

        if ($realName === '' || $idCard === '') {
            throw new BusinessException('缺少实名认证信息，无法重新生成会话，请重新提交认证资料', 42200);
        }

        $result = $this->initVerification($user, $realName, $idCard);
        $qrcode = $this->generateQrCode($result['certify_id']);

        return array_merge($result, $qrcode);
    }

    public function getConfigSummary(): array
    {
        $config = $this->activeVerificationPluginConfig();
        $api = (string) ($config['api'] ?? '');
        $key = (string) ($config['key'] ?? '');
        $feeConfig = $this->safeFeeConfig();
        $context = $this->driverBindingResolver()->verificationContext();

        return [
            'verification_api_masked' => $this->maskConfigValue($api),
            'verification_biz_code' => $this->resolvedBizCode(),
            'configured' => trim($api) !== '' && trim($key) !== '',
            'driver_key' => $context['driver_key'],
            'plugin_id' => $context['plugin_id'],
            'free_attempts' => $feeConfig['free_attempts'],
            'retry_fee' => $feeConfig['retry_fee'],
            'charge_enabled' => $feeConfig['charge_enabled'],
            'amount' => $feeConfig['amount'],
        ];
    }

    public function feeConfig(): array
    {
        $driver = $this->driver();

        if ($driver instanceof ProvidesVerificationFeeConfig) {
            return $driver->feeConfig()->toArray();
        }

        return [
            'free_attempts' => 0,
            'retry_fee' => 0.0,
            'charge_enabled' => false,
            'amount' => 0.0,
        ];
    }

    public function unbind(User $user, ?int $adminUserId = null, ?string $adminName = null, ?string $rejectReason = null): array
    {
        $verification = $this->getVerificationSnapshot($user);
        $realName = $verification['real_name'];
        $idCard = $verification['id_card'];
        $certifyId = $verification['certify_id'];
        $resolvedRejectReason = trim((string) $rejectReason);
        $rejectMessage = $resolvedRejectReason !== '' ? $resolvedRejectReason : '管理员驳回';

        if ($verification['verification_status'] !== User::VERIFICATION_STATUS_VERIFIED) {
            throw new BusinessException('该用户未通过实名认证，无法解绑', 42200);
        }

        DB::transaction(function () use ($user, $realName, $idCard, $certifyId, $rejectMessage): void {
            $this->persistVerificationState($user, [
                'verification_status' => self::RESULT_STATUS_UNBOUND,
                'verification_message' => $rejectMessage,
                'certify_id' => null,
                'verified_at' => null,
            ]);

            if (! $this->canPersistVerificationHistory()) {
                return;
            }

            try {
                VerificationHistory::create(array_merge([
                    'user_id' => $user->id,
                    'real_name' => $realName,
                    'id_card' => $idCard,
                    'verification_status' => self::RESULT_STATUS_UNBOUND,
                    'verification_message' => $rejectMessage,
                    'verification_certify_id' => $certifyId,
                    'verification_biz_code' => $this->resolvedBizCode(),
                    'verification_type' => self::VERIFICATION_TYPE_PERSONAL,
                    'submitted_at' => now(),
                    'completed_at' => now(),
                ], $this->resolveVerificationChannel()));
            } catch (\Throwable $exception) {
                $this->handleHistoryPersistenceFailure('unbind', $exception, [
                    'user_id' => $user->id,
                    'verification_certify_id' => $certifyId,
                ]);
            }
        });

        return [
            'user_id' => $user->id,
            'real_name' => $this->maskName($realName),
            'unbound_at' => now()->format('Y-m-d H:i:s'),
            'operator' => $adminName ?? '系统',
            'reject_reason' => $rejectMessage,
        ];
    }

    private function getCertifyId(string $realname, string $idcard, string $certType): VerificationInitializeResult
    {
        $returnUrl = $this->resolveCallbackUrl();

        return $this->driver()->initialize(new VerificationInitializeRequest($realname, $idcard, $certType, $returnUrl));
    }

    private function generateScanForm(string $certifyId): VerificationScanUrlResult
    {
        return $this->driver()->generateScanUrl($certifyId);
    }

    private function getAliyunAuthStatus(string $certifyId): VerificationStatusResult
    {
        return $this->driver()->queryStatus($certifyId);
    }

    private function driver(): VerificationDriver
    {
        return $this->driverManager->resolve();
    }

    private function assertSourceResponseSuccess(
        VerificationInitializeResult|VerificationScanUrlResult $response,
        string $fallbackMessage,
    ): void {
        $status = $response->status;
        if ($status === self::API_STATUS_SUCCESS) {
            return;
        }

        $message = trim($response->message) ?: $fallbackMessage;
        $errorCode = $status === self::API_STATUS_NETWORK_ERROR ? 50000 : 42200;

        throw new BusinessException($message, $errorCode);
    }

    private function createHistoryEntry(User $user, string $certifyId): void
    {
        if (! $this->canPersistVerificationHistory()) {
            return;
        }

        try {
            VerificationHistory::create(array_merge([
                'user_id' => $user->id,
                'real_name' => (string) $user->real_name,
                'id_card' => (string) $user->id_card,
                'verification_status' => self::RESULT_STATUS_PENDING,
                'verification_message' => (string) $user->verification_message,
                'verification_certify_id' => $certifyId,
                'verification_biz_code' => $this->resolvedBizCode(),
                'verification_type' => self::VERIFICATION_TYPE_PERSONAL,
                'submitted_at' => now(),
            ], $this->resolveVerificationChannel()));
        } catch (\Throwable $exception) {
            $this->handleHistoryPersistenceFailure('create', $exception, [
                'user_id' => $user->id,
                'verification_certify_id' => $certifyId,
            ]);
        }
    }

    private function syncHistoryEntry(User $user, ?string $certifyId = null): void
    {
        if (! $this->canPersistVerificationHistory()) {
            return;
        }

        try {
            $query = VerificationHistory::query()
                ->where('user_id', $user->id);

            if ($certifyId) {
                $query->where('verification_certify_id', $certifyId);
            }

            $history = $query
                ->orderByDesc('submitted_at')
                ->orderByDesc('id')
                ->first();

            if (! $history) {
                $history = VerificationHistory::create(array_merge([
                    'user_id' => $user->id,
                    'real_name' => (string) $user->real_name,
                    'id_card' => (string) $user->id_card,
                    'verification_status' => (int) $user->verification_status,
                    'verification_message' => (string) $user->verification_message,
                    'verification_certify_id' => $certifyId ?: $user->verification_certify_id,
                    'verification_biz_code' => $this->resolvedBizCode(),
                    'verification_type' => self::VERIFICATION_TYPE_PERSONAL,
                    'submitted_at' => now(),
                ], $this->resolveVerificationChannel()));
            }

            $status = (int) $user->verification_status;

            $history->forceFill(array_merge([
                'real_name' => (string) $user->real_name,
                'id_card' => (string) $user->id_card,
                'verification_status' => $status,
                'verification_message' => (string) $user->verification_message,
                'verification_certify_id' => $certifyId ?: $history->verification_certify_id,
                'verification_biz_code' => $this->resolvedBizCode(),
                'verification_type' => self::VERIFICATION_TYPE_PERSONAL,
                'completed_at' => in_array($status, [2, 3, self::RESULT_STATUS_UNBOUND], true) ? ($user->verified_at ?? now()) : null,
            ], $this->resolveVerificationChannel()))->save();
        } catch (\Throwable $exception) {
            $this->handleHistoryPersistenceFailure('sync', $exception, [
                'user_id' => $user->id,
                'verification_certify_id' => $certifyId ?: (string) $user->verification_certify_id,
            ]);
        }
    }

    private function canPersistVerificationHistory(): bool
    {
        if ($this->verificationHistoryTableAvailable !== null) {
            return $this->verificationHistoryTableAvailable;
        }

        try {
            return $this->verificationHistoryTableAvailable = SchemaMetadataCache::hasTable('verification_histories');
        } catch (\Throwable $exception) {
            $this->verificationHistoryTableAvailable = false;

            Log::warning('[实名认证] verificationHistory-表检查失败', [
                'error' => $exception->getMessage(),
            ]);

            return false;
        }
    }

    private function handleHistoryPersistenceFailure(string $action, \Throwable $exception, array $context = []): void
    {
        if (str_contains(strtolower($exception->getMessage()), 'verification_histories')) {
            $this->verificationHistoryTableAvailable = false;
        }

        Log::warning('[实名认证] verificationHistory-'.$action.'-失败', array_merge($context, [
            'error' => $exception->getMessage(),
        ]));
    }

    private function resolveCallbackUrl(): string
    {
        return PublicUrl::api('/api/v2/client/verification/callback');
    }

    private function cacheQrCodeUrl(string $certifyId, string $remoteUrl, ?\DateTimeInterface $expiresAt = null): void
    {
        Cache::put(
            $this->buildQrCodeUrlCacheKey($certifyId),
            $remoteUrl,
            $expiresAt ?? now()->addSeconds(self::QR_CODE_URL_CACHE_TTL_SECONDS)
        );
    }

    private function forgetQrCodeUrlCache(string $certifyId): void
    {
        Cache::forget($this->buildQrCodeUrlCacheKey($certifyId));
    }

    private function buildQrCodeProxyUrl(string $certifyId): string
    {
        return PublicUrl::api('/api/v2/client/verification/scan?certify_id='.rawurlencode($certifyId));
    }

    private function resolvedBizCode(): string
    {
        $bizCode = trim((string) ($this->activeVerificationPluginConfig()['biz_code'] ?? ''));

        return $bizCode !== '' ? $bizCode : 'FACE';
    }

    /**
     * 本次实名认证所使用的插件与通道快照（V-02）：提交、同步、解绑三处写入统一取这份结果，
     * 记录自身即可回答「用的哪个实名插件、哪条驱动」，不必回查 integration_plugins。
     *
     * @return array<string, mixed>
     */
    private function resolveVerificationChannel(): array
    {
        if ($this->verificationChannelCache !== null) {
            return $this->verificationChannelCache;
        }

        $driverKey = '';

        // 先取本次实际使用的驱动，再用它反查绑定上下文；两者必须指向同一通道，
        // 否则切换插件后历史记录会写错插件快照。
        try {
            $driverKey = trim((string) $this->driver()->key());
        } catch (\Throwable) {
            $driverKey = '';
        }

        $pluginId = 0;

        try {
            $context = $this->driverBindingResolver()->verificationContext($driverKey !== '' ? $driverKey : null);
            $pluginId = (int) ($context['plugin_id'] ?? 0);
            if ($driverKey === '') {
                $driverKey = trim((string) $context['driver_key']);
            }
        } catch (\Throwable) {
            $pluginId = 0;
        }

        $plugin = null;
        if ($pluginId > 0) {
            $plugin = IntegrationPlugin::query()->whereKey($pluginId)->first();
        }

        if (! $plugin instanceof IntegrationPlugin && $driverKey !== '') {
            try {
                $plugin = $this->activeVerificationPlugin();
            } catch (\Throwable) {
                $plugin = null;
            }
        }

        $channel = [
            'plugin_id' => $plugin instanceof IntegrationPlugin ? (int) $plugin->id : ($pluginId > 0 ? $pluginId : null),
            'plugin_key' => $plugin instanceof IntegrationPlugin ? (string) $plugin->plugin_key : null,
            'plugin_name' => $plugin instanceof IntegrationPlugin ? (string) $plugin->name : null,
            'driver_key' => $driverKey !== '' ? $driverKey : null,
        ];

        foreach (array_keys($channel) as $column) {
            if ($channel[$column] === null || $channel[$column] === '') {
                unset($channel[$column]);

                continue;
            }

            if (! SchemaMetadataCache::hasColumn('verification_histories', $column)) {
                unset($channel[$column]);
            }
        }

        return $this->verificationChannelCache = $channel;
    }

    /**
     * @return array<string, mixed>
     */
    private function activeVerificationPluginConfig(): array
    {
        if ($this->verificationPluginConfigCache !== null) {
            return $this->verificationPluginConfigCache;
        }

        $plugin = $this->activeVerificationPlugin();
        if (! $plugin instanceof IntegrationPlugin) {
            return $this->verificationPluginConfigCache = [];
        }

        return $this->verificationPluginConfigCache = $this->pluginConfigRepository()->resolvedConfig($plugin);
    }

    private function activeVerificationPlugin(): ?IntegrationPlugin
    {
        if (! SchemaMetadataCache::hasTable('integration_plugins')) {
            return null;
        }

        $context = $this->driverBindingResolver()->verificationContext();
        $pluginId = (int) ($context['plugin_id'] ?? 0);
        if ($pluginId > 0) {
            $plugin = IntegrationPlugin::query()->whereKey($pluginId)->first();
            if ($plugin instanceof IntegrationPlugin) {
                return $plugin;
            }
        }

        $driverKey = trim((string) ($context['driver_key'] ?? ''));
        if ($driverKey === '') {
            return null;
        }

        // A-03：plugin_key 与 slug 是两套标识，反查只认 plugin_key，不再用目录名兜底。
        return IntegrationPlugin::query()
            ->where('domain', PluginDomain::VERIFICATION)
            ->where('status', IntegrationPlugin::STATUS_ENABLED)
            ->where('plugin_key', $driverKey)
            ->orderByDesc('id')
            ->first();
    }

    /**
     * @return array{free_attempts: int, retry_fee: float, charge_enabled: bool, amount: float}
     */
    private function safeFeeConfig(): array
    {
        try {
            return $this->feeConfig();
        } catch (\Throwable) {
            return [
                'free_attempts' => 0,
                'retry_fee' => 0.0,
                'charge_enabled' => false,
                'amount' => 0.0,
            ];
        }
    }

    /**
     * 实名收费消费点：免费次数内免费，超出后每次认证从账户余额扣取认证费用。
     * 需在实名状态持久化同一事务内调用，余额不足抛出业务异常回滚本次认证发起。
     */
    private function chargeVerificationIfNeeded(User $user): void
    {
        $feeConfig = $this->safeFeeConfig();
        if (! (bool) ($feeConfig['charge_enabled'] ?? false)) {
            return;
        }

        $freeAttempts = max((int) ($feeConfig['free_attempts'] ?? 0), 0);
        $feeAmount = round(max((float) ($feeConfig['retry_fee'] ?? $feeConfig['amount'] ?? 0), 0), 2);
        if ($feeAmount <= 0) {
            return;
        }

        // 已提交次数（含成功/失败/待认证）在免费次数内则免费。
        if ($this->countSubmittedVerifications($user) < $freeAttempts) {
            return;
        }

        // 锁序契约：资金链路统一先锁 users 再锁 finance_accounts（见 FinanceAccountService::lockAccount）。
        // 本方法此前先 balanceCents(lock=true) 锁账户、再由 debit() 内部锁用户，
        // 与支付/退款链路顺序相反，并发时会交叉死锁；这里先锁用户行对齐锁序。
        $lockedUser = User::query()->lockForUpdate()->findOrFail($user->id);

        $accounts = $this->financeAccounts();
        $feeCents = Money::toCents($feeAmount);
        throw_if(
            $accounts->balanceCents((int) $lockedUser->id, true) < $feeCents,
            new BusinessException('实名认证需要支付认证费用，当前余额不足', 42200)
        );

        // 系统按配置自动扣费；trace 取当前请求的 X-Request-Id（缺失时按平台约定生成 auto:uuid），
        // 保证认证费流水可与发起请求的日志串联。
        $accounts->debit(
            (int) $lockedUser->id,
            $feeCents,
            FinanceLedgerEventType::VERIFICATION_FEE,
            [
                'source_type' => 'verification',
                'remark' => '实名认证费用',
                'operator_type' => 'system',
                'operator_name' => 'system',
                'trace_id' => $this->currentTraceId(),
            ],
        );
    }

    /** 当前请求链路号：优先取中间件生成的 X-Request-Id，非 HTTP 上下文生成 auto:uuid。 */
    private function currentTraceId(): string
    {
        $header = trim((string) request()->header('X-Request-Id', ''));
        if ($header !== '') {
            return $header;
        }

        return 'auto:'.Str::uuid()->toString();
    }

    private function financeAccounts(): FinanceAccountService
    {
        return $this->financeAccounts ??= app(FinanceAccountService::class);
    }

    /**
     * 统计用户历史提交实名认证的次数（VerificationHistory 逐次记录）。
     * 历史表不可用时回退为按用户实名快照估算，避免收费误判。
     */
    private function countSubmittedVerifications(User $user): int
    {
        if (! $this->canPersistVerificationHistory()) {
            return (int) $user->verification_status > 0 ? 1 : 0;
        }

        return (int) VerificationHistory::query()
            ->where('user_id', (int) $user->id)
            ->count();
    }

    private function pluginConfigRepository(): PluginConfigRepository
    {
        return $this->pluginConfigRepository ??= app(PluginConfigRepository::class);
    }

    private function driverBindingResolver(): IntegrationDriverBindingResolver
    {
        return $this->driverBindingResolver ??= app(IntegrationDriverBindingResolver::class);
    }

    private function buildQrCodeUrlCacheKey(string $certifyId): string
    {
        return self::QR_CODE_URL_CACHE_PREFIX.md5($certifyId);
    }

    private function isValidRemoteUrl(string $url): bool
    {
        if ($url === '' || filter_var($url, FILTER_VALIDATE_URL) === false) {
            return false;
        }

        return str_starts_with($url, 'http://') || str_starts_with($url, 'https://');
    }

    private function maskConfigValue(string $value): string
    {
        $value = trim($value);
        if ($value === '') {
            return '';
        }

        $length = mb_strlen($value);
        if ($length <= 8) {
            return '已配置';
        }

        return mb_substr($value, 0, 4).'******'.mb_substr($value, -4);
    }

    private function maskName(string $name): string
    {
        $len = mb_strlen($name);
        if ($len <= 1) {
            return '*';
        }

        if ($len === 2) {
            return mb_substr($name, 0, 1).'*';
        }

        return mb_substr($name, 0, 1).str_repeat('*', $len - 2).mb_substr($name, -1);
    }

    private function maskIdCard(string $idcard): string
    {
        $len = strlen($idcard);
        if ($len < 8) {
            return str_repeat('*', $len);
        }

        return substr($idcard, 0, 4).str_repeat('*', $len - 8).substr($idcard, -4);
    }

    /**
     * 判断待写库的实名状态字段是否与当前快照一致；一致时跳过写库，抑制状态轮询写放大。
     *
     * @param  array<string, mixed>  $snapshot
     * @param  array<string, mixed>  $payload
     */
    private function verificationPayloadDiffersFromSnapshot(array $snapshot, array $payload): bool
    {
        if (array_key_exists('verification_status', $payload)
            && (int) ($snapshot['verification_status'] ?? 0) !== (int) $payload['verification_status']) {
            return true;
        }

        if (array_key_exists('verification_message', $payload)
            && trim((string) ($snapshot['verification_message'] ?? '')) !== trim((string) $payload['verification_message'])) {
            return true;
        }

        if (array_key_exists('certify_id', $payload)
            && trim((string) ($snapshot['certify_id'] ?? '')) !== trim((string) $payload['certify_id'])) {
            return true;
        }

        // verified_at 只关注“是否已设置”：成功态必然已设置，失败/解绑态必然清空。
        // 状态未变化时时间精度差异不应触发写库，避免成功态重复同步反复 UPDATE。
        if (array_key_exists('verified_at', $payload)
            && ! $this->sameVerifiedAtPresence($snapshot['verified_at'] ?? null, $payload['verified_at'])) {
            return true;
        }

        return false;
    }

    private function sameVerifiedAtPresence(mixed $left, mixed $right): bool
    {
        return $this->isBlankDateTime($left) === $this->isBlankDateTime($right);
    }

    private function isBlankDateTime(mixed $value): bool
    {
        return $value === null || $value === '' || $value === '0000-00-00 00:00:00';
    }

    private function getVerificationSnapshot(User $user): array
    {
        $freshUser = $user->exists ? ($user->fresh() ?? $user) : $user;

        $realName = trim((string) $freshUser->real_name);
        $idCard = trim((string) $freshUser->id_card);
        $certifyId = trim((string) ($freshUser->verification_certify_id ?? ''));
        $verificationStatus = (int) $freshUser->verification_status;
        if ($verificationStatus === 0 && (int) $freshUser->is_verified === 1) {
            $verificationStatus = 2;
        }

        $verificationMessage = trim((string) $freshUser->verification_message);
        $verifiedAt = $freshUser->verified_at;

        return [
            'real_name' => $realName,
            'id_card' => $idCard,
            'certify_id' => $certifyId,
            'verification_status' => $verificationStatus,
            'verification_message' => $verificationMessage,
            'verified_at' => $verifiedAt,
        ];
    }

    private function persistVerificationState(User $user, array $payload): User
    {
        $lockedUser = User::query()->lockForUpdate()->findOrFail($user->id);
        $userPayload = [];

        if (array_key_exists('verification_status', $payload)) {
            // 单一写口：verification_status 是实名状态真源，is_verified 只作为
            // 历史兼容列由这里派生维护，其他任何地方不得独立写 is_verified。
            $status = (int) $payload['verification_status'];
            $userPayload['verification_status'] = $status;
            $userPayload['is_verified'] = $status === 2 ? 1 : 0;
        }

        if (array_key_exists('real_name', $payload)) {
            $userPayload['real_name'] = $this->nullableString($payload['real_name']);
        }

        if (array_key_exists('nickname', $payload)) {
            $userPayload['nickname'] = $this->nullableString($payload['nickname']);
        }

        if (array_key_exists('id_card', $payload)) {
            // User 的 cast 统一负责加密；这里预加密会在模型保存时再次加密。
            $userPayload['id_card'] = $payload['id_card'];
        }

        if (array_key_exists('certify_id', $payload)) {
            $userPayload['verification_certify_id'] = $this->nullableString($payload['certify_id']);
        }

        if (array_key_exists('verification_message', $payload)) {
            $userPayload['verification_message'] = (string) ($payload['verification_message'] ?? '');
        }

        if (array_key_exists('verified_at', $payload)) {
            $userPayload['verified_at'] = $payload['verified_at'];
        }

        if ($userPayload !== []) {
            $lockedUser->forceFill($userPayload)->save();
        }

        return $lockedUser->fresh() ?? $lockedUser;
    }

    private function nullableString(mixed $value): ?string
    {
        $normalized = trim((string) $value);

        return $normalized === '' ? null : $normalized;
    }

    /**
     * 实名通过时要落成用户名的真实姓名。
     *
     * 取认证快照里的 real_name（getVerificationSnapshot 读的是库中最新值，initVerification
     * 已把本次提交的姓名落库）。为空时返回 null，避免写空值把用户原有用户名清掉。
     *
     * @param  array<string, mixed>  $verification
     */
    private function resolvedRealNameNickname(array $verification): ?string
    {
        $realName = trim((string) ($verification['real_name'] ?? ''));

        return $realName === '' ? null : TextSanitizer::clean($realName);
    }
}
