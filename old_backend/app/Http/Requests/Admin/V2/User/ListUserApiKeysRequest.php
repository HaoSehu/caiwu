<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\User;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 管理端查看某用户的 API 密钥列表。
 */
class ListUserApiKeysRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            ...$this->paginationRules(presence: 'sometimes'),
            'keyword' => ['sometimes', 'nullable', 'string', 'max:50'],
            'status' => ['sometimes', 'nullable', 'string', 'in:active,disabled,expired'],
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function filters(): array
    {
        $validated = $this->validated();

        return array_filter([
            'keyword' => $validated['keyword'] ?? null,
            'status' => $validated['status'] ?? null,
        ], static fn (mixed $value): bool => $value !== null && $value !== '');
    }
}
