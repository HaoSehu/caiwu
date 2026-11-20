<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsSignatureBlacklist;
use App\Support\LikeEscape;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;

/**
 * 签名黑名单：匹配口径与管理端维护。
 *
 * 匹配规则只有两条，顺序固定「精准 → 包含」：
 * - 精准匹配优先，因为它是运营特意封死的具体名称，命中原因最明确；
 * - 包含匹配兜后，用来挡「银行/公安/运营商」这类通用禁词。
 *
 * 查询一律只看 `status=true` 的规则：停用是运营的撤销手段，不能留下暗中生效的口径。
 * 规则量级是几十到几百条，创建签名本身低频，因此不做缓存——避免多实例下
 * 改了黑名单却要等缓存过期才生效。
 */
class SmsSignatureBlacklistService
{
    /**
     * @param  array{keyword?: string, match_type?: string, status?: mixed}  $filters
     * @return LengthAwarePaginator<int, SmsSignatureBlacklist>
     */
    public function paginate(array $filters = [], int $perPage = 20): LengthAwarePaginator
    {
        $query = SmsSignatureBlacklist::query()->orderByDesc('id');

        $keyword = trim((string) ($filters['keyword'] ?? ''));
        if ($keyword !== '') {
            $query->where('keyword', 'like', LikeEscape::contains($keyword));
        }

        $matchType = trim((string) ($filters['match_type'] ?? ''));
        if ($matchType !== '') {
            $query->where('match_type', $matchType);
        }

        if (array_key_exists('status', $filters) && $filters['status'] !== null && $filters['status'] !== '') {
            $query->where('status', (bool) $filters['status']);
        }

        return $query->paginate($perPage);
    }

    /**
     * @param  array{keyword: string, match_type: string, reason?: string, status?: bool}  $data
     */
    public function create(array $data, ?int $adminId = null): SmsSignatureBlacklist
    {
        $keyword = SmsSignatureBlacklist::normalizeKeyword($data['keyword']);
        $matchType = $this->assertMatchType((string) $data['match_type']);
        $this->assertKeywordUsable($keyword, $matchType, null);

        return SmsSignatureBlacklist::query()->create([
            'keyword' => $keyword,
            'match_type' => $matchType,
            'reason' => mb_substr(trim((string) ($data['reason'] ?? '')), 0, 255),
            'status' => (bool) ($data['status'] ?? true),
            'created_by' => $adminId,
        ]);
    }

    /**
     * @param  array{keyword?: string, match_type?: string, reason?: string, status?: bool}  $data
     */
    public function update(int $id, array $data): SmsSignatureBlacklist
    {
        $rule = $this->findOrFail($id);

        $updates = [];

        if (array_key_exists('keyword', $data)) {
            $normalized = SmsSignatureBlacklist::normalizeKeyword((string) $data['keyword']);
            $matchType = array_key_exists('match_type', $data)
                ? $this->assertMatchType((string) $data['match_type'])
                : (string) $rule->match_type;

            $this->assertKeywordUsable($normalized, $matchType, (int) $rule->id);

            $updates['keyword'] = $normalized;
        }

        if (array_key_exists('match_type', $data)) {
            $matchType = $this->assertMatchType((string) $data['match_type']);
            $keyword = $updates['keyword'] ?? (string) $rule->keyword;

            $this->assertKeywordUsable($keyword, $matchType, (int) $rule->id);

            $updates['match_type'] = $matchType;
        }

        if (array_key_exists('reason', $data)) {
            $updates['reason'] = mb_substr(trim((string) $data['reason']), 0, 255);
        }

        if (array_key_exists('status', $data)) {
            $updates['status'] = (bool) $data['status'];
        }

        if ($updates !== []) {
            $rule->forceFill($updates)->save();
        }

        return $rule->fresh() ?? $rule;
    }

    public function delete(int $id): void
    {
        $this->findOrFail($id)->delete();
    }

    /**
     * 命中检测：返回第一条命中的规则，未命中返回 null。
     *
     * 入参可以是签名原文（含【】），内部统一归一化，调用方不用先处理格式。
     */
    public function match(string $signatureName): ?SmsSignatureBlacklist
    {
        $normalized = SmsSignatureBlacklist::normalizeKeyword($signatureName);
        if ($normalized === '') {
            return null;
        }

        $rules = SmsSignatureBlacklist::query()
            ->where('status', true)
            ->orderByRaw('case when match_type = ? then 0 else 1 end', [SmsSignatureBlacklist::MATCH_EXACT])
            ->orderBy('id')
            ->get();

        foreach ($rules as $rule) {
            $keyword = (string) $rule->keyword;
            if ($keyword === '') {
                continue;
            }

            if ((string) $rule->match_type === SmsSignatureBlacklist::MATCH_EXACT) {
                if ($normalized === $keyword) {
                    return $rule;
                }

                continue;
            }

            if (mb_strpos($normalized, $keyword) !== false) {
                return $rule;
            }
        }

        return null;
    }

    /**
     * 命中即拒绝；拒绝文案带上运营填写的原因，让租户知道该怎么改名。
     */
    public function assertAllowed(string $signatureName): void
    {
        $rule = $this->match($signatureName);
        if (! $rule instanceof SmsSignatureBlacklist) {
            return;
        }

        $reason = trim((string) $rule->reason);
        $suffix = $reason !== '' ? '（'.$reason.'）' : '';

        throw new BusinessException('签名名称命中黑名单：'.$rule->keyword.$suffix, 42200, 422);
    }

    private function findOrFail(int $id): SmsSignatureBlacklist
    {
        $rule = SmsSignatureBlacklist::query()->find($id);

        if (! $rule instanceof SmsSignatureBlacklist) {
            throw new BusinessException('黑名单规则不存在', 40400, 404);
        }

        return $rule;
    }

    private function assertMatchType(string $matchType): string
    {
        $matchType = trim($matchType);

        if (! array_key_exists($matchType, SmsSignatureBlacklist::matchTypes())) {
            throw new BusinessException('匹配方式取值无效', 42200, 422);
        }

        return $matchType;
    }

    /**
     * 关键词必须非空且同「匹配方式」下唯一。
     *
     * 唯一性在应用层判一次，是为了给出可读错误；数据库唯一索引兜并发。
     */
    private function assertKeywordUsable(string $keyword, string $matchType, ?int $ignoreId): void
    {
        if ($keyword === '') {
            throw new BusinessException('关键词不能为空', 42200, 422);
        }

        $exists = SmsSignatureBlacklist::query()
            ->where('match_type', $matchType)
            ->where('keyword', $keyword)
            ->when($ignoreId !== null, static fn ($query) => $query->where('id', '!=', $ignoreId))
            ->exists();

        if ($exists) {
            throw new BusinessException('该匹配方式下已存在相同关键词', 42200, 422);
        }
    }
}
