<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Database\Eloquent\Relations\HasMany;
use Illuminate\Support\Carbon;
use Illuminate\Support\Str;

/**
 * 短信发送批次（一次请求一条）。
 *
 * 这是商品化短信的唯一流水真源：概览、发送记录、智能检查、防刷命中统计、
 * 管理端监控全部读它（配 sms_message_recipients），只有发送结算事务写它。
 *
 * message_id 是平台自有编号（SMS+YYMMDD+8 位序列），与上游回执
 * provider_message_id 分开存：对账与幂等用平台号，排障时再看上游号。
 *
 * @property int $id
 * @property string $message_id
 * @property int $user_id
 * @property int|null $api_key_id
 * @property string $source
 * @property string $idempotency_key
 * @property string $request_hash
 * @property int|null $signature_id
 * @property string $signature_name_snapshot
 * @property int|null $channel_id
 * @property string $channel_name_snapshot
 * @property string $provider_message_id
 * @property int|null $template_id
 * @property string $template_code
 * @property string $content_rendered
 * @property array<string, mixed>|null $request_snapshot_json
 * @property int $total_count
 * @property int $success_count
 * @property int $failed_count
 * @property int $blocked_count
 * @property int $consumed_count
 * @property int $billable_count
 * @property int $package_consumed
 * @property int $unit_price_cents
 * @property int $balance_cost_cents
 * @property string $status
 * @property string $settlement_status
 * @property int $error_code
 * @property string $error_message
 * @property string $ip_address
 * @property string $trace_id
 * @property Carbon|null $finished_at
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsMessage extends Model
{
    public const STATUS_PENDING = 'pending';

    public const STATUS_PARTIAL = 'partial';

    public const STATUS_SUCCESS = 'success';

    public const STATUS_FAILED = 'failed';

    public const STATUS_BLOCKED = 'blocked';

    public const STATUS_UNKNOWN = 'unknown';

    public const SETTLEMENT_NONE = 'none';

    public const SETTLEMENT_SETTLED = 'settled';

    public const SETTLEMENT_RELEASED = 'released';

    public const SETTLEMENT_FAILED = 'failed';

    public const SOURCE_CONSOLE_TEST = 'console_test';

    public const SOURCE_OPEN_API = 'open_api';

    protected $fillable = [
        'message_id',
        'user_id',
        'api_key_id',
        'source',
        'idempotency_key',
        'request_hash',
        'signature_id',
        'signature_name_snapshot',
        'channel_id',
        'channel_name_snapshot',
        'provider_message_id',
        'template_id',
        'template_code',
        'content_rendered',
        'request_snapshot_json',
        'total_count',
        'success_count',
        'failed_count',
        'blocked_count',
        'consumed_count',
        'billable_count',
        'package_consumed',
        'unit_price_cents',
        'balance_cost_cents',
        'status',
        'settlement_status',
        'error_code',
        'error_message',
        'ip_address',
        'trace_id',
        'finished_at',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'api_key_id' => 'integer',
            'signature_id' => 'integer',
            'channel_id' => 'integer',
            'request_snapshot_json' => 'array',
            'total_count' => 'integer',
            'success_count' => 'integer',
            'failed_count' => 'integer',
            'blocked_count' => 'integer',
            'consumed_count' => 'integer',
            'billable_count' => 'integer',
            'package_consumed' => 'integer',
            'unit_price_cents' => 'integer',
            'balance_cost_cents' => 'integer',
            'error_code' => 'integer',
            'finished_at' => 'datetime',
        ];
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }

    public function recipients(): HasMany
    {
        return $this->hasMany(SmsMessageRecipient::class, 'batch_id');
    }

    public function signature(): BelongsTo
    {
        return $this->belongsTo(SmsSignature::class, 'signature_id');
    }

    /**
     * 生成对外批次号：SMS + YYMMDD + 6 位随机 + 2 位序号。
     *
     * 不用自增 id 的理由：自增会泄漏平台总发送量；这里只要唯一且可读即可，
     * 唯一性由 (message_id) 唯一索引兜底，冲突时调用方重试。
     */
    public static function generateMessageId(): string
    {
        return 'SMS'.now()->format('ymd').strtoupper(bin2hex(random_bytes(4)));
    }

    /**
     * 请求内容摘要：幂等键相同但内容不同时用于判 409。
     *
     * @param  array<string, mixed>  $payload
     */
    public static function hashRequest(array $payload): string
    {
        $normalized = $payload;
        ksort($normalized);

        return hash('sha256', (string) json_encode($normalized, JSON_UNESCAPED_UNICODE));
    }

    /**
     * 批次是否已终结（用于幂等重放与「处理中」判定）。
     */
    public function isFinalized(): bool
    {
        return in_array($this->status, [
            self::STATUS_SUCCESS,
            self::STATUS_PARTIAL,
            self::STATUS_FAILED,
            self::STATUS_BLOCKED,
            self::STATUS_UNKNOWN,
        ], true);
    }

    /**
     * 统计口径的对外摘要（开放 API 与在线测试共用）。
     *
     * @return array<string, mixed>
     */
    public function summaryPayload(): array
    {
        return [
            'message_id' => (string) $this->message_id,
            'status' => (string) $this->status,
            'total' => (int) $this->total_count,
            'success' => (int) $this->success_count,
            'failed' => (int) $this->failed_count,
            'blocked' => (int) $this->blocked_count,
            'consumed' => (int) $this->consumed_count,
            'billable_count' => (int) $this->billable_count,
            'package_consumed' => (int) $this->package_consumed,
            'balance_cost' => number_format(((int) $this->balance_cost_cents) / 100, 2, '.', ''),
            'balance_cost_cents' => (int) $this->balance_cost_cents,
            'unit_price_cents' => (int) $this->unit_price_cents,
        ];
    }

    /**
     * 台账备注用的批次描述（台账 remark 是给财务看的，必须能定位到批次）。
     */
    public function invoiceRemark(): string
    {
        return (string) $this->message_id;
    }

    /**
     * 把内部状态映射为开放 API 的 status 文案（与参考文档 accepted/partial/failed 对齐）。
     */
    public function apiStatus(): string
    {
        return match ($this->status) {
            self::STATUS_SUCCESS => 'accepted',
            self::STATUS_PARTIAL => 'partial',
            self::STATUS_BLOCKED => 'blocked',
            self::STATUS_UNKNOWN => 'unknown',
            self::STATUS_FAILED => 'failed',
            default => 'pending',
        };
    }

    protected static function booted(): void
    {
        static::creating(function (self $message): void {
            if (trim((string) $message->message_id) === '') {
                $message->message_id = self::generateMessageId();
            }

            if (trim((string) $message->trace_id) === '') {
                $message->trace_id = 'sms:'.Str::uuid();
            }
        });
    }
}
