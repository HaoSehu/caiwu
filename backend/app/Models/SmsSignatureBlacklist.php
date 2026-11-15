<?php

declare(strict_types=1);

namespace App\Models;

use Illuminate\Database\Eloquent\Model;
use Illuminate\Support\Carbon;

/**
 * 短信签名黑名单规则。
 *
 * 关系：本表只描述「什么样的签名名不允许提交」，不绑定租户——
 * 黑名单是平台级风控口径，对所有租户一视同仁。
 *
 * 归一化必须与 {@see SmsSignature::normalizeName()} 同口径：
 * 签名名入库前就去掉了【】〖〗与空白，关键词若不一并归一化，
 * 「【银行】」这类规则永远命不中「银行」。
 *
 * @property int $id
 * @property string $keyword
 * @property string $match_type
 * @property string $reason
 * @property bool $status
 * @property int|null $created_by
 * @property Carbon|null $created_at
 * @property Carbon|null $updated_at
 */
class SmsSignatureBlacklist extends Model
{
    /** 包含字段型：签名名包含关键词即命中 */
    public const MATCH_CONTAINS = 'contains';

    /** 精准匹配型：签名名与关键词完全一致才命中 */
    public const MATCH_EXACT = 'exact';

    /**
     * @var list<string>
     */
    protected $fillable = [
        'keyword',
        'match_type',
        'reason',
        'status',
        'created_by',
    ];

    protected function casts(): array
    {
        return [
            'status' => 'boolean',
            'created_by' => 'integer',
        ];
    }

    /**
     * @return array<string, string>
     */
    public static function matchTypes(): array
    {
        return [
            self::MATCH_CONTAINS => '包含字段型',
            self::MATCH_EXACT => '精准匹配型',
        ];
    }

    public static function matchTypeLabel(string $type): string
    {
        return self::matchTypes()[$type] ?? $type;
    }

    /**
     * 关键词归一化：与签名名同口径（去【】〖〗与空白），并统一英文小写。
     *
     * 签名名匹配前也走同一函数，保证「【银行】」「银行 」「BANK」「bank」写法收敛。
     */
    public static function normalizeKeyword(string $keyword): string
    {
        $normalized = str_replace(['【', '】', '〖', '〗'], '', $keyword);
        $normalized = preg_replace('/\s+/u', '', $normalized) ?? '';

        return mb_strtolower(mb_substr(trim($normalized), 0, 64));
    }
}
