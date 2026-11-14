<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 管理端发放/补偿资源包（资金/资产类写口）。
 *
 * 必须带 reason：这是给客服与财务看的凭据，不允许「无原因加包」。
 * 条数上限 100 万：再高的量级应走正式采购流程而不是后台赠予。
 */
class GrantSmsPackageRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'count' => ['required', 'integer', 'min:1', 'max:1000000'],
            'valid_days' => ['required', 'integer', 'min:1', 'max:3650'],
            'remark' => ['required', 'string', 'min:2', 'max:255'],
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();

        return [
            'count' => (int) $validated['count'],
            'valid_days' => (int) $validated['valid_days'],
            'remark' => (string) $validated['remark'],
        ];
    }
}
