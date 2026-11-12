<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 通道新建/编辑。
 *
 * provider_key 必填是有意的：通道必须明确属于哪个售卖上游，
 * 留空会让发送时无法判断它从哪家进货，只能靠猜。
 * 具体可用性（插件是否安装/启用、是否声明短信发送能力）由控制器校验，
 * 这里只约束格式——否则「先建通道、后装插件」的运维顺序会被表单挡死。
 */
class SaveSmsChannelRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'code' => ['sometimes', 'required', 'string', 'max:32', 'alpha_dash'],
            'name' => ['required', 'string', 'max:64'],
            'provider_key' => ['required', 'string', 'max:64'],
            'provider_channel_id' => ['sometimes', 'integer', 'min:0'],
            'status' => ['sometimes', 'boolean'],
            'priority' => ['sometimes', 'integer', 'min:0', 'max:65535'],
            'weight' => ['sometimes', 'integer', 'min:1', 'max:65535'],
            'price_cents_per_segment' => ['sometimes', 'integer', 'min:0', 'max:100000'],
            'daily_cap' => ['sometimes', 'integer', 'min:0'],
            'per_page' => ['prohibited'],
            'pageSize' => ['prohibited'],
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
