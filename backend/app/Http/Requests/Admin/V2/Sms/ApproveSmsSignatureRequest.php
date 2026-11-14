<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 签名审核通过。
 *
 * provider_sign_id 必填：上游（stay33）没有创建签名的 API，
 * 平台审核通过时必须由运营先在短信平台后台建好并回填 ID，
 * 否则「已通过」的签名在发送时会被拦（SmsSignature::isSendable 要求非空）。
 */
class ApproveSmsSignatureRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'provider_sign_id' => ['required', 'string', 'min:1', 'max:120'],
            'provider_sign_name' => ['sometimes', 'nullable', 'string', 'max:64'],
            'remark' => ['sometimes', 'nullable', 'string', 'max:255'],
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
            'provider_sign_id' => (string) $validated['provider_sign_id'],
            'provider_sign_name' => (string) ($validated['provider_sign_name'] ?? ''),
        ];
    }
}
