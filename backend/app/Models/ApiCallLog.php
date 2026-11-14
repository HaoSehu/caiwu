<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Support\Carbon;

/**
 * 开放 API 调用记录。
 *
 * 只记请求元信息与业务码，不记请求体/query：开放 API 的 body 可能含实例密码，
 * query 也可能带敏感过滤条件。created_at 手动写入，无 updated_at。
 *
 * @property int $id
 * @property int $api_key_id
 * @property int $user_id
 * @property string $method
 * @property string $path
 * @property int $status
 * @property int $business_code
 * @property string $ip_address
 * @property int $duration_ms
 * @property string $request_id
 * @property Carbon $created_at
 * @property-read ApiKey|null $apiKey
 */
class ApiCallLog extends Model
{
    public $timestamps = false;

    protected $fillable = [
        'api_key_id',
        'user_id',
        'method',
        'path',
        'status',
        'business_code',
        'ip_address',
        'duration_ms',
        'request_id',
        'created_at',
    ];

    /**
     * @return array<string, mixed>
     */
    protected function casts(): array
    {
        return [
            'api_key_id' => 'integer',
            'user_id' => 'integer',
            'status' => 'integer',
            'business_code' => 'integer',
            'duration_ms' => 'integer',
            'created_at' => 'datetime',
        ];
    }

    public function apiKey(): BelongsTo
    {
        return $this->belongsTo(ApiKey::class, 'api_key_id');
    }
}
