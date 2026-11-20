<?php

namespace App\Constants;

class FinanceLedgerEventType
{
    public const INVOICE_PAYMENT = 'invoice_payment';

    public const INVOICE_REFUND = 'invoice_refund';

    public const RECHARGE = 'recharge';

    public const MANUAL_RECHARGE = 'manual_recharge';

    public const MANUAL_DEDUCTION = 'manual_deduction';

    public const REFERRAL_CREDIT_CASH = 'referral_credit_cash';

    /** 推荐奖励冻结（referral_frozen 子域台账） */
    public const REFERRAL_REWARD_FROZEN = 'reward_frozen';

    /** 推荐奖励释放（referral_available 子域台账） */
    public const REFERRAL_REWARD_RELEASED = 'reward_released';

    /** 退款触发推荐奖励反转（referral_available 子域台账） */
    public const REFERRAL_REWARD_REVERSED = 'reward_reversed';

    /** 提现申请冻结（referral_pending_withdrawal 子域台账） */
    public const REFERRAL_WITHDRAW_APPLY = 'withdraw_apply';

    /** 提现审核通过（referral_withdrawn 子域台账） */
    public const REFERRAL_WITHDRAW_APPROVED = 'withdraw_approved';

    /** 提现驳回回退（referral_available 子域台账） */
    public const REFERRAL_WITHDRAW_REJECTED = 'withdraw_rejected';

    public const SYSTEM_ADJUSTMENT = 'system_adjustment';

    /** 管理员创建用户时写入的初始余额 */
    public const INITIAL_BALANCE = 'initial_balance';

    /** 实名认证费用扣款 */
    public const VERIFICATION_FEE = 'verification_fee';

    /**
     * 短信按量扣费（资源包不足时从余额扣的部分）。
     *
     * 与「购买资源包」区分：后者是 invoice_payment（预付）；本条只在发送结算时
     * 对超出资源包的条数按单价扣现金，source_type=sms_message / source_id=批次主键。
     */
    public const SMS_FEE = 'sms_fee';

    /**
     * 存量校准：财务内核切换/账本重建时，以账户余额为准补记历史差额（finance:rebuild）。
     * 补差为正向入账，文案与 shared/statusConfig.js 的 calibration 映射保持一致。
     */
    public const CALIBRATION = 'calibration';

    public const DIRECTION_IN = 'in';

    public const DIRECTION_OUT = 'out';

    public const CATEGORY_INVOICE = 'invoice';

    public const CATEGORY_BALANCE = 'balance';

    public const CATEGORY_REWARD = 'reward';

    public const CATEGORY_ADJUSTMENT = 'adjustment';

    public static function normalize(string $eventType): string
    {
        return match (trim($eventType)) {
            'consume' => self::INVOICE_PAYMENT,
            'refund' => self::INVOICE_REFUND,
            'admin_deduct', 'deduct' => self::MANUAL_DEDUCTION,
            'adjust' => self::SYSTEM_ADJUSTMENT,
            'recharge' => self::RECHARGE,
            'manual_recharge' => self::MANUAL_RECHARGE,
            'manual_deduction' => self::MANUAL_DEDUCTION,
            'invoice_payment' => self::INVOICE_PAYMENT,
            'invoice_refund' => self::INVOICE_REFUND,
            'referral_withdraw_approved', 'referral_credit_cash' => self::REFERRAL_CREDIT_CASH,
            self::REFERRAL_REWARD_FROZEN,
            self::REFERRAL_REWARD_RELEASED,
            self::REFERRAL_REWARD_REVERSED,
            self::REFERRAL_WITHDRAW_APPLY,
            self::REFERRAL_WITHDRAW_APPROVED,
            self::REFERRAL_WITHDRAW_REJECTED,
            self::CALIBRATION => trim($eventType),
            default => trim($eventType) !== '' ? trim($eventType) : self::SYSTEM_ADJUSTMENT,
        };
    }

    public static function label(string $eventType): string
    {
        return self::labels()[self::normalize($eventType)] ?? self::normalize($eventType);
    }

    public static function labels(): array
    {
        return [
            self::INVOICE_PAYMENT => '账单支付',
            self::INVOICE_REFUND => '账单退款',
            self::RECHARGE => '充值到账',
            self::MANUAL_RECHARGE => '手动充值',
            self::MANUAL_DEDUCTION => '手动扣款',
            self::REFERRAL_CREDIT_CASH => '奖励转余额',
            self::REFERRAL_REWARD_FROZEN => '奖励冻结',
            self::REFERRAL_REWARD_RELEASED => '奖励释放',
            self::REFERRAL_REWARD_REVERSED => '奖励反转',
            self::REFERRAL_WITHDRAW_APPLY => '提现申请',
            self::REFERRAL_WITHDRAW_APPROVED => '提现通过',
            self::REFERRAL_WITHDRAW_REJECTED => '提现驳回',
            self::SYSTEM_ADJUSTMENT => '系统调账',
            self::INITIAL_BALANCE => '开户初始余额',
            self::VERIFICATION_FEE => '实名认证费用',
            self::SMS_FEE => '短信费用',
            self::CALIBRATION => '存量校准',
        ];
    }

    public static function direction(string $eventType, float $amount = 0): string
    {
        $normalized = self::normalize($eventType);

        return match ($normalized) {
            self::INVOICE_PAYMENT, self::MANUAL_DEDUCTION, self::VERIFICATION_FEE, self::SMS_FEE => self::DIRECTION_OUT,
            self::INVOICE_REFUND, self::RECHARGE, self::MANUAL_RECHARGE, self::INITIAL_BALANCE, self::REFERRAL_CREDIT_CASH, self::CALIBRATION => self::DIRECTION_IN,
            default => $amount < 0 ? self::DIRECTION_OUT : self::DIRECTION_IN,
        };
    }

    public static function category(string $eventType): string
    {
        return match (self::normalize($eventType)) {
            self::INVOICE_PAYMENT, self::INVOICE_REFUND => self::CATEGORY_INVOICE,
            self::RECHARGE, self::MANUAL_RECHARGE, self::MANUAL_DEDUCTION, self::SYSTEM_ADJUSTMENT, self::INITIAL_BALANCE, self::VERIFICATION_FEE, self::SMS_FEE, self::CALIBRATION => self::CATEGORY_BALANCE,
            self::REFERRAL_CREDIT_CASH,
            self::REFERRAL_REWARD_FROZEN,
            self::REFERRAL_REWARD_RELEASED,
            self::REFERRAL_REWARD_REVERSED,
            self::REFERRAL_WITHDRAW_APPLY,
            self::REFERRAL_WITHDRAW_APPROVED,
            self::REFERRAL_WITHDRAW_REJECTED => self::CATEGORY_REWARD,
            default => self::CATEGORY_ADJUSTMENT,
        };
    }

    public static function allowedFilterValues(): array
    {
        return [
            self::INVOICE_PAYMENT,
            self::INVOICE_REFUND,
            self::RECHARGE,
            self::MANUAL_RECHARGE,
            self::MANUAL_DEDUCTION,
            self::REFERRAL_CREDIT_CASH,
            self::SYSTEM_ADJUSTMENT,
            self::VERIFICATION_FEE,
            self::SMS_FEE,
            self::CALIBRATION,
        ];
    }
}
