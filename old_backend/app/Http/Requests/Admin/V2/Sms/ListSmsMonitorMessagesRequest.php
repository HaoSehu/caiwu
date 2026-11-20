<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;

/**
 * 管理端发送监控流水检索（跨租户）。
 *
 * 不按手机号搜：跨租户按号码检索等于「全平台号码库」，
 * 需要时走用户详情里的单租户维度，且要额外的隐私权限。
 */
class ListSmsMonitorMessagesRequest extends AdminFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'user_id' => ['sometimes', 'integer', 'min:1'],
            'status' => ['sometimes', 'string', 'in:pending,partial,success,failed,blocked,unknown'],
            'message_id' => ['sometimes', 'string', 'max:24'],
            'signature_id' => ['sometimes', 'integer', 'min:1'],
            ...$this->dateRangeRules(),
            ...$this->paginationRules(presence: 'sometimes'),
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        return array_filter($this->safe()->only([
            'user_id',
            'status',
            'message_id',
            'signature_id',
            'start_date',
            'end_date',
        ]), static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
