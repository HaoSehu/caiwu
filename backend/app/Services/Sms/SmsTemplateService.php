<?php

declare(strict_types=1);

namespace App\Services\Sms;

use App\Exceptions\BusinessException;
use App\Models\Setting;
use App\Models\SmsAccount;
use App\Models\SmsTemplate;
use App\Models\User;
use App\Support\LikeEscape;
use App\Support\SmsProviderReview;
use Illuminate\Contracts\Pagination\LengthAwarePaginator;
use Illuminate\Database\Eloquent\Builder;
use Illuminate\Database\Eloquent\Collection;
use Illuminate\Support\Facades\DB;

/**
 * 租户短信模板生命周期 + 平台免审核模板维护。
 *
 * 状态机（与签名一致，不可跳级）：
 *   draft ──submit──▶ pending ──approve──▶ approved ──offline──▶ offline（终态）
 *                       └──────reject───▶ rejected ──submit──▶ pending
 *
 * 三条必须守住的规则：
 * 1. **改正文/名称/场景即重审**：运营商按「名称 + 正文」审核，任何一项变了旧结论都不适用，
 *    必须回到 pending 并清空运营商回写；只改申请说明（remark）不打回。
 * 2. **提交受开关约束**：平台开关（settings: sms_template.client_submit_enabled）与
 *    租户覆盖（sms_accounts.allow_template_submit）任一明确拒绝就拒绝；
 *    关闭时不允许新建/提审，但已有模板的发送不受影响。
 * 3. **平台模板免审核**：user_id=0、is_platform=true，创建即 approved，
 *    租户端只读，只有管理端能维护。
 */
class SmsTemplateService
{
    private const NAME_MIN_LENGTH = 2;

    private const NAME_MAX_LENGTH = 32;

    private const CONTENT_MAX_LENGTH = 1000;

    public const SETTING_GROUP = 'sms_template';

    public const SETTING_CLIENT_SUBMIT = 'client_submit_enabled';

    public function __construct(
        private readonly SmsTemplateUpstreamService $upstream,
    ) {}

    /**
     * @param  array<string, mixed>  $filters  keyword / status
     * @return LengthAwarePaginator<int, SmsTemplate>
     */
    public function paginateForUser(User $user, array $filters, int $perPage): LengthAwarePaginator
    {
        $query = SmsTemplate::query()
            ->where('user_id', (int) $user->id)
            ->where('is_platform', false)
            ->orderByDesc('id');

        $status = trim((string) ($filters['status'] ?? ''));
        if ($status !== '') {
            $query->where('status', $status);
        }

        $keyword = trim((string) ($filters['keyword'] ?? ''));
        if ($keyword !== '') {
            $query->where(function (Builder $builder) use ($keyword): void {
                $builder->where('name', 'like', LikeEscape::contains($keyword))
                    ->orWhere('content', 'like', LikeEscape::contains($keyword));
            });
        }

        return $query->paginate($perPage);
    }

    /**
     * 平台免审核模板（全租户只读可用）。
     *
     * @return Collection<int, SmsTemplate>
     */
    public function platformTemplates()
    {
        return SmsTemplate::query()
            ->where('is_platform', true)
            ->where('status', SmsTemplate::STATUS_APPROVED)
            ->orderBy('id')
            ->get();
    }

    /**
     * 该租户当前是否被允许提交模板。
     *
     * 优先级：租户覆盖（sms_accounts.allow_template_submit）> 平台开关。
     */
    public function submitEnabledFor(User $user): bool
    {
        $account = SmsAccount::query()->where('user_id', (int) $user->id)->first();

        if ($account instanceof SmsAccount && $account->allow_template_submit !== null) {
            return (bool) $account->allow_template_submit;
        }

        return $this->platformSubmitEnabled();
    }

    public function platformSubmitEnabled(): bool
    {
        $raw = Setting::getValue(self::SETTING_GROUP, self::SETTING_CLIENT_SUBMIT, '0');

        return in_array((string) $raw, ['1', 'true', 'on'], true);
    }

    /**
     * 新建模板。
     *
     * @param  array<string, mixed>  $data  name / scene / content / remark
     */
    public function createForUser(User $user, array $data): SmsTemplate
    {
        $this->assertCanSubmit($user);

        $name = trim((string) ($data['name'] ?? ''));
        $content = trim((string) ($data['content'] ?? ''));
        $this->assertContentValid($name, $content);

        $template = SmsTemplate::query()->create([
            'user_id' => (int) $user->id,
            'is_platform' => false,
            'name' => $name,
            'scene' => $this->normalizeScene((string) ($data['scene'] ?? '')),
            'content' => $content,
            'variables_json' => SmsTemplate::extractVariables($content),
            'remark' => mb_substr(trim((string) ($data['remark'] ?? '')), 0, 255),
            'status' => SmsTemplate::STATUS_DRAFT,
            'reject_reason' => '',
            'provider_key' => '',
            'provider_template_id' => '',
            'provider_status' => '',
            'provider_status_text' => '',
            'provider_reason' => '',
            'usage_count' => 0,
        ]);

        return $template;
    }

    /**
     * 修改模板：内容类字段变化即打回 pending 并清空运营商回写。
     *
     * @param  array<string, mixed>  $data
     */
    public function updateForUser(User $user, int $id, array $data): SmsTemplate
    {
        $template = $this->findForUserOrFail($user, $id);

        if ($template->status === SmsTemplate::STATUS_OFFLINE) {
            throw new BusinessException('已下线的模板不能修改，请新建模板', 42200, 422);
        }

        $updates = [];
        $statusChanged = false;

        if (array_key_exists('name', $data)) {
            $name = trim((string) $data['name']);
            if ($name !== (string) $template->name) {
                $this->assertContentValid($name, (string) $template->content);
                $updates['name'] = $name;
                $statusChanged = true;
            }
        }

        if (array_key_exists('content', $data)) {
            $content = trim((string) $data['content']);
            if ($content !== (string) $template->content) {
                $this->assertContentValid(
                    (string) ($updates['name'] ?? $template->name),
                    $content
                );
                $updates['content'] = $content;
                $updates['variables_json'] = SmsTemplate::extractVariables($content);
                $statusChanged = true;
            }
        }

        if (array_key_exists('scene', $data)) {
            $scene = $this->normalizeScene((string) $data['scene']);
            if ($scene !== (string) $template->scene) {
                $updates['scene'] = $scene;
                $statusChanged = true;
            }
        }

        if (array_key_exists('remark', $data)) {
            $remark = mb_substr(trim((string) $data['remark']), 0, 255);
            if ($remark !== (string) $template->remark) {
                $updates['remark'] = $remark;
            }
        }

        if ($statusChanged) {
            // 改内容就是重新提审：开关关闭时不允许借「编辑」绕过提交限制
            $this->assertCanSubmit($user);

            $updates['status'] = SmsTemplate::STATUS_PENDING;
            $updates['submitted_at'] = now();
            $updates['reviewed_at'] = null;
            $updates['reviewed_by'] = null;
            $updates['reject_reason'] = '';
            $updates['provider_template_id'] = '';
            $updates['provider_status'] = '';
            $updates['provider_status_text'] = '';
            $updates['provider_reason'] = '';
        }

        if ($updates !== []) {
            $template->forceFill($updates)->save();
        }

        // 内容类字段变化后直接推运营商：否则列表会停在「审核中」且运营商列是「未提交」，
        // 而前端只在草稿/驳回时才给「提交审核」入口，模板会卡死在中间态。
        if ($statusChanged) {
            return $this->upstream->push($template->fresh() ?? $template);
        }

        return $template->fresh() ?? $template;
    }

    public function submit(User $user, int $id): SmsTemplate
    {
        $template = $this->findForUserOrFail($user, $id);

        $this->assertCanSubmit($user);

        if ($template->status === SmsTemplate::STATUS_OFFLINE) {
            throw new BusinessException('已下线的模板不能重新提交，请新建模板', 42200, 422);
        }

        if ($template->status === SmsTemplate::STATUS_APPROVED) {
            throw new BusinessException('模板已通过审核，无需重复提交', 42200, 422);
        }

        $template->forceFill([
            'status' => SmsTemplate::STATUS_PENDING,
            'submitted_at' => now(),
            'reject_reason' => '',
        ])->save();

        return $this->upstream->push($template->fresh() ?? $template);
    }

    public function deleteForUser(User $user, int $id): void
    {
        $template = $this->findForUserOrFail($user, $id);

        if ($template->status === SmsTemplate::STATUS_PENDING) {
            throw new BusinessException('审核中的模板不能删除，请等待审核结果', 42200, 422);
        }

        $template->delete();
    }

    public function findForUserOrFail(User $user, int $id): SmsTemplate
    {
        $template = SmsTemplate::query()
            ->where('id', $id)
            ->where('user_id', (int) $user->id)
            ->where('is_platform', false)
            ->first();

        if (! $template instanceof SmsTemplate) {
            throw new BusinessException('模板不存在', 40400, 404);
        }

        return $template;
    }

    /**
     * 管理端审核通过：运营商仍在审/已驳回时不允许平台先放行（与签名同口径）。
     */
    public function approve(int $id, ?int $adminId): SmsTemplate
    {
        return DB::transaction(function () use ($id, $adminId): SmsTemplate {
            $template = SmsTemplate::query()->lockForUpdate()->find($id);

            if (! $template instanceof SmsTemplate) {
                throw new BusinessException('模板不存在', 40400, 404);
            }

            if ($template->status !== SmsTemplate::STATUS_PENDING) {
                throw new BusinessException('模板当前状态不允许审核通过', 40900, 409);
            }

            if (SmsProviderReview::needsCarrierReview((string) $template->provider_key)
                && in_array((string) $template->provider_status, [
                    SmsProviderReview::STATUS_PENDING,
                    SmsProviderReview::STATUS_REJECTED,
                    SmsProviderReview::STATUS_DELETED,
                ], true)) {
                throw new BusinessException('该模板仍在运营商审核中或已被运营商驳回，请先同步运营商状态或让租户重新提交', 40900, 409);
            }

            $template->forceFill([
                'status' => SmsTemplate::STATUS_APPROVED,
                'reject_reason' => '',
                'reviewed_by' => $adminId,
                'reviewed_at' => now(),
            ])->save();

            return $template->fresh() ?? $template;
        });
    }

    public function reject(int $id, string $reason, ?int $adminId): SmsTemplate
    {
        $reason = trim($reason);
        if ($reason === '') {
            throw new BusinessException('请填写驳回原因', 42200, 422);
        }

        return DB::transaction(function () use ($id, $reason, $adminId): SmsTemplate {
            $template = SmsTemplate::query()->lockForUpdate()->find($id);

            if (! $template instanceof SmsTemplate) {
                throw new BusinessException('模板不存在', 40400, 404);
            }

            if ($template->status !== SmsTemplate::STATUS_PENDING) {
                throw new BusinessException('模板当前状态不允许驳回', 40900, 409);
            }

            $template->forceFill([
                'status' => SmsTemplate::STATUS_REJECTED,
                'reject_reason' => mb_substr($reason, 0, 500),
                'reviewed_by' => $adminId,
                'reviewed_at' => now(),
            ])->save();

            return $template->fresh() ?? $template;
        });
    }

    public function offline(int $id, string $reason, ?int $adminId): SmsTemplate
    {
        $reason = trim($reason);
        if ($reason === '') {
            throw new BusinessException('请填写下线原因', 42200, 422);
        }

        return DB::transaction(function () use ($id, $reason, $adminId): SmsTemplate {
            $template = SmsTemplate::query()->lockForUpdate()->find($id);

            if (! $template instanceof SmsTemplate) {
                throw new BusinessException('模板不存在', 40400, 404);
            }

            if ($template->status === SmsTemplate::STATUS_OFFLINE) {
                throw new BusinessException('模板已下线', 40900, 409);
            }

            $template->forceFill([
                'status' => SmsTemplate::STATUS_OFFLINE,
                'reject_reason' => mb_substr($reason, 0, 500),
                'reviewed_by' => $adminId,
                'reviewed_at' => now(),
            ])->save();

            return $template->fresh() ?? $template;
        });
    }

    /**
     * 平台免审核模板：创建即 approved，不走运营商与平台审核。
     *
     * @param  array<string, mixed>  $data
     */
    public function createPlatform(array $data, ?int $adminId): SmsTemplate
    {
        $name = trim((string) ($data['name'] ?? ''));
        $content = trim((string) ($data['content'] ?? ''));
        $this->assertContentValid($name, $content);

        // 已改用主键 ID 引用，名称就是运营识别模板的唯一标签：同名直接拒绝，避免两张一样的模板
        $exists = SmsTemplate::query()
            ->where('is_platform', true)
            ->where('name', $name)
            ->exists();

        if ($exists) {
            throw new BusinessException('已存在同名平台模板', 42200, 422);
        }

        return SmsTemplate::query()->create([
            'user_id' => SmsTemplate::PLATFORM_USER_ID,
            'is_platform' => true,
            'name' => $name,
            'scene' => $this->normalizeScene((string) ($data['scene'] ?? '')),
            'content' => $content,
            'variables_json' => SmsTemplate::extractVariables($content),
            'remark' => mb_substr(trim((string) ($data['remark'] ?? '')), 0, 255),
            'status' => SmsTemplate::STATUS_APPROVED,
            'reject_reason' => '',
            'provider_key' => '',
            'provider_template_id' => '',
            'provider_status' => '',
            'provider_status_text' => '',
            'provider_reason' => '',
            'reviewed_by' => $adminId,
            'reviewed_at' => now(),
            'usage_count' => 0,
        ]);
    }

    /**
     * @param  array<string, mixed>  $data
     */
    public function updatePlatform(int $id, array $data): SmsTemplate
    {
        $template = $this->findPlatformOrFail($id);

        $updates = [];

        if (array_key_exists('name', $data)) {
            $updates['name'] = trim((string) $data['name']);
        }

        if (array_key_exists('content', $data)) {
            $content = trim((string) $data['content']);
            $updates['content'] = $content;
            $updates['variables_json'] = SmsTemplate::extractVariables($content);
        }

        if (array_key_exists('scene', $data)) {
            $updates['scene'] = $this->normalizeScene((string) $data['scene']);
        }

        if (array_key_exists('remark', $data)) {
            $updates['remark'] = mb_substr(trim((string) $data['remark']), 0, 255);
        }

        $name = (string) ($updates['name'] ?? $template->name);
        $content = (string) ($updates['content'] ?? $template->content);
        $this->assertContentValid($name, $content);

        if ($updates !== []) {
            $template->forceFill($updates)->save();
        }

        return $template->fresh() ?? $template;
    }

    public function deletePlatform(int $id): void
    {
        $this->findPlatformOrFail($id)->delete();
    }

    public function findPlatformOrFail(int $id): SmsTemplate
    {
        $template = SmsTemplate::query()
            ->where('id', $id)
            ->where('is_platform', true)
            ->first();

        if (! $template instanceof SmsTemplate) {
            throw new BusinessException('平台模板不存在', 40400, 404);
        }

        return $template;
    }

    /**
     * 发送侧解析模板：本租户的模板或平台免审核模板，按主键 ID 取。
     *
     * 找不到返回 null（调用方可能传的是历史业务码或已删除的模板，交由上层决定口径）；
     * 找到但不可用时抛错，避免把未过审的模板发出去。
     */
    public function findForSend(User $user, int $templateId): ?SmsTemplate
    {
        if ($templateId <= 0) {
            return null;
        }

        $template = SmsTemplate::query()
            ->where('id', $templateId)
            ->where(function (Builder $builder) use ($user): void {
                $builder->where(function (Builder $own) use ($user): void {
                    $own->where('user_id', (int) $user->id)->where('is_platform', false);
                })->orWhere('is_platform', true);
            })
            ->first();

        if (! $template instanceof SmsTemplate) {
            return null;
        }

        if (! $template->isSendable()) {
            throw new BusinessException(
                sprintf(
                    '模板「%s」当前不可用（%s），请等待审核通过后再发送',
                    (string) $template->name,
                    SmsTemplate::statusLabel((string) $template->status)
                ),
                42200,
                422
            );
        }

        return $template;
    }

    public function markUsed(SmsTemplate $template, int $count): void
    {
        if ($count <= 0) {
            return;
        }

        SmsTemplate::query()->whereKey((int) $template->id)->increment('usage_count', $count);
    }

    private function assertCanSubmit(User $user): void
    {
        if (! $this->submitEnabledFor($user)) {
            throw new BusinessException('当前账号未开通模板提交权限，请联系平台开通', 40300, 403);
        }
    }

    private function assertContentValid(string $name, string $content): void
    {
        $nameLength = mb_strlen($name);
        if ($nameLength < self::NAME_MIN_LENGTH || $nameLength > self::NAME_MAX_LENGTH) {
            throw new BusinessException(
                sprintf('模板名称长度为 %d–%d 个字符', self::NAME_MIN_LENGTH, self::NAME_MAX_LENGTH),
                42200,
                422
            );
        }

        if (trim($content) === '') {
            throw new BusinessException('请填写模板正文', 42200, 422);
        }

        if (mb_strlen($content) > self::CONTENT_MAX_LENGTH) {
            throw new BusinessException(
                sprintf('模板正文不能超过 %d 个字符', self::CONTENT_MAX_LENGTH),
                42200,
                422
            );
        }
    }

    private function normalizeScene(string $scene): string
    {
        return in_array($scene, [
            SmsTemplate::SCENE_VERIFY,
            SmsTemplate::SCENE_NOTIFY,
            SmsTemplate::SCENE_MARKETING,
        ], true) ? $scene : SmsTemplate::SCENE_NOTIFY;
    }
}
