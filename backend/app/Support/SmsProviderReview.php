<?php

declare(strict_types=1);

namespace App\Support;

/**
 * 运营商审核口径（签名与模板共用）。
 *
 * 为什么单独抽一层：签名（sms_signatures）与模板（sms_templates）都要展示同一套
 * 「运营商审核」状态，文案与「哪些上游不需要运营商审核」必须只有一份，
 * 否则两张列表对同一个上游给出不同结论，客服没法解释。
 *
 * 状态字面量与插件返回的 sign.status / template.status 保持同一套英文枚举，
 * 中文只在展示层映射。
 */
final class SmsProviderReview
{
    /** 空串：尚未提交运营商。 */
    public const STATUS_NONE = '';

    /** 该上游不需要运营商审核（MC 云售卖代报备）。 */
    public const STATUS_NOT_REQUIRED = 'not_required';

    public const STATUS_PENDING = 'pending';

    public const STATUS_APPROVED = 'approved';

    public const STATUS_REJECTED = 'rejected';

    public const STATUS_DELETED = 'deleted';

    /** 提交运营商失败（网络/凭据/参数），与「运营商驳回」区分：前者可重试。 */
    public const STATUS_FAILED = 'failed';

    /**
     * 「运营商审核」状态文案。
     *
     * 统一叫「运营商审核」而不是「上游审核」：对租户而言只有两个审核方——
     * 平台（我们自己）与运营商（含代报备的上游），拆成多个名字只会让人来问客服。
     */
    public static function statusLabel(string $status): string
    {
        return [
            self::STATUS_NONE => '未提交运营商',
            self::STATUS_NOT_REQUIRED => '无需运营商审核',
            self::STATUS_PENDING => '运营商审核中',
            self::STATUS_APPROVED => '运营商审核通过',
            self::STATUS_REJECTED => '运营商驳回',
            self::STATUS_DELETED => '运营商已删除',
            self::STATUS_FAILED => '提交运营商失败',
        ][$status] ?? $status;
    }

    /**
     * 该上游是否需要走运营商审核。
     *
     * 名单在 config('sms.signature.no_carrier_review_providers')（默认 mcloud）：
     * MC 云（售卖）自己就是代报备方，运营商审核对它是空概念。
     * provider_key 为空（还没提审）时按默认上游判断，避免草稿行显示成待审核。
     */
    public static function needsCarrierReview(string $providerKey): bool
    {
        $key = trim($providerKey) !== ''
            ? trim($providerKey)
            : trim((string) config('sms.signature.provider', 'mcloud'));

        $exempt = (array) config('sms.signature.no_carrier_review_providers', ['mcloud']);

        return ! in_array($key, array_map('strval', $exempt), true);
    }

    /**
     * 列表/详情实际展示的「运营商审核」文案。
     */
    public static function reviewLabel(string $providerKey, string $status): string
    {
        return self::needsCarrierReview($providerKey)
            ? self::statusLabel($status)
            : self::statusLabel(self::STATUS_NOT_REQUIRED);
    }
}
