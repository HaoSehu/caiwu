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
 * 发送侧的可用集合 = status=approved AND user_id=本租户 AND provider_sign_id 非空。
 * 最后一条不能省：上游（stay33）只有签名查询、没有创建/提审 API，平台审核通过的
 * 签名必须由运营在上游后台建好后回填 provider_sign_id，否则发出去只会拿到上游原始错误。
 *
 * @property int $id
 * @property int $user_id
 * @property string $name
 * @property string $normalized_name
 * @property string $status
 * @property string $remark
 * @property string $reject_reason
 * @property string $provider_sign_id
 * @property string $provider_sign_name
 * @property bool $is_default
 * @property int $usage_count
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

    protected $fillable = [
        'user_id',
        'name',
        'normalized_name',
        'status',
        'remark',
        'reject_reason',
        'provider_sign_id',
        'provider_sign_name',
        'is_default',
        'usage_count',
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
     */
    public function isSendable(): bool
    {
        return $this->status === self::STATUS_APPROVED
            && trim((string) $this->provider_sign_id) !== '';
    }
}
