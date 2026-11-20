<?php

declare(strict_types=1);

namespace App\Http\Resources\Client\V2\Sms;

use App\Models\SmsMessageRecipient;
use App\Services\Sms\SmsQueryService;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 号码级明细项。
 *
 * 号码默认只回掩码：明文是个人敏感信息，只在「客户导出自己的数据」或
 * 管理端持 privacy.view_raw 时下发。布尔参数由调用方显式传入，
 * 不在这里读全局状态——Resource 不承载授权判断。
 *
 * @property SmsMessageRecipient $resource
 */
class SmsMessageRecipientResource extends JsonResource
{
    public function __construct(
        SmsMessageRecipient $resource,
        private readonly bool $allowPlainPhone = false,
    ) {
        parent::__construct($resource);
    }

    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        $row = $this->resource;

        return [
            'seq' => (int) $row->seq,
            'recipient' => SmsQueryService::displayPhone($row, $this->allowPlainPhone),
            'status' => (string) $row->status,
            'blocked_by' => (string) $row->blocked_by,
            'reason_code' => (string) $row->reason_code,
            'reason_text' => (string) $row->reason_text,
            'provider_code' => (string) $row->provider_code,
            'billable_count' => (int) $row->billable_count,
            'created_at' => $row->created_at?->format('Y-m-d H:i:s'),
        ];
    }
}
