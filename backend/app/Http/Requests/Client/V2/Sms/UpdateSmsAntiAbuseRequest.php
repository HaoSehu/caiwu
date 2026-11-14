<?php

declare(strict_types=1);

namespace App\Http\Requests\Client\V2\Sms;

use App\Http\Requests\Client\V2\Common\ClientFormRequest;

/**
 * 写入防刷配置（**拦截型**）。
 *
 * 上限的取值范围必须能表达「不限制」（0），同时挡住明显误操作：
 * 间隔 > 24h 等于永久封号、账号日上限 > 100 万等于没限制，
 * 这两种不是配置错误而是手滑，直接 422 让用户看清。
 *
 * 关闭 enabled 只是不再拦截，不影响智能检查（那是另一个开关）。
 */
class UpdateSmsAntiAbuseRequest extends ClientFormRequest
{
    public function rules(): array
    {
        return [
            'enabled' => ['required', 'boolean'],
            'interval_seconds' => ['required', 'integer', 'min:0', 'max:86400'],
            'phone_hour_limit' => ['required', 'integer', 'min:0', 'max:1000'],
            'phone_day_limit' => ['required', 'integer', 'min:0', 'max:10000'],
            'account_day_limit' => ['required', 'integer', 'min:0', 'max:1000000'],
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
            'enabled' => (bool) $validated['enabled'],
            'interval_seconds' => (int) $validated['interval_seconds'],
            'phone_hour_limit' => (int) $validated['phone_hour_limit'],
            'phone_day_limit' => (int) $validated['phone_day_limit'],
            'account_day_limit' => (int) $validated['account_day_limit'],
        ];
    }
}
