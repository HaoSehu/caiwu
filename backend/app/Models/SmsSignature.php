<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 租户短信签名。
 *
 * 状态机：draft → pending → approved / rejected；approved → offline；
 * rejected 可改后重提；offline 不可回 approved（只能新建）。
 *
 * 提审链路（2026-11 起）：租户点「提交审核」时平台直接调用上游（MC 云）
 * `POST /api/v1/sms/signatures` 提审，本地 status 与上游状态并行记录：
 * - `status` 是**平台侧**的可用性状态，发送侧只认它；
 * - `provider_status` 是**上游**的审核结论，由同步命令/手动刷新回写；
 * - 上游 approved 会同时把本地置 approved 并回填 provider_sign_id/name；
 *   上游 rejected 会把本地置 rejected 并写入 provider_reason。
 *
 * 发送侧的可用集合 = status=approved AND user_id=本租户 AND 上游签名信息非空。
 * 最后一条不能省：上游可能只有签名文案（历史 MC 云）而没有 ID，只认 ID 会把
 * 已经报备成功的签名判成不可发。
 *
 * @property int $id
 * @property int $user_id
 * @property string $name
 * @property string $normalized_name
 * @property string $status
 * @property string $channel_type
 * @property string $sign_type
 * @property string $remark
 * @property string $reject_reason
 * @property string $provider_key
 * @property string $provider_status
 * @property string $provider_status_text
 * @property string $provider_reason
 * @property string $provider_sign_id
 * @property string $provider_sign_name
 * @property bool $is_default
 * @property int $usage_count
 * @property Carbon|null $provider_submitted_at
 * @property Carbon|null $provider_synced_at
 * @property Carbon|null $submitted_at
 * @property int|null $reviewed_by
 * @property Carbon|null $reviewed_at
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsSignature extends Model
{
    public const STATUS_DRAFT = 'draft';

    public const STATUS_PENDING = 'pending';

    public const STATUS_APPROVED = 'approved';

    public const STATUS_REJECTED = 'rejected';

    public const STATUS_OFFLINE = 'offline';

    /** 短信通道类型：个人 / 企业，报备主体不同。 */
    public const CHANNEL_PERSONAL = 'personal';

    public const CHANNEL_ENTERPRISE = 'enterprise';

    /** 签名类型：APP / 网站 / 其他，决定报备用途说明的口径。 */
    public const SIGN_TYPE_APP = 'app';

    public const SIGN_TYPE_WEBSITE = 'website';

    public const SIGN_TYPE_OTHER = 'other';

    /** 上游审核状态（与插件返回的 sign.status 同一套字面量）。 */
    public const PROVIDER_STATUS_PENDING = 'pending';

    public const PROVIDER_STATUS_APPROVED = 'approved';

    public const PROVIDER_STATUS_REJECTED = 'rejected';

    public const PROVIDER_STATUS_DELETED = 'deleted';

    /** 提交上游失败（网络/凭据/参数），与「上游驳回」区分：前者可重试。 */
    public const PROVIDER_STATUS_FAILED = 'failed';

    /** 该上游不需要运营商审核（MC 云售卖自行完成报备）。 */
    public const PROVIDER_STATUS_NOT_REQUIRED = 'not_required';

    protected $fillable = [
        'user_id',
        'name',
        'normalized_name',
        'status',
        'channel_type',
        'sign_type',
        'remark',
        'reject_reason',
        'provider_key',
        'provider_status',
        'provider_status_text',
        'provider_reason',
        'provider_sign_id',
        'provider_sign_name',
        'is_default',
        'usage_count',
        'provider_submitted_at',
        'provider_synced_at',
        'submitted_at',
        'reviewed_by',
        'reviewed_at',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'is_default' => 'boolean',
            'usage_count' => 'integer',
            'provider_submitted_at' => 'datetime',
            'provider_synced_at' => 'datetime',
            'submitted_at' => 'datetime',
            'reviewed_by' => 'integer',
            'reviewed_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    /**
     * 通道类型文案（列表与详情共用，避免两处各写一份映射）。
     */
    public static function channelTypeLabel(string $type): string
    {
        return [
            self::CHANNEL_PERSONAL => '个人',
            self::CHANNEL_ENTERPRISE => '企业',
        ][$type] ?? '';
    }

    /**
     * 签名类型文案。
     */
    public static function signTypeLabel(string $type): string
    {
        return [
            self::SIGN_TYPE_APP => 'APP',
            self::SIGN_TYPE_WEBSITE => '网站',
            self::SIGN_TYPE_OTHER => '其他',
        ][$type] ?? '';
    }

    /**
     * 运营商审核状态文案（空串表示尚未提交运营商）。
     *
     * 口径统一叫「运营商审核」而不是「上游审核」：对租户而言只有两个审核方——
     * 平台（我们自己）与运营商（含代报备的上游），拆成三四个名字只会让人来问客服。
     */
    public static function providerStatusLabel(string $status): string
    {
        return [
            '' => '未提交运营商',
            self::PROVIDER_STATUS_NOT_REQUIRED => '无需运营商审核',
            self::PROVIDER_STATUS_PENDING => '运营商审核中',
            self::PROVIDER_STATUS_APPROVED => '运营商审核通过',
            self::PROVIDER_STATUS_REJECTED => '运营商驳回',
            self::PROVIDER_STATUS_DELETED => '运营商已删除',
            self::PROVIDER_STATUS_FAILED => '提交运营商失败',
        ][$status] ?? $status;
    }

    /**
     * 该上游是否需要走运营商审核。
     *
     * MC 云（售卖）自己就是代报备方，运营商审核对它是空概念，平台侧只展示
     * 「无需运营商审核」；名单在 config('sms.signature.no_carrier_review_providers')。
     * provider_key 为空时（未提交过）按配置的默认上游判断，避免草稿行显示成待审核。
     */
    public static function providerNeedsCarrierReview(string $providerKey): bool
    {
        $key = trim($providerKey) !== ''
            ? trim($providerKey)
            : trim((string) config('sms.signature.provider', 'mcloud'));

        $exempt = (array) config('sms.signature.no_carrier_review_providers', ['mcloud']);

        return ! in_array($key, array_map('strval', $exempt), true);
    }

    /**
     * 列表/详情实际展示的「运营商审核」文案。
     */
    public static function providerReviewLabel(string $providerKey, string $status): string
    {
        return self::providerNeedsCarrierReview($providerKey)
            ? self::providerStatusLabel($status)
            : '无需运营商审核';
    }

    /**
     * 归一化签名名：去掉【】〖〗、首尾与中间空白。
     *
     * 参考文档的 signature 参数「不带〖〗也可以」，所以平台侧必须把三种写法
     * 收敛成同一条记录，否则同一个人会建出三条签名、发送时匹配不到。
     */
    public static function normalizeName(string $name): string
    {
        $normalized = str_replace(['【', '】', '〖', '〗'], '', $name);
        $normalized = preg_replace('/\s+/u', '', $normalized) ?? '';

        return mb_substr(trim($normalized), 0, 64);
    }

    /**
     * 是否可用于发送。
     *
     * 三个条件缺一不可：本地已通过、上游标识（ID 或文案）非空、
     * 上游结论不是待审/驳回/删除/提交失败。最后一条防止「平台先放行」时
     * 把一条上游还没通过的签名放进可用集合（发送时只会拿到上游原始错误）。
     */
    public function isSendable(): bool
    {
        $hasUpstreamSign = trim((string) $this->provider_sign_id) !== ''
            || trim((string) $this->provider_sign_name) !== '';

        $upstreamBlocked = in_array((string) $this->provider_status, [
            self::PROVIDER_STATUS_PENDING,
            self::PROVIDER_STATUS_FAILED,
            self::PROVIDER_STATUS_REJECTED,
            self::PROVIDER_STATUS_DELETED,
        ], true);

        return $this->status === self::STATUS_APPROVED && $hasUpstreamSign && ! $upstreamBlocked;
    }

    /**
     * 是否已提交上游且仍在等结论（同步任务与「刷新状态」按钮的筛选口径）。
     */
    public function awaitsUpstreamReview(): bool
    {
        return in_array((string) $this->provider_status, [
            self::PROVIDER_STATUS_PENDING,
            self::PROVIDER_STATUS_FAILED,
        ], true);
    }
}
