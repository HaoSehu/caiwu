<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Models\SmsTemplate;
use Illuminate\Validation\Rule;

/**
 * 创建短信模板。
 *
 * 长度与编码规则的最终判定在服务层：编码要归一（小写、去掉非法字符）后才能判重，
 * 只有服务层知道那套规则。这里只做类型与枚举收敛，避免脏值进到状态机。
 */
class StoreSmsTemplateRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['required', 'string', 'max:64'],
            'scene' => ['required', 'string', Rule::in([
                SmsTemplate::SCENE_VERIFY,
                SmsTemplate::SCENE_NOTIFY,
                SmsTemplate::SCENE_MARKETING,
            ])],
            'content' => ['required', 'string', 'max:1000'],
            'remark' => ['nullable', 'string', 'max:255'],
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
            'scene' => (string) $validated['scene'],
            'content' => (string) $validated['content'],
            'remark' => (string) ($validated['remark'] ?? ''),
            'submit_now' => (bool) ($validated['submit_now'] ?? false),
        ];
    }
}
