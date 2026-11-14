<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Models\SmsSignature;
use Illuminate\Validation\Rule;

/**
 * 创建短信签名。
 *
 * name 的 max:64 只是防脏数据；真正的长度校验（归一化后 2–20 字）在服务层，
 * 因为「归一化」要先去【】〖〗与空白，只有服务层知道那个规则。
 *
 * channel_type / sign_type 是上游报备必填项：缺了运营不知道该去哪个通道报备、
 * 按什么用途提交，只能回头追问租户。remark（前端叫「申请说明」）同理需要填写。
 */
class StoreSmsSignatureRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['required', 'string', 'max:64'],
            'channel_type' => ['required', 'string', Rule::in([
                SmsSignature::CHANNEL_PERSONAL,
                SmsSignature::CHANNEL_ENTERPRISE,
            ])],
            'sign_type' => ['required', 'string', Rule::in([
                SmsSignature::SIGN_TYPE_APP,
                SmsSignature::SIGN_TYPE_WEBSITE,
                SmsSignature::SIGN_TYPE_OTHER,
            ])],
            'remark' => ['required', 'string', 'min:2', 'max:255'],
            'submit_now' => ['sometimes', 'boolean'],
            'pageSize' => ['prohibited'],
            'per_page' => ['prohibited'],
        ];
    }

    /**
     * @return array<string, mixed>
     */
    public function payload(): array
    {
        $validated = $this->validated();

        return [
            'name' => (string) $validated['name'],
            'channel_type' => (string) $validated['channel_type'],
            'sign_type' => (string) $validated['sign_type'],
            'remark' => (string) $validated['remark'],
            'submit_now' => (bool) ($validated['submit_now'] ?? false),
        ];
    }
}
