<?php

declare(strict_types=1);

namespace App\Models;

use App\Support\SmsProviderReview;
use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 租户短信模板 / 平台免审核模板。
 *
 * 与签名（SmsSignature）同构的三条规矩：
 * 1. **改内容即重审**：模板正文变化会让运营商侧旧结论失效，必须回到 pending 并清空运营商回写；
 * 2. **approved 且运营商未拦截才可发送**：`isSendable()` 与签名同口径；
 * 3. **发送按主键 ID 引用**：不再维护一份租户自定义编码，避免多一层可改错的映射；
 *    平台通知短信的业务码仍走 `sms_messages.template_code`，两者不是同一个概念。
 *
 * 平台模板（user_id=0、is_platform=true）例外：免审核，创建即 approved，
 * 但只能由管理端维护，租户端只读。
 *
 * 注意与 `sms_provider_templates`（平台通知短信的运营商模板映射）区分：两者互不读写。
 *
 * @property int $id
 * @property int $user_id
 * @property bool $is_platform
 * @property string $name
 * @property string $scene
 * @property string $content
 * @property list<string>|null $variables_json
 * @property string $remark
 * @property string $status
 * @property string $reject_reason
 * @property string $provider_key
 * @property string $provider_template_id
 * @property string $provider_status
 * @property string $provider_status_text
 * @property string $provider_reason
 * @property Carbon|null $provider_submitted_at
 * @property Carbon|null $provider_synced_at
 * @property Carbon|null $submitted_at
 * @property int|null $reviewed_by
 * @property Carbon|null $reviewed_at
 * @property int $usage_count
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsTemplate extends Model
{
    public const STATUS_DRAFT = 'draft';

    public const STATUS_PENDING = 'pending';

    public const STATUS_APPROVED = 'approved';

    public const STATUS_REJECTED = 'rejected';

    public const STATUS_OFFLINE = 'offline';

    public const SCENE_VERIFY = 'verify';

    public const SCENE_NOTIFY = 'notify';

    public const SCENE_MARKETING = 'marketing';

    /** 平台模板的 user_id 固定为 0，全租户可见可用。 */
    public const PLATFORM_USER_ID = 0;

    /**
     * 模板 ID 的起始值：发送侧引用、展示给租户的就是这个数字。
     *
     * 从 100001 起而不是 1：避免与租户 ID / 消息 ID 混淆，也与平台通知模板编号同一观感。
     * 迁移 `2026_11_15_000005_set_sms_templates_id_start` 负责把自增起点抬到这里。
     */
    public const ID_START = 100001;

    protected $fillable = [
        'user_id',
        'is_platform',
        'name',
        'scene',
        'content',
        'variables_json',
        'remark',
        'status',
        'reject_reason',
        'provider_key',
        'provider_template_id',
        'provider_status',
        'provider_status_text',
        'provider_reason',
        'provider_submitted_at',
        'provider_synced_at',
        'submitted_at',
        'reviewed_by',
        'reviewed_at',
        'usage_count',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'is_platform' => 'boolean',
            'variables_json' => 'array',
            'reviewed_by' => 'integer',
            'usage_count' => 'integer',
            'provider_submitted_at' => 'datetime',
            'provider_synced_at' => 'datetime',
            'submitted_at' => 'datetime',
            'reviewed_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    public static function sceneLabel(string $scene): string
    {
        return [
            self::SCENE_VERIFY => '验证码',
            self::SCENE_NOTIFY => '通知',
            self::SCENE_MARKETING => '营销',
        ][$scene] ?? $scene;
    }

    public static function statusLabel(string $status): string
    {
        return [
            self::STATUS_DRAFT => '草稿',
            self::STATUS_PENDING => '审核中',
            self::STATUS_APPROVED => '已通过',
            self::STATUS_REJECTED => '已驳回',
            self::STATUS_OFFLINE => '已下线',
        ][$status] ?? $status;
    }

    public static function providerStatusLabel(string $status): string
    {
        return SmsProviderReview::statusLabel($status);
    }

    public static function providerReviewLabel(string $providerKey, string $status): string
    {
        return SmsProviderReview::reviewLabel($providerKey, $status);
    }

    /**
     * 解析正文变量：支持 `${name}` 与 `{name}` 两种写法（上游模板用前者，系统旧模板用后者）。
     *
     * @return list<string>
     */
    public static function extractVariables(string $content): array
    {
        preg_match_all('/\$?\{([A-Za-z_][A-Za-z0-9_]*)\}/', $content, $matches);

        $names = array_values(array_unique($matches[1]));
        sort($names);

        return $names;
    }

    /**
     * 渲染正文：把变量替换成传入值，未提供的保持原样（由调用方决定是否 fail-fast）。
     *
     * @param  array<string, mixed>  $variables
     */
    public static function render(string $content, array $variables): string
    {
        return (string) preg_replace_callback(
            '/\$?\{([A-Za-z_][A-Za-z0-9_]*)\}/',
            static function (array $match) use ($variables): string {
                $key = $match[1];

                if (! array_key_exists($key, $variables)) {
                    return $match[0];
                }

                $value = $variables[$key];

                return is_scalar($value) ? (string) $value : $match[0];
            },
            $content
        );
    }

    /**
     * 是否可用于发送。
     *
     * 与签名同口径：本地已通过 + 运营商没有拦截结论。
     * 平台模板免审核，只要求本地 approved。
     */
    public function isSendable(): bool
    {
        if ($this->status !== self::STATUS_APPROVED) {
            return false;
        }

        if ((bool) $this->is_platform) {
            return true;
        }

        return ! in_array((string) $this->provider_status, [
            SmsProviderReview::STATUS_PENDING,
            SmsProviderReview::STATUS_FAILED,
            SmsProviderReview::STATUS_REJECTED,
            SmsProviderReview::STATUS_DELETED,
        ], true);
    }

    /**
     * 平台模板不走运营商审核，管理端审核也不适用。
     */
    public function reviewRequired(): bool
    {
        return ! (bool) $this->is_platform;
    }
}
