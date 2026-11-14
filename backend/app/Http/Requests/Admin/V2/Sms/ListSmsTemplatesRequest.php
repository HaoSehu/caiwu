<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;
use Illuminate\Validation\Rule;

/**
 * 模板管理列表（跨租户 / 平台免审核模板）。
 *
 * scope=platform 时只列平台预置模板；默认 tenant 只列租户提交的。
 */
class ListSmsTemplatesRequest extends AdminFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'scope' => ['sometimes', 'string', Rule::in(['tenant', 'platform'])],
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
            'scope',
            'status',
            'user_id',
            'keyword',
            'start_date',
            'end_date',
        ]), static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
