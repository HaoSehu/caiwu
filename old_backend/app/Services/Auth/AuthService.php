<?php

declare(strict_types=1);

namespace App\Services\Auth;

use App\Exceptions\BusinessException;
use App\Jobs\SendAccountSecurityAlertJob;
use App\Jobs\SendClientLoginEmailAlertJob;
use App\Jobs\SendClientLoginFailureEmailAlertJob;
use App\Jobs\SendTemplateEmailJob;
use App\Models\AdminLoginLog;
use App\Models\AdminUser;
use App\Models\User;
use App\Services\Notification\UserNotificationService;
use App\Services\Referral\ReferralService;
use App\Services\System\AdminLoginLogService;
use App\Services\System\NotificationService;
use App\Services\System\OperationLogService;
use App\Services\User\AdminRoleBridgeService;
use App\Support\AccountIdentifier;
use App\Support\Cache\VolatileStore;
use App\Support\CacheKey;
use App\Support\CacheTtl;
use App\Support\TextSanitizer;
use Illuminate\Support\Facades\DB;
use Illuminate\Support\Facades\Hash;
use Illuminate\Support\Facades\Log;
use Illuminate\Support\Str;

class AuthService
{
    private const ADMIN_LOGIN_AS_CODE_TTL_SECONDS = CacheTtl::ADMIN_LOGIN_AS_CODE_SECONDS;

    /** 代登录换出的用户访问令牌有效期（分钟）：只够管理员完成一次问题复现。 */
    private const ADMIN_LOGIN_AS_TOKEN_TTL_MINUTES = 30;

    /** 管理员双因素登录挑战凭证有效期：只够输完一次 6 位码。 */
    private const ADMIN_MFA_CHALLENGE_TTL_SECONDS = CacheTtl::ADMIN_MFA_CHALLENGE_SECONDS;

    private const ADMIN_LOGIN_MAX_FAILED_ATTEMPTS = 5;

    private const ADMIN_LOGIN_FAILED_WINDOW_SECONDS = CacheTtl::ADMIN_LOGIN_FAILED_WINDOW_SECONDS;

    private const PASSWORD_TIMING_GUARD_HASH = '$2y$10$9i4SuhzLa07GghDFTutcTeB5w1sRFYJhPguXpXxeSElBVdggfyff2';

    private const CLIENT_LOGIN_COLUMNS = [
        'id',
        'email',
        'phone',
        'password',
        'nickname',
        'status',
        'login_email_alert',
        'login_notify',
        'login_location_alert',
        'password_change_alert',
        'phone_change_alert',
        'email_change_alert',
        'marketing_alert',
        'last_login_ip',
    ];

    public function __construct(
        private NotificationService $notificationService,
        private ReferralService $referralService,
        private OperationLogService $operationLogService,
        private AdminRoleBridgeService $adminRoleBridgeService,
        private LoginRiskControlService $loginRiskControlService,
        private LegacyPasswordVerifier $legacyPasswordVerifier,
        private AdminLoginLogService $adminLoginLogService,
        private AdminMfaService $adminMfaService,
        private UserNotificationService $userNotificationService,
    ) {}

    /**
     * 客户登录
     */
    public function clientLogin(string $account, string $password, string $ip, ?string $userAgent = null): array
    {
        $accountType = AccountIdentifier::detectType($account);
        if (! $accountType) {
            throw new BusinessException('请输入正确的邮箱或手机号', 42200, 422);
        }

        $normalizedAccount = AccountIdentifier::normalizeAccount($account);
        $user = $this->findClientByAccount($accountType, $normalizedAccount);
        $needsPasswordRehash = false;
        $passwordValid = $user
            ? $this->verifyPassword($password, $user->password ?? '', $needsPasswordRehash)
            : Hash::check($password, self::PASSWORD_TIMING_GUARD_HASH);

        if (! $user) {
            throw new BusinessException('账号或密码错误', 40100, 422);
        }

        if (! $passwordValid) {
            throw new BusinessException('账号或密码错误', 40100, 422);
        }

        if ($user->status !== 1) {
            throw new BusinessException('账号已被禁用', 40300, 403);
        }

        $loginAt = now();
        $token = $user->createToken('client-token')->plainTextToken;
        $this->finishClientLoginAfterResponse(
            userId: (int) $user->id,
            loginAt: $loginAt->format('Y-m-d H:i:s'),
            ip: $ip,
            email: trim((string) $user->email),
            displayName: (string) $user->display_name,
            userAgent: $userAgent,
            loginNotifyEnabled: (bool) (($user->login_notify ?? null) ?? $user->login_email_alert),
            loginLocationAlertEnabled: (bool) ($user->login_location_alert ?? true),
            previousIp: trim((string) ($user->last_login_ip ?? '')),
            passwordToRehash: $needsPasswordRehash ? $password : null,
        );

        return [
            'token' => $token,
            'user' => [
                'id' => $user->id,
                'email' => (string) ($user->email ?? ''),
                'phone' => (string) ($user->phone ?? ''),
                'nickname' => $user->nickname,
                'display_name' => (string) ($user->display_name ?? ''),
                'login_email_alert' => (int) $user->login_email_alert,
                'login_notify' => (int) (($user->login_notify ?? null) ?? $user->login_email_alert),
                'login_location_alert' => (int) ($user->login_location_alert ?? 1),
                'password_change_alert' => (int) ($user->password_change_alert ?? 1),
                'phone_change_alert' => (int) ($user->phone_change_alert ?? 1),
                'email_change_alert' => (int) ($user->email_change_alert ?? 1),
                'marketing_alert' => (int) ($user->marketing_alert ?? 0),
                'cash_balance' => (string) $user->balance,
                'credit_limit' => (string) $user->credit_limit,
                'referral_frozen_balance' => (string) $user->referral_frozen_amount,
                'referral_available_balance' => (string) $user->referral_available_amount,
                'referral_pending_withdrawal_balance' => (string) $user->referral_withdrawing_amount,
                'referral_withdrawn_balance' => (string) $user->referral_withdrawn_amount,
                'last_login_at' => $loginAt->format('Y-m-d H:i:s'),
                'last_login_ip' => $ip,
            ],
        ];
    }

    /**
     * 客户验证码登录
     */
    public function clientLoginByCode(string $account, string $code, string $ip, ?string $userAgent = null): array
    {
        $accountType = AccountIdentifier::detectType($account);
        if (! $accountType) {
            throw new BusinessException('请输入正确的邮箱或手机号', 42200, 422);
        }

        $normalizedAccount = AccountIdentifier::normalizeAccount($account);
        $user = $this->findClientByAccount($accountType, $normalizedAccount);

        if (! $user) {
            throw new BusinessException('账号或验证码错误', 40100, 422);
        }

        if ($user->status !== 1) {
            throw new BusinessException('账号已被禁用', 40300, 403);
        }

        $loginAt = now();
        $token = $user->createToken('client-token')->plainTextToken;
        $this->finishClientLoginAfterResponse(
            userId: (int) $user->id,
            loginAt: $loginAt->format('Y-m-d H:i:s'),
            ip: $ip,
            email: trim((string) $user->email),
            displayName: (string) $user->display_name,
            userAgent: $userAgent,
            loginNotifyEnabled: (bool) (($user->login_notify ?? null) ?? $user->login_email_alert),
            loginLocationAlertEnabled: (bool) ($user->login_location_alert ?? true),
            previousIp: trim((string) ($user->last_login_ip ?? '')),
        );

        return [
            'token' => $token,
            'user' => [
                'id' => $user->id,
                'email' => (string) ($user->email ?? ''),
                'phone' => (string) ($user->phone ?? ''),
                'nickname' => $user->nickname,
                'display_name' => (string) ($user->display_name ?? ''),
                'login_email_alert' => (int) $user->login_email_alert,
                'login_notify' => (int) (($user->login_notify ?? null) ?? $user->login_email_alert),
                'login_location_alert' => (int) ($user->login_location_alert ?? 1),
                'password_change_alert' => (int) ($user->password_change_alert ?? 1),
                'phone_change_alert' => (int) ($user->phone_change_alert ?? 1),
                'email_change_alert' => (int) ($user->email_change_alert ?? 1),
                'marketing_alert' => (int) ($user->marketing_alert ?? 0),
                'cash_balance' => (string) $user->balance,
                'credit_limit' => (string) $user->credit_limit,
                'referral_frozen_balance' => (string) $user->referral_frozen_amount,
                'referral_available_balance' => (string) $user->referral_available_amount,
                'referral_pending_withdrawal_balance' => (string) $user->referral_withdrawing_amount,
                'referral_withdrawn_balance' => (string) $user->referral_withdrawn_amount,
                'last_login_at' => $loginAt->format('Y-m-d H:i:s'),
                'last_login_ip' => $ip,
            ],
        ];
    }

    /**
     * 客户注册
     */
    public function clientRegister(array $data, string $ip): array
    {
        $accountType = AccountIdentifier::detectType((string) ($data['account'] ?? ''));
        if (! $accountType) {
            throw new BusinessException('请输入正确的邮箱或手机号', 42200, 422);
        }

        $account = AccountIdentifier::normalizeAccount((string) $data['account']);
        $email = AccountIdentifier::normalizeOptionalEmail((string) ($data['email'] ?? ''));
        $phone = AccountIdentifier::normalizeOptionalPhone((string) ($data['phone'] ?? ''));

        if ($accountType === 'email') {
            $email = $account;
        } else {
            $phone = $account;
        }

        $this->ensureUniqueClientEmail($email);
        $this->ensureUniqueClientPhone($phone);

        $storablePhone = $phone !== null && $phone !== '' ? $phone : null;

        $user = DB::transaction(function () use ($data, $ip, $email, $storablePhone) {
            $nickname = TextSanitizer::clean((string) ($data['nickname'] ?? ''));
            $normalizedNickname = $nickname !== '' ? $nickname : '';

            $user = User::create([
                'email' => $email,
                'password' => $data['password'],
                'phone' => $storablePhone,
                'nickname' => $normalizedNickname,
                'login_email_alert' => $email !== null ? 1 : 0,
                'last_login_at' => now(),
                'last_login_ip' => $ip,
            ]);

            $this->referralService->ensureReferralCode($user);
            $this->referralService->bindReferrer($user, $data['referral_code'] ?? null, [
                'ip' => $ip,
            ]);

            return $user->fresh() ?? $user;
        });

        if ($user->referrer_user_id) {
            $this->operationLogService->write(
                userId: $user->id,
                userType: 'client',
                action: 'client.register.referral_bound',
                module: 'referral',
                targetId: $user->id,
                detail: [
                    'referrer_user_id' => $user->referrer_user_id,
                    'referral_code' => $data['referral_code'] ?? '',
                ],
                ipAddress: $ip,
            );
        }

        $this->notifyClientRegistrationSuccess($user);
        $token = $user->createToken('client-token')->plainTextToken;

        return [
            'token' => $token,
            'user' => [
                'id' => $user->id,
                'email' => (string) ($user->email ?? ''),
                'phone' => (string) ($user->phone ?? ''),
                'nickname' => $user->nickname,
                'display_name' => (string) ($user->display_name ?? ''),
                'cash_balance' => '0.00',
                'credit_limit' => '0.00',
                'referral_frozen_balance' => '0.00',
                'referral_available_balance' => '0.00',
                'referral_pending_withdrawal_balance' => '0.00',
                'referral_withdrawn_balance' => '0.00',
                'last_login_at' => now()->format('Y-m-d H:i:s'),
                'last_login_ip' => $ip,
            ],
        ];
    }

    /**
     * 注册成功欢迎邮件（模板 100002）：队列异步发送。
     * 仅邮箱注册场景存在收件地址；手机号注册无邮箱时静默跳过。
     * 发送失败仅告警，不影响注册结果。
     */
    private function notifyClientRegistrationSuccess(User $user): void
    {
        $email = trim((string) ($user->email ?? ''));
        if ($email === '') {
            return;
        }

        try {
            $displayName = trim((string) ($user->display_name ?? '')) !== '' ? (string) $user->display_name : $email;

            SendTemplateEmailJob::dispatch($email, NotificationService::TEMPLATE_REGISTRATION_SUCCESS, [
                'display_name' => $displayName,
                'email' => $email,
                'registered_at' => now()->format('Y-m-d H:i:s'),
            ]);

            // 站内消息：受管理端「注册成功」场景的站内消息开关控制
            $this->userNotificationService->createForScene(
                (int) $user->id,
                'registration_success',
                '注册成功',
                "{$displayName}，您的账号已注册成功，欢迎使用。",
                '/client/dashboard',
                ['display_name' => $displayName],
                []
            );
        } catch (\Throwable $exception) {
            Log::warning('[注册通知] 欢迎邮件派发失败', [
                'user_id' => (int) $user->id,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    public function notifyClientLoginFailureOnce(string $account, string $ip, ?string $userAgent = null): void
    {
        $accountType = AccountIdentifier::detectType($account);
        if (! $accountType) {
            return;
        }

        $normalizedAccount = AccountIdentifier::normalizeAccount($account);
        $user = $this->resolveClientForFailureAlert($accountType, $normalizedAccount);
        if (! $user) {
            return;
        }

        $email = trim((string) $user->email);
        if ($email === '' || ! (bool) $user->login_email_alert) {
            return;
        }

        if (! $this->loginRiskControlService->acquireFailureAlertLock($normalizedAccount)) {
            return;
        }

        $this->dispatchClientLoginFailureAlert(
            userId: (int) $user->id,
            email: $email,
            displayName: (string) $user->display_name,
            account: $normalizedAccount,
            attemptAt: now()->format('Y-m-d H:i:s'),
            ip: $ip,
            userAgent: $userAgent,
        );
    }

    public function findClientByAccount(string $accountType, string $account): ?User
    {
        if ($accountType === 'email') {
            return User::query()
                ->withReadAggregates()
                ->select(self::CLIENT_LOGIN_COLUMNS)
                ->where('email', AccountIdentifier::normalizeEmail($account))
                ->first();
        }

        $phone = AccountIdentifier::normalizePhone($account);
        $matches = User::query()
            ->withReadAggregates()
            ->select(self::CLIENT_LOGIN_COLUMNS)
            ->where('phone', $phone)
            ->limit(2)
            ->get();

        if ($matches->count() > 1) {
            throw new BusinessException('该手机号关联了多个账号，请联系客服处理', 42200, 422);
        }

        return $matches->first();
    }

    public function ensureUniqueClientEmail(?string $email, ?int $ignoreUserId = null): void
    {
        if ($email === null || $email === '') {
            return;
        }

        $query = User::query()->where('email', $email);
        if ($ignoreUserId !== null) {
            $query->where('id', '<>', $ignoreUserId);
        }

        if ($query->exists()) {
            throw new BusinessException('邮箱已被注册', 40900, 409);
        }
    }

    public function ensureUniqueClientPhone(?string $phone, ?int $ignoreUserId = null): void
    {
        if ($phone === null || $phone === '') {
            return;
        }

        $query = User::query()->where('phone', $phone);
        if ($ignoreUserId !== null) {
            $query->where('id', '<>', $ignoreUserId);
        }

        if ($query->exists()) {
            throw new BusinessException('手机号已被注册', 40900, 409);
        }
    }

    public function resetClientPassword(User $user, string $password): void
    {
        $user->update([
            'password' => $password,
        ]);
        $user->tokens()->delete();
    }

    public function updateClientProfile(User $user, array $data, array $context = []): User
    {
        $nickname = TextSanitizer::clean((string) ($data['nickname'] ?? ''));
        $normalizedNickname = $nickname !== '' ? $nickname : null;

        return DB::transaction(function () use ($user, $normalizedNickname, $context) {
            $lockedUser = User::query()->lockForUpdate()->findOrFail((int) $user->id);
            $lockedUser->update([
                'nickname' => $normalizedNickname,
            ]);

            $this->operationLogService->write(
                userId: (int) $lockedUser->id,
                userType: 'client',
                action: 'profile.nickname.update',
                module: 'auth',
                targetId: (int) $lockedUser->id,
                detail: $this->buildClientAuthLogDetail([
                    'nickname' => $normalizedNickname ?? '',
                ], $context),
                ipAddress: $this->resolveContextIpAddress($context),
            );

            return $this->refreshClientUser($lockedUser);
        });
    }

    public function updateClientAlipayAccount(User $user, array $data, array $context = []): User
    {
        $realName = TextSanitizer::clean((string) ($data['real_name'] ?? ''));
        $account = AccountIdentifier::normalizePhone((string) ($data['account'] ?? ''));

        return DB::transaction(function () use ($user, $realName, $account, $context) {
            $lockedUser = User::query()->lockForUpdate()->findOrFail((int) $user->id);
            $lockedUser->update([
                'alipay_real_name' => $realName,
                'alipay_account' => $account,
            ]);

            $this->operationLogService->write(
                userId: (int) $lockedUser->id,
                userType: 'client',
                action: 'profile.alipay.bind',
                module: 'auth',
                targetId: (int) $lockedUser->id,
                detail: $this->buildClientAuthLogDetail([
                    'real_name' => $realName,
                    'account' => $account,
                ], $context),
                ipAddress: $this->resolveContextIpAddress($context),
            );

            return $this->refreshClientUser($lockedUser);
        });
    }

    public function updateClientNotificationPreferences(User $user, array $data, array $context = []): User
    {
        $normalized = $this->normalizeNotificationPreferences($data);

        return DB::transaction(function () use ($user, $normalized, $context) {
            $lockedUser = User::query()->lockForUpdate()->findOrFail((int) $user->id);
            $lockedUser->update($normalized);

            $this->operationLogService->write(
                userId: (int) $lockedUser->id,
                userType: 'client',
                action: 'profile.notification.update',
                module: 'auth',
                targetId: (int) $lockedUser->id,
                detail: $this->buildClientAuthLogDetail($normalized, $context),
                ipAddress: $this->resolveContextIpAddress($context),
            );

            return $this->refreshClientUser($lockedUser);
        });
    }

    public function updateClientPhone(User $user, string $phone, array $context = []): User
    {
        $normalizedPhone = AccountIdentifier::normalizePhone($phone);
        $alert = null;

        $freshUser = DB::transaction(function () use ($user, $normalizedPhone, $context, &$alert) {
            $lockedUser = User::query()->lockForUpdate()->findOrFail((int) $user->id);
            $this->ensureUniqueClientPhone($normalizedPhone, (int) $lockedUser->id);
            $oldPhone = trim((string) ($lockedUser->phone ?? ''));
            $notificationEmail = trim((string) ($lockedUser->email ?? ''));
            $displayName = (string) $lockedUser->display_name;
            $alertEnabled = (bool) ($lockedUser->phone_change_alert ?? true);

            $lockedUser->update([
                'phone' => $normalizedPhone,
            ]);

            $this->operationLogService->write(
                userId: (int) $lockedUser->id,
                userType: 'client',
                action: 'security.phone.update',
                module: 'auth',
                targetId: (int) $lockedUser->id,
                detail: $this->buildClientAuthLogDetail([
                    'phone' => $normalizedPhone,
                ], $context),
                ipAddress: $this->resolveContextIpAddress($context),
            );

            $freshUser = $this->refreshClientUser($lockedUser);

            if ($alertEnabled) {
                $alert = [
                    'oldPhone' => $oldPhone,
                    'newPhone' => $normalizedPhone,
                    'email' => $notificationEmail,
                    'displayName' => $displayName,
                    'changedAt' => now()->format('Y-m-d H:i:s'),
                    'ip' => (string) ($context['ip_address'] ?? ''),
                    'userAgent' => $context['user_agent'] ?? null,
                ];
            }

            return $freshUser;
        });

        // 邮件/短信必须在事务提交后发送：事务内发 HTTP 会长时间持有用户行锁，
        // 回滚时还会给用户发出一个并未生效的绑定提醒。
        if (is_array($alert)) {
            if ((string) $alert['oldPhone'] === '') {
                $this->dispatchAccountBoundAlert($freshUser, (string) $alert['email'], 'phone');
            } elseif ((string) $alert['email'] !== '') {
                $this->dispatchPhoneChangedAlert(
                    email: (string) $alert['email'],
                    displayName: (string) $alert['displayName'],
                    oldPhone: (string) $alert['oldPhone'],
                    newPhone: (string) $alert['newPhone'],
                    changedAt: (string) $alert['changedAt'],
                    ip: (string) $alert['ip'],
                    userAgent: $alert['userAgent'] ?? null,
                );
            }
        }

        return $freshUser;
    }

    public function updateClientEmail(User $user, string $email, array $context = []): User
    {
        $normalizedEmail = AccountIdentifier::normalizeEmail($email);
        $alert = null;

        $freshUser = DB::transaction(function () use ($user, $normalizedEmail, $context, &$alert) {
            $lockedUser = User::query()->lockForUpdate()->findOrFail((int) $user->id);
            $this->ensureUniqueClientEmail($normalizedEmail, (int) $lockedUser->id);
            $oldEmail = trim((string) ($lockedUser->email ?? ''));
            $displayName = (string) $lockedUser->display_name;
            $emailChangeAlertEnabled = (bool) ($lockedUser->email_change_alert ?? true);
            $loginNotifyEnabled = (bool) (($lockedUser->login_notify ?? null) ?? $lockedUser->login_email_alert);

            $lockedUser->update([
                'email' => $normalizedEmail,
                'login_email_alert' => $loginNotifyEnabled && $normalizedEmail !== '' ? 1 : 0,
            ]);

            $this->operationLogService->write(
                userId: (int) $lockedUser->id,
                userType: 'client',
                action: 'security.email.update',
                module: 'auth',
                targetId: (int) $lockedUser->id,
                detail: $this->buildClientAuthLogDetail([
                    'email' => $normalizedEmail,
                ], $context),
                ipAddress: $this->resolveContextIpAddress($context),
            );

            $freshUser = $this->refreshClientUser($lockedUser);

            if ($emailChangeAlertEnabled) {
                $alert = [
                    'oldEmail' => $oldEmail,
                    'newEmail' => $normalizedEmail,
                    'displayName' => $displayName,
                    'changedAt' => now()->format('Y-m-d H:i:s'),
                    'ip' => (string) ($context['ip_address'] ?? ''),
                    'userAgent' => $context['user_agent'] ?? null,
                ];
            }

            return $freshUser;
        });

        // 同手机号绑定：邮件/短信放到事务提交后，避免锁内发 HTTP 与回滚误发。
        if (is_array($alert)) {
            if ((string) $alert['oldEmail'] === '') {
                $this->dispatchAccountBoundAlert($freshUser, (string) $alert['newEmail'], 'email');
            } else {
                $this->dispatchEmailChangedAlert(
                    oldEmail: (string) $alert['oldEmail'],
                    newEmail: (string) $alert['newEmail'],
                    displayName: (string) $alert['displayName'],
                    changedAt: (string) $alert['changedAt'],
                    ip: (string) $alert['ip'],
                    userAgent: $alert['userAgent'] ?? null,
                );
            }
        }

        return $freshUser;
    }

    public function updateClientPassword(User $user, string $oldPassword, string $newPassword, array $context = []): void
    {
        DB::transaction(function () use ($user, $oldPassword, $newPassword, $context): void {
            $lockedUser = User::query()->lockForUpdate()->findOrFail((int) $user->id);
            $notificationEmail = trim((string) ($lockedUser->email ?? ''));
            $displayName = (string) $lockedUser->display_name;
            $alertEnabled = (bool) ($lockedUser->password_change_alert ?? true);

            // 原密码校验统一走 verifyPassword（含 LegacyPasswordVerifier 兼容旧哈希）：
            // ZJMF 迁移用户（###md5）登录可用，改密也必须能用原密码通过（D5A-01）。
            if (! $this->verifyPassword($oldPassword, (string) $lockedUser->password)) {
                throw new BusinessException('原密码错误', 42200, 422);
            }

            $lockedUser->update([
                'password' => $newPassword,
            ]);

            $lockedUser->tokens()->delete();

            $this->operationLogService->write(
                userId: (int) $lockedUser->id,
                userType: 'client',
                action: 'security.password.update',
                module: 'auth',
                targetId: (int) $lockedUser->id,
                detail: $this->buildClientAuthLogDetail([
                    'logout_all_tokens' => true,
                ], $context),
                ipAddress: $this->resolveContextIpAddress($context),
            );

            if ($alertEnabled && $notificationEmail !== '') {
                $this->dispatchPasswordChangedAlert(
                    email: $notificationEmail,
                    displayName: $displayName,
                    changedAt: now()->format('Y-m-d H:i:s'),
                    ip: (string) ($context['ip_address'] ?? ''),
                    userAgent: $context['user_agent'] ?? null,
                );
            }
        });
    }

    /**
     * 管理员登录
     *
     * @param  string|null  $userAgent  客户端 UA，用于登录提示邮件的设备摘要；代登录（loginAs）不走本方法、不触发提醒
     */
    public function adminLogin(string $username, string $password, string $ip, ?string $userAgent = null): array
    {
        if (! AdminUser::query()->exists()) {
            throw new BusinessException('后台管理员未初始化，请先执行数据初始化', 42200, 422);
        }

        $normalizedUsername = mb_strtolower(trim($username));
        $this->ensureAdminLoginNotLocked($normalizedUsername);

        $admin = AdminUser::query()
            ->with('role')
            ->where('username', $username)
            ->first();

        // 防止时序攻击：即使用户不存在也执行 Hash::check
        $passwordValid = $admin !== null
            ? Hash::check($password, (string) $admin->password)
            : Hash::check($password, self::PASSWORD_TIMING_GUARD_HASH);

        if ($admin === null || ! $passwordValid) {
            $this->recordAdminLoginFailure($normalizedUsername);
            // 登录审计：失败尝试落独立表（含未知账号），不再只留 Redis 计数。
            $this->adminLoginLogService->recordFailure(
                $admin,
                trim($username),
                $ip,
                $userAgent,
                AdminLoginLog::REASON_INVALID_CREDENTIALS,
            );

            throw new BusinessException('用户名或密码错误', 40100, 401);
        }

        if ($admin->status !== 1) {
            $this->adminLoginLogService->recordFailure(
                $admin,
                trim($username),
                $ip,
                $userAgent,
                AdminLoginLog::REASON_ACCOUNT_DISABLED,
            );

            throw new BusinessException('账号已被禁用', 40300, 403);
        }

        $this->clearAdminLoginFailures($normalizedUsername);

        // 已启用双因素时，密码正确只是第一步：此处不写登录成功痕迹、不签令牌，
        // 只发一张 5 分钟一次性挑战凭证。否则「密码正确」就等于「拿到会话」，
        // 双因素会退化成登录成功后的一道空提示。
        if ($this->adminMfaService->isEnabled($admin)) {
            return [
                'mfa_required' => true,
                'challenge_token' => $this->issueAdminMfaChallenge($admin, $ip, $userAgent),
                'admin' => [
                    'id' => $admin->id,
                    'username' => $admin->username,
                    'nickname' => $admin->nickname,
                    'email' => (string) ($admin->email ?? ''),
                    // 前端据此在验证码步骤后仍能显示「已启用双因素」，
                    // 不必等登录成功再查一次 /auth/info。
                    'mfa_enabled' => true,
                ],
            ];
        }

        return $this->completeAdminLogin($admin, $ip, $userAgent);
    }

    /**
     * 管理员双因素登录第二步：用挑战凭证 + 动态码换取正式令牌。
     */
    public function verifyAdminMfaLogin(string $challengeToken, string $code, string $ip, ?string $userAgent = null): array
    {
        $challengeToken = trim($challengeToken);
        if ($challengeToken === '') {
            throw new BusinessException('登录已失效，请重新登录', 42200, 422);
        }

        $cacheKey = CacheKey::adminMfaChallenge($challengeToken);
        /** @var array<string, mixed>|null $challenge */
        $challenge = VolatileStore::store()->pull($cacheKey);

        if (! is_array($challenge)) {
            throw new BusinessException('验证码已过期，请重新登录', 41000, 410);
        }

        $adminId = (int) ($challenge['admin_id'] ?? 0);
        $admin = $adminId > 0 ? AdminUser::query()->with('role')->find($adminId) : null;

        if ($admin === null) {
            $this->adminLoginLogService->recordFailure(null, '', $ip, $userAgent, AdminLoginLog::REASON_MFA_INVALID);

            throw new BusinessException('验证码已过期，请重新登录', 41000, 410);
        }

        if ($admin->status !== 1) {
            $this->adminLoginLogService->recordFailure(
                $admin,
                (string) $admin->username,
                $ip,
                $userAgent,
                AdminLoginLog::REASON_ACCOUNT_DISABLED,
            );

            throw new BusinessException('账号已被禁用', 40300, 403);
        }

        // 环境校验：挑战只在签发它的浏览器里有效。IP 不校验，理由与代登录一致
        // （Admin 端与 Client 端可能经过不同代理链，IP 经常不一致），UA 摘要
        // 是这里唯一可用且稳定的环境指纹。挑战已在上面 pull 消费，校验失败也
        // 不会留下可复用凭证，必须重新走密码登录。
        $issuedUserAgentHash = trim((string) ($challenge['issued_user_agent_hash'] ?? ''));
        $currentUserAgentHash = $this->hashLoginAsUserAgent((string) ($userAgent ?? ''));
        if (
            $issuedUserAgentHash !== ''
            && ($currentUserAgentHash === '' || ! hash_equals($issuedUserAgentHash, $currentUserAgentHash))
        ) {
            $this->adminLoginLogService->recordFailure(
                $admin,
                (string) $admin->username,
                $ip,
                $userAgent,
                AdminLoginLog::REASON_MFA_INVALID,
            );

            throw new BusinessException('登录环境校验失败，请重新登录', 40300, 403);
        }

        if (! $this->adminMfaService->verify($admin, $code)) {
            // 挑战凭证已被 pull 消费，输错一次必须重新走密码登录：
            // 这是刻意的——不留下可被反复爆破的中间态。
            $this->adminLoginLogService->recordFailure(
                $admin,
                (string) $admin->username,
                $ip,
                $userAgent,
                AdminLoginLog::REASON_MFA_INVALID,
            );

            throw new BusinessException('验证码不正确，请重新登录', 40100, 401);
        }

        return $this->completeAdminLogin($admin, $ip, $userAgent);
    }

    /**
     * 登录成功后的收尾：写登录痕迹、同步角色、记审计、发提醒、签令牌。
     *
     * adminLogin（未启用双因素）与 verifyAdminMfaLogin（双因素通过）共用，
     * 保证两条路径的成功口径完全一致，不会一条记日志一条不记。
     */
    private function completeAdminLogin(AdminUser $admin, string $ip, ?string $userAgent): array
    {
        $admin->update([
            'last_login_at' => now(),
            'last_login_ip' => $ip,
        ]);
        $this->adminRoleBridgeService->syncPrimaryRole($admin);
        $admin->unsetRelation('roles');

        // 登录成功写入独立登录日志；activity_logs 不再重复记录 admin.login，
        // 避免成功登录同时产生登录日志与访问审计两条重复记录。
        $this->adminLoginLogService->recordSuccess($admin, $ip, $userAgent);

        $this->notifyAdminLoginSuccess($admin, $ip, $userAgent);

        $token = $admin->createToken('admin-token')->plainTextToken;

        return [
            'token' => $token,
            'admin' => [
                'id' => $admin->id,
                'username' => $admin->username,
                'nickname' => $admin->nickname,
                'email' => (string) ($admin->email ?? ''),
                'role' => $admin->resolvedRoleLabel(),
                'permissions' => $admin->resolvedPermissions(),
            ],
        ];
    }

    /**
     * 签发双因素挑战凭证：随机 64 字符，缓存里只按 sha256 摘要存索引，
     * 明文只在这一次响应里出现，服务端不保留可直接使用的副本。
     *
     * 挑战是「密码已验证、只差动态码」的中间态，必须继续绑定原浏览器：
     * 凭证一旦泄露到别的设备，攻击者只差一个动态码就能拿到正式令牌。
     * 与代登录凭证共用 hashLoginAsUserAgent() 的归一化口径，避免两边
     * 一个存原始串、一个存归一化串导致校验必然失败。
     */
    private function issueAdminMfaChallenge(AdminUser $admin, string $ip, ?string $userAgent): string
    {
        $challengeToken = Str::random(64);

        VolatileStore::store()->put(
            CacheKey::adminMfaChallenge($challengeToken),
            [
                'admin_id' => (int) $admin->id,
                'issued_ip' => $ip,
                'issued_user_agent_hash' => $this->hashLoginAsUserAgent((string) $userAgent),
                'issued_at' => now()->toIso8601String(),
            ],
            now()->addSeconds(self::ADMIN_MFA_CHALLENGE_TTL_SECONDS),
        );

        return $challengeToken;
    }

    /**
     * 管理员登录提示（模板 100028）：队列异步发送，管理员未配置邮箱时静默跳过。
     */
    private function notifyAdminLoginSuccess(AdminUser $admin, string $ip, ?string $userAgent): void
    {
        try {
            $this->notificationService->sendAdminLoginEmailAlertToAddress(
                (string) ($admin->email ?? ''),
                (string) ($admin->nickname ?? ''),
                (string) $admin->username,
                $ip,
                $userAgent,
            );
        } catch (\Throwable $exception) {
            Log::warning('[管理员登录提醒] 派发失败', [
                'admin_id' => (int) $admin->id,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    public function issueAdminLoginAsCode(User $user, array $context = []): array
    {
        $this->ensureClientAvailable($user);

        $code = Str::random(64);
        $targetUrl = $this->resolveAdminLoginAsTargetUrl();
        $cacheKey = CacheKey::adminLoginAs($code);
        $adminId = (int) ($context['admin_id'] ?? 0);
        $ipAddress = trim((string) ($context['ip_address'] ?? ''));
        $userAgentHash = $this->hashLoginAsUserAgent((string) ($context['user_agent'] ?? ''));

        VolatileStore::store()->put($cacheKey, [
            'user_id' => (int) $user->id,
            'admin_id' => $adminId > 0 ? $adminId : null,
            'issued_ip' => $ipAddress !== '' ? $ipAddress : null,
            'issued_user_agent_hash' => $userAgentHash !== '' ? $userAgentHash : null,
            'issued_at' => now()->format('Y-m-d H:i:s'),
        ], now()->addSeconds(self::ADMIN_LOGIN_AS_CODE_TTL_SECONDS));

        $this->operationLogService->write(
            userId: $adminId > 0 ? $adminId : null,
            userType: 'admin',
            action: 'admin.user.login_as.issue',
            module: 'auth',
            targetId: (int) $user->id,
            detail: [
                'client_user_id' => (int) $user->id,
                'expires_in_seconds' => self::ADMIN_LOGIN_AS_CODE_TTL_SECONDS,
            ],
            ipAddress: $ipAddress !== '' ? $ipAddress : null,
        );

        return [
            'login_code' => $code,
            'expires_in' => self::ADMIN_LOGIN_AS_CODE_TTL_SECONDS,
            'user' => [
                'id' => (int) $user->id,
                'email' => (string) $user->email,
                'nickname' => (string) $user->nickname,
            ],
            'target_url' => $targetUrl,
        ];
    }

    private function resolveAdminLoginAsTargetUrl(): string
    {
        $consoleUrl = $this->normalizeConfiguredUrl((string) config('app.client_console_url', ''));
        if ($consoleUrl === '') {
            throw new BusinessException('CLIENT_CONSOLE_URL 未配置，无法生成客户端代登录链接', 50000, 500);
        }

        $configuredAdminUrl = trim((string) config('app.admin_url', ''));
        $adminUrl = $this->normalizeConfiguredUrl($configuredAdminUrl);
        if ($configuredAdminUrl !== '' && $adminUrl === '') {
            throw new BusinessException('ADMIN_URL 配置无效，无法生成客户端代登录链接', 50000, 500);
        }

        if ($adminUrl !== '' && $this->sameUrlOrigin($consoleUrl, $adminUrl)) {
            throw new BusinessException('CLIENT_CONSOLE_URL 不能与 ADMIN_URL 相同，无法生成客户端代登录链接', 50000, 500);
        }

        return $consoleUrl.'/client/login-as';
    }

    private function normalizeConfiguredUrl(string $url): string
    {
        $normalized = trim($url);
        if ($normalized === '') {
            return '';
        }

        $parts = parse_url($normalized);
        if (! is_array($parts)) {
            return '';
        }

        $scheme = strtolower((string) ($parts['scheme'] ?? ''));
        $path = (string) ($parts['path'] ?? '');
        if (! in_array($scheme, ['http', 'https'], true)
            || trim((string) ($parts['host'] ?? '')) === ''
            || isset($parts['user'])
            || isset($parts['pass'])
            || isset($parts['query'])
            || isset($parts['fragment'])
            || ($path !== '' && $path !== '/')) {
            return '';
        }

        return rtrim($normalized, '/');
    }

    private function sameUrlOrigin(string $left, string $right): bool
    {
        $leftOrigin = $this->urlOrigin($left);
        $rightOrigin = $this->urlOrigin($right);

        return $leftOrigin !== '' && $leftOrigin === $rightOrigin;
    }

    private function urlOrigin(string $url): string
    {
        $parts = parse_url($url);
        if (! is_array($parts)) {
            return '';
        }

        $scheme = strtolower((string) ($parts['scheme'] ?? ''));
        $host = strtolower((string) ($parts['host'] ?? ''));
        if ($scheme === '' || $host === '') {
            return '';
        }

        $port = (int) ($parts['port'] ?? 0);
        if (($scheme === 'http' && $port === 80) || ($scheme === 'https' && $port === 443)) {
            $port = 0;
        }

        return $scheme.'://'.$host.($port > 0 ? ':'.$port : '');
    }

    public function exchangeAdminLoginAsCode(string $code, string $ip, ?string $userAgent = null): array
    {
        $code = trim($code);
        if ($code === '') {
            throw new BusinessException('代登录凭证不能为空', 42200, 422);
        }

        $payload = VolatileStore::store()->pull(CacheKey::adminLoginAs($code));
        if (! is_array($payload)) {
            throw new BusinessException('代登录凭证已失效，请重新发起', 41000, 410);
        }

        // IP 校验已移除：生产环境 Admin 端与 Client 端可能经过不同代理链，
        // IP 经常不一致；凭证本身已有 64 字符随机 + 单次消费 + 120s TTL 保护。

        $issuedUserAgentHash = trim((string) ($payload['issued_user_agent_hash'] ?? ''));
        $currentUserAgentHash = $this->hashLoginAsUserAgent((string) ($userAgent ?? ''));
        if (
            $issuedUserAgentHash !== ''
            && ($currentUserAgentHash === '' || ! hash_equals($issuedUserAgentHash, $currentUserAgentHash))
        ) {
            throw new BusinessException('代登录环境校验失败，请在原浏览器窗口重新发起', 40300, 403);
        }

        $user = User::query()->find((int) ($payload['user_id'] ?? 0));
        if (! $user) {
            throw new BusinessException('目标用户不存在', 40400, 404);
        }

        $this->ensureClientAvailable($user);

        $user->tokens()->where('name', 'admin-login-as')->delete();
        $token = $user->createToken(
            'admin-login-as',
            ['client:read', 'client:service-actions'],
            now()->addMinutes(self::ADMIN_LOGIN_AS_TOKEN_TTL_MINUTES)
        );

        $this->operationLogService->write(
            userId: (int) $user->id,
            userType: 'client',
            action: 'client.login_as.exchange',
            module: 'auth',
            targetId: (int) $user->id,
            detail: [
                'admin_id' => isset($payload['admin_id']) ? (int) $payload['admin_id'] : null,
            ],
            ipAddress: $ip !== '' ? $ip : null,
        );

        return [
            'token' => $token->plainTextToken,
            'user' => [
                'id' => (int) $user->id,
                'email' => (string) $user->email,
                'nickname' => (string) $user->nickname,
            ],
        ];
    }

    private function verifyPassword(string $plaintext, string $stored, bool &$needsPasswordRehash = false): bool
    {
        $legacyMatched = $this->legacyPasswordVerifier->verify($plaintext, $stored, $needsPasswordRehash);
        if ($legacyMatched !== null) {
            return $legacyMatched;
        }

        return Hash::check($plaintext, $stored);
    }

    /**
     * 客户端敏感操作的登录密码二次确认入口（D5A-01）：
     * 供改密、提现账户改绑等路径复用，保证旧哈希（ZJMF ###md5）用户
     * 与登录路径一样经 LegacyPasswordVerifier 校验，而不是直接 Hash::check。
     */
    public function verifyClientPassword(string $plaintext, string $stored): bool
    {
        return $this->verifyPassword($plaintext, $stored);
    }

    private function finishClientLoginAfterResponse(
        int $userId,
        string $loginAt,
        string $ip,
        string $email,
        string $displayName,
        ?string $userAgent,
        bool $loginNotifyEnabled,
        bool $loginLocationAlertEnabled,
        string $previousIp,
        ?string $passwordToRehash = null
    ): void {
        app()->terminating(function () use (
            $userId,
            $loginAt,
            $ip,
            $email,
            $displayName,
            $userAgent,
            $loginNotifyEnabled,
            $loginLocationAlertEnabled,
            $previousIp,
            $passwordToRehash
        ): void {
            $this->persistClientLoginState($userId, $loginAt, $ip, $passwordToRehash);

            if ($email !== '' && $loginNotifyEnabled) {
                $this->dispatchClientLoginEmailAlert($userId, $email, $displayName, $loginAt, $ip, $userAgent, $previousIp);
            }

            if (
                $email !== ''
                && $loginLocationAlertEnabled
                && $previousIp !== ''
                && $previousIp !== $ip
            ) {
                $this->dispatchClientLoginLocationAlert($userId, $email, $displayName, $loginAt, $ip, $previousIp, $userAgent);
            }
        });
    }

    private function persistClientLoginState(int $userId, string $loginAt, string $ip, ?string $passwordToRehash = null): void
    {
        try {
            $payload = [
                'last_login_at' => $loginAt,
                'last_login_ip' => $ip,
            ];

            if ($passwordToRehash !== null && $passwordToRehash !== '') {
                $payload['password'] = Hash::make($passwordToRehash);
            }

            User::query()
                ->whereKey($userId)
                ->update($payload);
        } catch (\Throwable $exception) {
            Log::warning('登录后更新用户登录状态失败', [
                'user_id' => $userId,
                'ip' => $ip,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    /**
     * 异步投递登录邮件提醒任务，避免 SMTP 同步阻塞登录响应
     */
    private function dispatchClientLoginEmailAlert(
        int $userId,
        string $email,
        string $displayName,
        string $loginAt,
        string $ip,
        ?string $userAgent,
        // null 仅兼容部署前已入队的旧任务 payload，新任务始终携带登录前快照
        ?string $previousIp = null
    ): void {
        // sync 队列驱动下降级为同步发送（开发环境兜底）
        if ((string) config('queue.default', 'sync') === 'sync') {
            try {
                $this->notificationService->sendLoginEmailAlertToAddress(
                    $email, $displayName, $loginAt, $ip, $userAgent, $previousIp
                );
            } catch (\Throwable $exception) {
                Log::warning('同步发送用户登录邮件提醒失败', [
                    'user_id' => $userId,
                    'email' => $email,
                    'ip' => $ip,
                    'message' => $exception->getMessage(),
                ]);
            }

            return;
        }

        try {
            SendClientLoginEmailAlertJob::dispatch(
                userId: $userId,
                email: $email,
                displayName: $displayName,
                loginAt: $loginAt,
                ip: $ip,
                userAgent: $userAgent,
                previousIp: $previousIp,
            );
        } catch (\Throwable $exception) {
            Log::warning('投递用户登录邮件提醒任务失败', [
                'user_id' => $userId,
                'email' => $email,
                'ip' => $ip,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function dispatchClientLoginFailureAlert(
        int $userId,
        string $email,
        string $displayName,
        string $account,
        string $attemptAt,
        string $ip,
        ?string $userAgent
    ): void {
        if ((string) config('queue.default', 'sync') === 'sync') {
            try {
                $this->notificationService->sendLoginFailureEmailAlertToAddress(
                    $email,
                    $displayName,
                    $account,
                    $attemptAt,
                    $ip,
                    $userAgent
                );
            } catch (\Throwable $exception) {
                Log::warning('同步发送用户登录失败提醒邮件失败', [
                    'user_id' => $userId,
                    'email' => $email,
                    'account' => $account,
                    'ip' => $ip,
                    'message' => $exception->getMessage(),
                ]);
            }

            return;
        }

        try {
            SendClientLoginFailureEmailAlertJob::dispatch(
                userId: $userId,
                email: $email,
                displayName: $displayName,
                account: $account,
                attemptAt: $attemptAt,
                ip: $ip,
                userAgent: $userAgent,
            );
        } catch (\Throwable $exception) {
            Log::warning('投递用户登录失败提醒邮件任务失败', [
                'user_id' => $userId,
                'email' => $email,
                'account' => $account,
                'ip' => $ip,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function dispatchClientLoginLocationAlert(
        int $userId,
        string $email,
        string $displayName,
        string $loginAt,
        string $ip,
        string $previousIp,
        ?string $userAgent
    ): void {
        try {
            $this->notificationService->sendLoginLocationEmailAlertToAddress(
                $email,
                $displayName,
                $loginAt,
                $ip,
                $previousIp,
                $userAgent
            );
        } catch (\Throwable $exception) {
            Log::warning('发送用户异地登录提醒失败', [
                'user_id' => $userId,
                'email' => $email,
                'ip' => $ip,
                'previous_ip' => $previousIp,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function dispatchPasswordChangedAlert(
        string $email,
        string $displayName,
        string $changedAt,
        string $ip,
        ?string $userAgent
    ): void {
        try {
            SendAccountSecurityAlertJob::dispatch(SendAccountSecurityAlertJob::ALERT_PASSWORD_CHANGED, [
                'email' => $email,
                'display_name' => $displayName,
                'changed_at' => $changedAt,
                'ip' => $ip,
                'user_agent' => $userAgent,
            ]);
        } catch (\Throwable $exception) {
            Log::warning('发送密码变更提醒失败', [
                'email' => $email,
                'ip' => $ip,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function dispatchAccountBoundAlert(User $user, string $email, string $type): void
    {
        try {
            $displayName = (string) ($user->display_name ?? '');
            $email = trim($email);

            // 复用邮件任务（已支持无邮箱时直接带 mobile 发短信），
            // 绑定接口不等待邮件/短信服务商。
            SendTemplateEmailJob::dispatch(
                $email,
                NotificationService::TEMPLATE_ACCOUNT_BOUND,
                ['display_name' => $displayName],
                (string) ($user->phone ?? ''),
                (int) $user->id,
            );

            app(UserNotificationService::class)->createForScene(
                (int) $user->id,
                'account_bound',
                '账号绑定成功',
                $type === 'phone' ? '您的账号已成功绑定新的手机号。' : '您的账号已成功绑定新的邮箱。',
                '/client/profile',
                ['display_name' => $displayName],
                []
            );
        } catch (\Throwable $exception) {
            Log::warning('发送账号绑定提醒失败', [
                'user_id' => (int) $user->id,
                'type' => $type,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function dispatchPhoneChangedAlert(
        string $email,
        string $displayName,
        string $oldPhone,
        string $newPhone,
        string $changedAt,
        string $ip,
        ?string $userAgent
    ): void {
        try {
            SendAccountSecurityAlertJob::dispatch(SendAccountSecurityAlertJob::ALERT_PHONE_CHANGED, [
                'email' => $email,
                'display_name' => $displayName,
                'old_phone' => $oldPhone,
                'new_phone' => $newPhone,
                'changed_at' => $changedAt,
                'ip' => $ip,
                'user_agent' => $userAgent,
            ]);
        } catch (\Throwable $exception) {
            Log::warning('发送手机号变更提醒失败', [
                'email' => $email,
                'ip' => $ip,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    private function dispatchEmailChangedAlert(
        string $oldEmail,
        string $newEmail,
        string $displayName,
        string $changedAt,
        string $ip,
        ?string $userAgent
    ): void {
        try {
            SendAccountSecurityAlertJob::dispatch(SendAccountSecurityAlertJob::ALERT_EMAIL_CHANGED, [
                'old_email' => $oldEmail,
                'new_email' => $newEmail,
                'display_name' => $displayName,
                'changed_at' => $changedAt,
                'ip' => $ip,
                'user_agent' => $userAgent,
            ]);
        } catch (\Throwable $exception) {
            Log::warning('发送邮箱变更提醒失败', [
                'old_email' => $oldEmail,
                'new_email' => $newEmail,
                'ip' => $ip,
                'message' => $exception->getMessage(),
            ]);
        }
    }

    /**
     * @return array<string, bool|int>
     */
    private function normalizeNotificationPreferences(array $data): array
    {
        $loginNotify = (bool) ($data['login_notify'] ?? $data['login_email_alert'] ?? false);

        return [
            'login_email_alert' => $loginNotify,
            'login_notify' => $loginNotify,
            'login_location_alert' => (bool) ($data['login_location_alert'] ?? true),
            'password_change_alert' => (bool) ($data['password_change_alert'] ?? true),
            'phone_change_alert' => (bool) ($data['phone_change_alert'] ?? true),
            'email_change_alert' => (bool) ($data['email_change_alert'] ?? true),
            'marketing_alert' => (bool) ($data['marketing_alert'] ?? false),
        ];
    }

    private function resolveClientForFailureAlert(string $accountType, string $account): ?User
    {
        try {
            return $this->findClientByAccount($accountType, $account);
        } catch (BusinessException $exception) {
            if ($exception->getErrorCode() !== 42200) {
                throw $exception;
            }

            Log::warning('登录失败提醒用户解析失败', [
                'account_type' => $accountType,
                'account' => $account,
                'message' => $exception->getMessage(),
            ]);

            return null;
        }
    }

    private function ensureClientAvailable(User $user): void
    {
        if ((int) $user->status !== 1) {
            throw new BusinessException('该客户账号已被禁用，无法代登录', 40300, 403);
        }

        if (method_exists($user, 'trashed') && $user->trashed()) {
            throw new BusinessException('该客户账号不可用，无法代登录', 40300, 403);
        }
    }

    private function refreshClientUser(User $user): User
    {
        return $user->fresh() ?? $user;
    }

    private function buildClientAuthLogDetail(array $detail, array $context = []): array
    {
        $traceId = trim((string) ($context['trace_id'] ?? ''));
        if ($traceId !== '') {
            $detail['trace_id'] = $traceId;
        }

        $userAgent = trim((string) ($context['user_agent'] ?? ''));
        if ($userAgent !== '') {
            $detail['user_agent'] = $userAgent;
        }

        return $detail;
    }

    private function resolveContextIpAddress(array $context = []): ?string
    {
        $ipAddress = trim((string) ($context['ip_address'] ?? ''));

        return $ipAddress !== '' ? $ipAddress : null;
    }

    private function ensureAdminLoginNotLocked(string $normalizedUsername): void
    {
        $attempts = (int) VolatileStore::store()->get(CacheKey::adminLoginFailure($normalizedUsername), 0);

        if ($attempts >= self::ADMIN_LOGIN_MAX_FAILED_ATTEMPTS) {
            throw new BusinessException('登录失败次数过多，请 30 分钟后再试', 42900, 429);
        }
    }

    private function recordAdminLoginFailure(string $normalizedUsername): void
    {
        $key = CacheKey::adminLoginFailure($normalizedUsername);
        $attempts = (int) VolatileStore::store()->increment($key, 1);
        VolatileStore::store()->put($key, $attempts, now()->addSeconds(self::ADMIN_LOGIN_FAILED_WINDOW_SECONDS));
    }

    private function clearAdminLoginFailures(string $normalizedUsername): void
    {
        VolatileStore::store()->forget(CacheKey::adminLoginFailure($normalizedUsername));
    }

    private function hashLoginAsUserAgent(string $userAgent): string
    {
        $normalized = preg_replace('/\s+/u', ' ', mb_strtolower(trim($userAgent), 'UTF-8')) ?? '';

        return $normalized !== '' ? hash('sha256', $normalized) : '';
    }
}
