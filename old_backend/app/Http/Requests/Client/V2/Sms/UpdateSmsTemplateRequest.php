<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;
use App\Models\SmsTemplate;
use Illuminate\Validation\Rule;

/**
 * 修改短信模板。
 *
 * 全部字段 sometimes：未提交的键不写回。改名称/正文/场景会让模板回到 pending（服务层做），
 * 因为运营商是按「名称 + 正文」审核的，内容一变旧结论就失效。
 */
class UpdateSmsTemplateRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'name' => ['sometimes', 'required', 'string', 'max:64'],
            'scene' => ['sometimes', 'required', 'string', Rule::in([
                SmsTemplate::SCENE_VERIFY,
                SmsTemplate::SCENE_NOTIFY,
                SmsTemplate::SCENE_MARKETING,
            ])],
            'content' => ['sometimes', 'required', 'string', 'max:1000'],
            'remark' => ['sometimes', 'nullable', 'string', 'max:255'],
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
