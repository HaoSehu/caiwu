<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 驳回短信签名（原因必填）。
 */
class RejectSmsSignatureRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'reason' => ['required', 'string', 'min:2', 'max:500'],
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
        ];
    }

    public function reason(): string
    {
        return (string) $this->validated('reason');
    }
}
