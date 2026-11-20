<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 签名审核列表（跨租户）。
 */
class ListSmsSignaturesRequest extends AdminFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'status' => ['sometimes', 'string', Rule::in(['draft', 'pending', 'approved', 'rejected', 'offline'])],
            'user_id' => ['sometimes', 'integer', 'min:1'],
            'keyword' => ['sometimes', 'string', 'max:64'],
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
            'status',
            'user_id',
            'keyword',
            'start_date',
            'end_date',
        ]), static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
