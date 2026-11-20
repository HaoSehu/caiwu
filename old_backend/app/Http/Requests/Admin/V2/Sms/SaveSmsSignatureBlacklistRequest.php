<?php

declare(strict_types=1);

namespace App\Http\Requests\Admin\V2\Sms;

use App\Http\Requests\Admin\V2\Common\AdminFormRequest;
use App\Models\SmsSignatureBlacklist;
use Illuminate\Validation\Rule;

/**
 * 签名黑名单规则的新建/编辑。
 *
 * 关键词归一化（去【】〖〗与空白、英文小写）在服务层做，这里只约束原始输入：
 * 太长的关键词没有实际意义（签名名本身就限 20 字），也给不了运营更多信息。
 *
 * `match_type` 用枚举校验而不是自由字符串：一旦存进没实现过的类型，
 * 匹配时会被当成「包含」走默认分支，等于悄悄放宽规则。
 */
class SaveSmsSignatureBlacklistRequest extends AdminFormRequest
{
    public function rules(): array
    {
        return [
            'keyword' => ['required', 'string', 'max:32'],
            'match_type' => ['required', 'string', Rule::in(array_keys(SmsSignatureBlacklist::matchTypes()))],
            'reason' => ['sometimes', 'nullable', 'string', 'max:255'],
            'status' => ['sometimes', 'boolean'],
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
