<?php

declare(strict_types=1);

namespace App\Services\Client\V2;

use App\Exceptions\BusinessException;
use App\Models\ApiKey;
use App\Models\User;
use App\Services\System\OperationLogService;
use App\Support\LikeEscape;
use App\Support\SchemaMetadataCache;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;
use Illuminate\Database\Eloquent\Collection;
use Illuminate\Database\QueryException;
use Illuminate\Support\Carbon;
use Illuminate\Support\Facades\DB;

/**
 * 开放 API 密钥的领域核心（控制台与管理端共用）。
 *
 * 三条不变式：
 * 1. 明文只在 create() 的返回值里出现一次，此后任何入口都只能拿到 secret_hint；
 * 2. 数量上限在服务层断言并抛 42200，不靠数据库唯一索引兜底（报错文案要对用户可读）；
 * 3. 所有查询按 user_id 收敛，跨用户拿到的永远是 404 而不是别人的密钥。
 *
 * 审计统一走 activity_logs（module=api_key）；创建与删除用 writeStrict() 包在事务里，
 * 审计没落库时整笔回滚——「密钥删了但查不到是谁删的」在密钥体系里不可接受。
 */
class ApiKeyService
{
    /** base62 字符表：数字 + 大写 + 小写，避免 0/O、1/l 之外的可混淆项不再细分。 */
    private const BASE62_ALPHABET = '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';

    /** api_id 冲突时的重试次数（唯一索引兜底，正常情况下一次就过）。 */
    private const API_ID_MAX_ATTEMPTS = 3;

    private const API_ID_RANDOM_LENGTH = 16;

    private const SECRET_RANDOM_LENGTH = 32;

    public function __construct(
        private readonly OperationLogService $operationLogService,
    ) {}

    /**
     * 创建密钥并返回一次性明文。
     *
     * @param  array<string, mixed>  $data  name / scopes / allowed_ips / rate_limit_per_minute / expires_at
     * @return array{api_key: ApiKey, secret: string}
     */
    public function createForUser(User $user, array $data, ?string $ipAddress = null): array
    {
        $this->assertTableReady();

        $userId = (int) $user->id;
        $this->assertKeyQuota($userId);

        $attributes = [
            'user_id' => $userId,
            'name' => $this->normalizeName($data['name'] ?? ''),
            'scopes' => $this->normalizeScopes($data['scopes'] ?? []),
            'allowed_ips' => $this->normalizeAllowedIps($data['allowed_ips'] ?? null),
            'rate_limit_per_minute' => $this->normalizeRateLimit($data['rate_limit_per_minute'] ?? null),
            'expires_at' => $this->normalizeExpiresAt($data['expires_at'] ?? null),
        ];

        $prefix = (string) config('open_api.api_id_prefix', 'AKID');
        $secretPrefix = (string) config('open_api.secret_prefix', 'sk_live_');

        $created = DB::transaction(function () use ($attributes, $prefix, $secretPrefix, $ipAddress): array {
            $apiKey = null;
            $secret = '';

            for ($attempt = 1; $attempt <= self::API_ID_MAX_ATTEMPTS; $attempt++) {
                $apiId = $prefix.$this->randomBase62(self::API_ID_RANDOM_LENGTH);
                $secret = $secretPrefix.$this->randomBase62(self::SECRET_RANDOM_LENGTH);

                $candidate = new ApiKey;
                $candidate->fill(array_merge($attributes, [
                    'api_id' => $apiId,
                    'secret_ciphertext' => $secret,
                    'secret_hint' => substr($secret, -4),
                ]));

                try {
                    $candidate->save();

                    $apiKey = $candidate;

                    break;
                } catch (QueryException $exception) {
                    // 只对 api_id 唯一冲突重试；其余约束错误（如列长度）必须原样暴露。
                    if ($attempt >= self::API_ID_MAX_ATTEMPTS || ! $this->isDuplicateApiId($exception)) {
                        throw $exception;
                    }
                }
            }

            if (! $apiKey instanceof ApiKey) {
                throw new BusinessException('生成 API 密钥失败，请稍后重试', 50000, 500);
            }

            // 明文只在本次调用返回值里存在；审计只记 api_id 与 hint，绝不含 secret_ciphertext。
            $expiresAt = $apiKey->expires_at;
            $this->operationLogService->writeStrict(
                userId: (int) $apiKey->user_id,
                userType: 'client',
                action: 'api_key.create',
                module: 'api_key',
                targetId: (int) $apiKey->id,
                detail: [
                    'name' => (string) $apiKey->name,
                    'api_id' => (string) $apiKey->api_id,
                    'secret_hint' => (string) $apiKey->secret_hint,
                    'scopes' => (array) $apiKey->scopes,
                    'rate_limit_per_minute' => (int) $apiKey->rate_limit_per_minute,
                    'expires_at' => $expiresAt?->toDateTimeString(),
                ],
                ipAddress: $ipAddress,
            );

            return ['api_key' => $apiKey, 'secret' => $secret];
        });

        return $created;
    }

    /**
     * @return Collection<int, ApiKey>
     */
    public function listForUser(User $user): Collection
    {
        $this->assertTableReady();

        return ApiKey::query()
            ->where('user_id', (int) $user->id)
            ->orderByDesc('id')
            ->get();
    }

    /**
     * 管理端：按目标用户分页查看密钥（只读，供风控与客服排查）。
     *
     * 筛选口径：keyword 匹配名称或 api_id（管理端不展示明文，只能按公开标识检索）；
     * status 支持 active / disabled / expired 三态，expired 与 disabled 互斥判断
     * （已过期且被禁用的密钥归入 disabled，便于管理员先恢复再看是否仍过期）。
     *
     * @param  array<string, mixed>  $filters
     */
    public function paginateForAdmin(int $userId, array $filters, int $perPage = 20): LengthAwarePaginator
    {
        $this->assertTableReady();

        $query = ApiKey::query()->where('user_id', $userId);

        $keyword = trim((string) ($filters['keyword'] ?? ''));
        if ($keyword !== '') {
            $like = LikeEscape::contains($keyword);
            $query->where(function ($builder) use ($like): void {
                $builder->where('name', 'like', $like)->orWhere('api_id', 'like', $like);
            });
        }

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status === 'active') {
            $query->whereNull('disabled_at')
                ->where(function ($builder): void {
                    $builder->whereNull('expires_at')->orWhere('expires_at', '>', now());
                });
        } elseif ($status === 'disabled') {
            $query->whereNotNull('disabled_at');
        } elseif ($status === 'expired') {
            $query->whereNull('disabled_at')->whereNotNull('expires_at')->where('expires_at', '<=', now());
        }

        return $query->orderByDesc('id')->paginate($perPage);
    }

    /**
     * 管理端：在用户归属校验后取密钥，不属于该用户一律 404。
     */
    public function findForAdminOrFail(int $userId, int $id): ApiKey
    {
        $this->assertTableReady();

        return ApiKey::query()
            ->where('user_id', $userId)
            ->findOrFail($id);
    }

    /**
     * 管理端禁用：在用户归属校验后执行，审计 actor_type=admin。
     */
    public function disableByAdmin(int $userId, int $id, ?int $adminId = null, ?string $adminName = null, ?string $ipAddress = null): ApiKey
    {
        $apiKey = $this->findForAdminOrFail($userId, $id);

        if ($apiKey->disabled_at === null) {
            $apiKey->forceFill(['disabled_at' => Carbon::now()])->save();

            $this->operationLogService->write(
                userId: $adminId ?? 0,
                userType: 'admin',
                action: 'api_key.disable',
                module: 'api_key',
                targetId: (int) $apiKey->id,
                detail: [
                    'api_id' => (string) $apiKey->api_id,
                    'owner_user_id' => $userId,
                    'operator_name' => (string) ($adminName ?? ''),
                ],
                ipAddress: $ipAddress,
            );
        }

        return $apiKey;
    }

    /**
     * 管理端启用：在用户归属校验后执行，审计 actor_type=admin。
     */
    public function enableByAdmin(int $userId, int $id, ?int $adminId = null, ?string $adminName = null, ?string $ipAddress = null): ApiKey
    {
        $apiKey = $this->findForAdminOrFail($userId, $id);

        if ($apiKey->disabled_at !== null) {
            $apiKey->forceFill(['disabled_at' => null])->save();

            $this->operationLogService->write(
                userId: $adminId ?? 0,
                userType: 'admin',
                action: 'api_key.enable',
                module: 'api_key',
                targetId: (int) $apiKey->id,
                detail: [
                    'api_id' => (string) $apiKey->api_id,
                    'owner_user_id' => $userId,
                    'operator_name' => (string) ($adminName ?? ''),
                ],
                ipAddress: $ipAddress,
            );
        }

        return $apiKey;
    }

    /**
     * 管理端删除：物理删除不可恢复，审计与删除同事务，日志没落库就不删。
     */
    public function deleteByAdmin(int $userId, int $id, ?int $adminId = null, ?string $adminName = null, ?string $ipAddress = null): void
    {
        $apiKey = $this->findForAdminOrFail($userId, $id);
        $snapshot = [
            'id' => (int) $apiKey->id,
            'name' => (string) $apiKey->name,
            'api_id' => (string) $apiKey->api_id,
            'secret_hint' => (string) $apiKey->secret_hint,
            'owner_user_id' => $userId,
            'operator_name' => (string) ($adminName ?? ''),
        ];

        DB::transaction(function () use ($apiKey, $snapshot, $adminId, $ipAddress): void {
            $apiKey->delete();

            $this->operationLogService->writeStrict(
                userId: $adminId ?? 0,
                userType: 'admin',
                action: 'api_key.delete',
                module: 'api_key',
                targetId: $snapshot['id'],
                detail: $snapshot,
                ipAddress: $ipAddress,
            );
        });
    }

    public function findForUserOrFail(User $user, int $id): ApiKey
    {
        $this->assertTableReady();

        return ApiKey::query()
            ->where('user_id', (int) $user->id)
            ->findOrFail($id);
    }

    /**
     * 更新可编辑字段（名称、scope、IP 白名单、限流、过期时间）。
     *
     * 只有显式出现在 $data 里的键才会被改动：表单里未提交 allowed_ips 与「提交空值清空白名单」
     * 是两种语义，不能用 ?? 一律覆盖。
     *
     * @param  array<string, mixed>  $data
     */
    public function updateForUser(User $user, int $id, array $data, ?string $ipAddress = null): ApiKey
    {
        $apiKey = $this->findForUserOrFail($user, $id);

        $updates = [];
        $changed = [];

        if (array_key_exists('name', $data)) {
            $updates['name'] = $this->normalizeName($data['name']);
            $changed['name'] = $updates['name'];
        }

        if (array_key_exists('scopes', $data)) {
            $updates['scopes'] = $this->normalizeScopes($data['scopes']);
            $changed['scopes'] = $updates['scopes'];
        }

        if (array_key_exists('allowed_ips', $data)) {
            $updates['allowed_ips'] = $this->normalizeAllowedIps($data['allowed_ips']);
            $changed['allowed_ips'] = $updates['allowed_ips'];
        }

        if (array_key_exists('rate_limit_per_minute', $data)) {
            $updates['rate_limit_per_minute'] = $this->normalizeRateLimit($data['rate_limit_per_minute']);
            $changed['rate_limit_per_minute'] = $updates['rate_limit_per_minute'];
        }

        if (array_key_exists('expires_at', $data)) {
            $updates['expires_at'] = $this->normalizeExpiresAt($data['expires_at']);
            $changed['expires_at'] = $updates['expires_at']?->toDateTimeString();
        }

        if ($updates === []) {
            return $apiKey;
        }

        $apiKey->fill($updates);
        $apiKey->save();

        $this->operationLogService->write(
            userId: (int) $apiKey->user_id,
            userType: 'client',
            action: 'api_key.update',
            module: 'api_key',
            targetId: (int) $apiKey->id,
            detail: array_merge(['api_id' => (string) $apiKey->api_id], $changed),
            ipAddress: $ipAddress,
        );

        return $apiKey;
    }

    public function disable(User $user, int $id, ?string $ipAddress = null): ApiKey
    {
        $apiKey = $this->findForUserOrFail($user, $id);

        if ($apiKey->disabled_at === null) {
            $apiKey->disabled_at = Carbon::now();
            $apiKey->save();

            $this->operationLogService->write(
                userId: (int) $apiKey->user_id,
                userType: 'client',
                action: 'api_key.disable',
                module: 'api_key',
                targetId: (int) $apiKey->id,
                detail: ['api_id' => (string) $apiKey->api_id],
                ipAddress: $ipAddress,
            );
        }

        return $apiKey;
    }

    public function enable(User $user, int $id, ?string $ipAddress = null): ApiKey
    {
        $apiKey = $this->findForUserOrFail($user, $id);

        if ($apiKey->disabled_at !== null) {
            $apiKey->disabled_at = null;
            $apiKey->save();

            $this->operationLogService->write(
                userId: (int) $apiKey->user_id,
                userType: 'client',
                action: 'api_key.enable',
                module: 'api_key',
                targetId: (int) $apiKey->id,
                detail: ['api_id' => (string) $apiKey->api_id],
                ipAddress: $ipAddress,
            );
        }

        return $apiKey;
    }

    /**
     * 物理删除（不可恢复，对齐腾讯云口径）。审计与删除在同一事务里，日志没落库就不删。
     */
    public function delete(User $user, int $id, ?string $ipAddress = null): void
    {
        $apiKey = $this->findForUserOrFail($user, $id);
        $snapshot = [
            'id' => (int) $apiKey->id,
            'name' => (string) $apiKey->name,
            'api_id' => (string) $apiKey->api_id,
            'secret_hint' => (string) $apiKey->secret_hint,
            'scopes' => (array) $apiKey->scopes,
        ];

        DB::transaction(function () use ($apiKey, $snapshot, $ipAddress): void {
            $apiKey->delete();

            // 删除后 activity_logs 里的 api_id 是唯一还能追溯的标识，务必带上。
            $this->operationLogService->writeStrict(
                userId: (int) $apiKey->user_id,
                userType: 'client',
                action: 'api_key.delete',
                module: 'api_key',
                targetId: $snapshot['id'],
                detail: $snapshot,
                ipAddress: $ipAddress,
            );
        });
    }

    /**
     * 数量上限断言（config open_api.max_keys_per_user）。
     */
    public function assertKeyQuota(int $userId): void
    {
        $max = max(1, (int) config('open_api.max_keys_per_user', 2));
        $existing = (int) ApiKey::query()->where('user_id', $userId)->count();

        if ($existing >= $max) {
            throw new BusinessException(sprintf('最多只能创建 %d 个 API 密钥', $max), 42200);
        }
    }

    /**
     * 迁移前空转：表不存在时按「无密钥」处理，避免升级窗口里控制台 500。
     */
    private function assertTableReady(): void
    {
        if (! SchemaMetadataCache::hasTable('api_keys')) {
            throw new BusinessException('API 密钥功能尚未初始化，请稍后再试', 50000, 500);
        }
    }

    private function isDuplicateApiId(QueryException $exception): bool
    {
        $message = $exception->getMessage();

        return str_contains($message, 'api_keys_api_id_unique')
            || str_contains($message, 'api_keys.api_id');
    }

    private function normalizeName(mixed $name): string
    {
        $trimmed = trim((string) $name);

        if ($trimmed === '') {
            throw new BusinessException('请填写密钥名称', 42200);
        }

        return mb_substr($trimmed, 0, 50);
    }

    /**
     * @return list<string>
     */
    private function normalizeScopes(mixed $scopes): array
    {
        if (is_string($scopes)) {
            $scopes = preg_split('/[\s,]+/', $scopes) ?: [];
        }

        if (! is_array($scopes)) {
            throw new BusinessException('请选择密钥的权限范围', 42200);
        }

        $catalog = array_keys((array) config('open_api.scopes', []));
        $normalized = [];

        foreach ($scopes as $scope) {
            $value = trim((string) $scope);

            if ($value === '') {
                continue;
            }

            if (! in_array($value, $catalog, true)) {
                throw new BusinessException('权限范围不合法', 42200);
            }

            $normalized[$value] = true;
        }

        if ($normalized === []) {
            throw new BusinessException('请至少选择一项权限范围', 42200);
        }

        return array_keys($normalized);
    }

    private function normalizeAllowedIps(mixed $allowedIps): ?string
    {
        $raw = trim((string) $allowedIps);

        if ($raw === '') {
            return null;
        }

        $parts = preg_split('/[\s,]+/', $raw) ?: [];
        $normalized = [];

        foreach ($parts as $part) {
            $value = trim($part);

            if ($value === '') {
                continue;
            }

            $normalized[$value] = true;
        }

        if ($normalized === []) {
            return null;
        }

        // 统一按行存储，模型侧仍然接受逗号分隔的历史写法。
        return implode("\n", array_keys($normalized));
    }

    private function normalizeRateLimit(mixed $rateLimit): int
    {
        $default = (int) config('open_api.default_rate_limit', 60);
        $max = max(1, (int) config('open_api.max_rate_limit', 600));

        if ($rateLimit === null || $rateLimit === '') {
            return $default;
        }

        $value = (int) $rateLimit;

        if ($value <= 0) {
            return $default;
        }

        return min($value, $max);
    }

    private function normalizeExpiresAt(mixed $expiresAt): ?Carbon
    {
        if ($expiresAt === null || $expiresAt === '') {
            return null;
        }

        if ($expiresAt instanceof \DateTimeInterface) {
            return Carbon::instance($expiresAt);
        }

        try {
            return Carbon::parse((string) $expiresAt);
        } catch (\Throwable) {
            throw new BusinessException('过期时间格式不正确', 42200);
        }
    }

    private function randomBase62(int $length): string
    {
        $alphabet = self::BASE62_ALPHABET;
        $maxIndex = strlen($alphabet) - 1;
        $token = '';

        for ($i = 0; $i < $length; $i++) {
            $token .= $alphabet[random_int(0, $maxIndex)];
        }

        return $token;
    }
}
