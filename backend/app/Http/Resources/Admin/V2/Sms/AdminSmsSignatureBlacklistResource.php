<?php

declare(strict_types=1);

namespace App\Http\Resources\Admin\V2\Sms;

use App\Models\SmsSignatureBlacklist;
use Illuminate\Http\Request;
use Illuminate\Http\Resources\Json\JsonResource;

/**
 * 管理端签名黑名单列表项。
 *
 * `keyword` 返回的是归一化后的值（去括号与空白、英文小写），
 * 前端编辑时直接回填即可——重新归一化不会有二次变形。
 *
 * @property SmsSignatureBlacklist $resource
 */
class AdminSmsSignatureBlacklistResource extends JsonResource
{
    /**
     * @return array<string, mixed>
     */
    public function toArray(Request $request): array
    {
        /** @var SmsSignatureBlacklist $rule */
        $rule = $this->resource;

        return [
            'id' => (int) $rule->id,
            'keyword' => (string) $rule->keyword,
            'match_type' => (string) $rule->match_type,
            'match_type_label' => SmsSignatureBlacklist::matchTypeLabel((string) $rule->match_type),
            'reason' => (string) $rule->reason,
            'status' => (bool) $rule->status,
            'created_by' => $rule->created_by !== null ? (int) $rule->created_by : null,
            'created_at' => $rule->created_at?->format('Y-m-d H:i:s'),
            'updated_at' => $rule->updated_at?->format('Y-m-d H:i:s'),
        ];
    }
}
