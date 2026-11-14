<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;

/**
 * 审批请求。
 *
 * 编辑与发布分权：提交人写 release，审批人决定；未经审批的发布不能进 PUBLISHED。
 * payload_hash 记录提交内容指纹，审批后内容被改动即失配，必须重新提交。
 *
 * @property string $subject_type
 * @property int $subject_id
 * @property string $status
 */
class ApprovalRequest extends Model
{
    public const SUBJECT_RELEASE = 'product_release';

    public const SUBJECT_TEMPLATE = 'template';

    public const SUBJECT_PRODUCT = 'product';

    public const ACTION_PUBLISH = 'publish';

    public const ACTION_PRICE_CHANGE = 'price_change';

    public const ACTION_OFFLINE = 'offline';

    public const ACTION_TEMPLATE_CHANGE = 'template_change';

    public const STATUS_PENDING = 'pending';

    public const STATUS_APPROVED = 'approved';

    public const STATUS_REJECTED = 'rejected';

    public const STATUS_EXPIRED = 'expired';

    protected $table = 'approval_requests';

    protected $fillable = [
        'subject_type',
        'subject_id',
        'action',
        'risk_level',
        'payload_hash',
        'status',
        'requested_by',
        'decided_by',
        'reason',
        'decided_at',
    ];

    protected function casts(): array
    {
        return [
            'subject_id' => 'integer',
            'decided_at' => 'datetime',
        ];
    }

    public static function pendingFor(string $subjectType, int $subjectId, string $action): ?self
    {
        return static::query()
            ->where('subject_type', $subjectType)
            ->where('subject_id', $subjectId)
            ->where('action', $action)
            ->where('status', self::STATUS_PENDING)
            ->latest('id')
            ->first();
    }
}
