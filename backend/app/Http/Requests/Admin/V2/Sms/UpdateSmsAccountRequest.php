<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;

/**
 * 调整租户短信账户：按量开关、计费状态、单价规则绑定。
 *
 * 全部 sometimes：运营可能只想改一项，不能要求把整行回传。
 * 单价规则绑定只接受「已存在的规则 id」，不在这里改价（改价是全局设置）。
 */
class UpdateSmsAccountRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'payg_enabled' => ['sometimes', 'boolean'],
            'billing_status' => ['sometimes', 'string', 'in:ok,insufficient'],
            'pricing_rule_id' => ['sometimes', 'nullable', 'integer', 'min:1'],
            'allow_channel_choice' => ['sometimes', 'boolean'],
            // null = 跟随平台开关（sms_template.client_submit_enabled）；true/false = 该租户强制开/关
            'allow_template_submit' => ['sometimes', 'nullable', 'boolean'],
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
