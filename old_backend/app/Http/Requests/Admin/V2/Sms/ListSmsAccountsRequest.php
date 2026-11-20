<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Http\Requests\Concerns\HasDateRangeFilter;

/**
 * 租户短信账户列表。
 *
 * has_package 用「是否还有可用资源包」而不是「是否买过」：
 * 运营关心的是「谁的余量快用完」，买过但已耗尽的租户不该出现在待关注列表里。
 */
class ListSmsAccountsRequest extends AdminFormRequest
{
    use HasDateRangeFilter;

    public function rules(): array
    {
        return [
            'keyword' => ['sometimes', 'nullable', 'string', 'max:100'],
            'payg_enabled' => ['sometimes', 'boolean'],
            'has_package' => ['sometimes', 'boolean'],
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
        return array_filter([
            'keyword' => $this->validated('keyword'),
            'payg_enabled' => $this->validated('payg_enabled'),
            'has_package' => $this->validated('has_package'),
        ], static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
