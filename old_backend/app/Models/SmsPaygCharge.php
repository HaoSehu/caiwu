<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 按量扣费账：一次批次一条。
 *
 * 只记「资源包抵扣之后从余额扣的那部分」；资源包内的扣减走 sms_pack_transactions，
 * 不重复写资金台账（预付非现金）。ledger_entry_id 指向 finance_ledger_entries，
 * 供财务侧对账与冲正定位。
 *
 * @property int $id
 * @property int $user_id
 * @property int $batch_id
 * @property string $message_id
 * @property int $quantity
 * @property int $unit_price_cents
 * @property int $amount_cents
 * @property string $status
 * @property int|null $ledger_entry_id
 * @property Carbon|null $created_at
 */
class SmsPaygCharge extends Model
{
    public const STATUS_CHARGED = 'charged';

    public const STATUS_REFUNDED = 'refunded';

    public const STATUS_WAIVED = 'waived';

    public const STATUS_FAILED = 'failed';

    public $timestamps = false;

    protected $fillable = [
        'user_id',
        'batch_id',
        'message_id',
        'quantity',
        'unit_price_cents',
        'amount_cents',
        'status',
        'ledger_entry_id',
        'created_at',
    ];

    protected function casts(): array
    {
        return [
            'user_id' => 'integer',
            'batch_id' => 'integer',
            'quantity' => 'integer',
            'unit_price_cents' => 'integer',
            'amount_cents' => 'integer',
            'ledger_entry_id' => 'integer',
            'created_at' => 'datetime',
        ];
    }

    public function batch(): BelongsTo
    {
        return $this->belongsTo(SmsMessage::class, 'batch_id');
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class, 'user_id');
    }
}
