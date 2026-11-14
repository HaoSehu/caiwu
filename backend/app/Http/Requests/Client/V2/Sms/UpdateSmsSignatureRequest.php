<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Models\SmsSignature;
use Illuminate\Validation\Rule;

/**
 * 修改短信签名。
 *
 * 全部字段 sometimes：未提交的键不写回。改名或改通道/类型会把状态打回 pending（服务层做），
 * 这一点在接口文档里必须写明，否则用户不理解「改个名字为什么又要审核」。
 */
class UpdateSmsSignatureRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['sometimes', 'required', 'string', 'max:64'],
            'channel_type' => ['sometimes', 'required', 'string', Rule::in([
                SmsSignature::CHANNEL_PERSONAL,
                SmsSignature::CHANNEL_ENTERPRISE,
            ])],
            'sign_type' => ['sometimes', 'required', 'string', Rule::in([
                SmsSignature::SIGN_TYPE_APP,
                SmsSignature::SIGN_TYPE_WEBSITE,
                SmsSignature::SIGN_TYPE_OTHER,
            ])],
            'remark' => ['sometimes', 'string', 'min:2', 'max:255'],
            'is_default' => ['sometimes', 'boolean'],
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        return $this->validated();
    }
}
