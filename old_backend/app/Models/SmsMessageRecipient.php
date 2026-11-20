<?php

declare(strict_types=1);

namespace App\Models;

use App\Casts\LegacyEncrypted;
use App\Support\PhoneMasker;
use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 号码级明细（一次批次 N 条）。
 *
 * 三列号码并存，各有唯一用途，不要互相替代：
 * - recipient：可逆加密，仅导出与合规查看（需 privacy.view_raw）；
 * - recipient_masked：落库时生成的掩码，列表/详情默认展示；
 * - recipient_hash：HMAC，所有筛选与防刷计数只走它（避免把全量号码建成可检索库）。
 *
 * status/blocked_by/reason_code 是「为什么失败/被拦」的唯一口径，
 * 发送记录详情、防刷命中记录、智能检查额度规则都读这里。
 *
 * @property int $id
 * @property int $batch_id
 * @property string $message_id
 * @property int $seq
 * @property string $recipient
 * @property string $recipient_masked
 * @property string $recipient_hash
 * @property string $status
 * @property string $blocked_by
 * @property string $reason_code
 * @property string $reason_text
 * @property string $provider_code
 * @property int $billable_count
 * @property Carbon|null $created_at
 */
class SmsMessageRecipient extends Model
{
    public const STATUS_PENDING = 'pending';

    public const STATUS_SUCCESS = 'success';

    public const STATUS_FAILED = 'failed';

    public const STATUS_BLOCKED = 'blocked';

    public const BLOCKED_BY_ANTI_ABUSE = 'anti_abuse';

    public const BLOCKED_BY_QUOTA = 'quota';

    public const BLOCKED_BY_PROVIDER = 'provider';

    /** 与号码无关的失败（参数/签名/模板错误），也走 failed */
    public const REASON_RECIPIENT_INVALID = 'recipient_invalid';

    public $timestamps = false;

    protected $fillable = [
        'batch_id',
        'message_id',
        'seq',
        'recipient',
        'recipient_masked',
        'recipient_hash',
        'status',
        'blocked_by',
        'reason_code',
        'reason_text',
        'provider_code',
        'billable_count',
        'created_at',
    ];

    protected function casts(): array
    {
        return [
            'batch_id' => 'integer',
            'seq' => 'integer',
            'recipient' => LegacyEncrypted::class,
            'billable_count' => 'integer',
            'created_at' => 'datetime',
        ];
    }

    protected static function booted(): void
    {
        static::creating(function (self $row): void {
            $plain = trim((string) $row->recipient);

            if ($plain === '') {
                return;
            }

            // 掩码与哈希在落库时一次算好：查询路径不需要再解密，也不依赖应用层函数
            if (trim((string) $row->recipient_masked) === '') {
                $row->recipient_masked = PhoneMasker::mask($plain);
            }

            if (trim((string) $row->recipient_hash) === '') {
                $row->recipient_hash = self::hashPhone($plain);
            }
        });
    }

    /**
     * 号码哈希：固定 HMAC（APP_KEY 派生），用于等值筛选与防刷计数。
     *
     * 不用明文哈希：手机号空间只有 ~10^10，裸 SHA256 可被彩虹表反查。
     *
     * 归一化必须先于哈希，否则同一个号码的 `+8613800138000`、`008613800138000`
     * 与 `13800138000` 会落进三个计数桶，防刷规则被绕过。归一规则与
     * `Stay33SmsClient::normalizePhone()` 保持一致（只剥大陆国家码），
     * 国际号码原样保留——本地改写会改变号码语义。
     */
    public static function hashPhone(string $phone): string
    {
        $compact = preg_replace('/[\s\-()]+/u', '', trim($phone)) ?? trim($phone);

        foreach (['+86', '0086', '86'] as $prefix) {
            if (! str_starts_with($compact, $prefix)) {
                continue;
            }

            $rest = substr($compact, strlen($prefix));
            if (preg_match('/^1[3-9]\d{9}$/', $rest) === 1) {
                $compact = $rest;
                break;
            }
        }

        return hash_hmac('sha256', $compact, (string) config('app.key'));
    }

    public function batch(): BelongsTo
    {
        return $this->belongsTo(SmsMessage::class, 'batch_id');
    }
}
