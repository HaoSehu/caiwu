<?php

declare(strict_types=1);

namespace App\Models;

use App\Models\Concerns\HandlesProductSnapshot;
use App\Support\OrderInvoiceNoGenerator;
use App\Support\VersionedJson;
use Carbon\CarbonInterface;
use Illuminate\Database\Eloquent\Model;
use Illuminate\Database\Eloquent\Relations\BelongsTo;
use Illuminate\Database\Eloquent\Relations\HasMany;
use Illuminate\Database\Eloquent\Relations\HasOne;

/**
 * @property Service|null $service 关联服务（hasOne service）
 * @property string $display_product_name 展示用商品名（访问器，恒非空字符串）
 * @property float $member_discount_amount 会员等级×营销组折扣减免金额
 * @property array|null $member_discount_snapshot 会员折扣命中快照
 */
class Order extends Model
{
    use HandlesProductSnapshot;

    public const PROJECTION_TYPE_PROVISIONING = 'provisioning';

    protected $fillable = [
        'order_no',
        'projection_type',
        'user_id',
        'product_id',
        'product_spec_snapshot',
        'product_type_snapshot',
        'service_id',
        'type',
        'coupon_id',
        'user_coupon_id',
        'coupon_code',
        'amount',
        'currency',
        'discount',
        'member_discount_amount',
        'paid_amount',
        'billing_cycle',
        'quantity',
        'config_snapshot',
        'config_pricing_snapshot',
        'coupon_snapshot',
        'member_discount_snapshot',
        'service_snapshot',
        'status',
        'paid_at',
        'remark',
        'operator',
        'trace_id',
    ];

    protected function casts(): array
    {
        return [
            'coupon_id' => 'integer',
            'user_coupon_id' => 'integer',
            'amount' => 'decimal:2',
            'discount' => 'decimal:2',
            'member_discount_amount' => 'decimal:2',
            'paid_amount' => 'decimal:2',
            'refund_amount' => 'decimal:2',
            'quantity' => 'integer',
            'config_snapshot' => 'array',
            'config_pricing_snapshot' => 'array',
            // 下单时冻结的履约计划：必须按 array 读写。缺这个 cast 时 Eloquent 会把
            // PHP 数组直接交给 PDO 绑参（Array to string conversion），而 CheckoutService
            // 的冻结逻辑包了 catch，于是计划永远写不进去、ProvisionPlanBuilder::fromOrder
            // 永远返回 null，退化成「按当前商品重建上游参数」——正是该表要防的漂移。
            'provision_plan_json' => 'array',
            'coupon_snapshot' => 'array',
            'member_discount_snapshot' => 'array',
            'service_snapshot' => 'array',
            'paid_at' => 'datetime',
            'refunded_at' => 'datetime',
        ];
    }

    public function getProductTypeSnapshotAttribute(mixed $value): ?string
    {
        $resolved = trim((string) $value);
        if ($resolved !== '') {
            return $resolved;
        }

        $productType = trim((string) ($this->product?->product_type ?? ''));

        return $productType !== '' ? $productType : null;
    }

    public function getDisplayProductNameAttribute(): string
    {
        $resolved = trim((string) ($this->product_name_snapshot ?? ''));

        return $resolved !== '' ? $resolved : '未配置规格';
    }

    public function getConfigSnapshotAttribute(mixed $value): array
    {
        $decoded = VersionedJson::tradeSnapshot($value, 'order.config_snapshot');

        return $decoded ?? [];
    }

    public function getConfigPricingSnapshotAttribute(mixed $value): ?array
    {
        return VersionedJson::tradeSnapshot($value, 'order.config_pricing_snapshot');
    }

    public function getCouponSnapshotAttribute(mixed $value): ?array
    {
        return VersionedJson::tradeSnapshot($value, 'order.coupon_snapshot');
    }

    public function setConfigSnapshotAttribute(mixed $value): void
    {
        $this->attributes['config_snapshot'] = $this->encodeSnapshotArray(
            VersionedJson::tradeSnapshot($value, 'order.config_snapshot')
        );
    }

    public function setConfigPricingSnapshotAttribute(mixed $value): void
    {
        $this->attributes['config_pricing_snapshot'] = $this->encodeSnapshotArray(
            VersionedJson::tradeSnapshot($value, 'order.config_pricing_snapshot')
        );
    }

    public function setCouponSnapshotAttribute(mixed $value): void
    {
        $this->attributes['coupon_snapshot'] = $this->encodeSnapshotArray(
            VersionedJson::tradeSnapshot($value, 'order.coupon_snapshot')
        );
    }

    public function user(): BelongsTo
    {
        return $this->belongsTo(User::class);
    }

    public function product(): BelongsTo
    {
        return $this->belongsTo(Product::class);
    }

    public function coupon(): BelongsTo
    {
        return $this->belongsTo(Coupon::class);
    }

    public function service(): BelongsTo
    {
        return $this->belongsTo(Service::class);
    }

    /**
     * 关联的账单（Invoice-first 架构下，Invoice 是财务主体；Order 是开通投影）。
     *
     * 注意：在 CheckoutService 新路径中，Invoice 先于 Order 创建，
     * 访问此关联前请确认 Invoice 已与 Order 完成双向绑定。
     *
     * @return HasOne<Invoice, $this>
     */
    public function invoice(): HasOne
    {
        return $this->hasOne(Invoice::class);
    }

    public function payments(): HasMany
    {
        return $this->hasMany(Payment::class);
    }

    public function rechargeRecords(): HasMany
    {
        return $this->hasMany(RechargeRecord::class);
    }

    public static function generateOrderNo(?CarbonInterface $time = null, ?string $suffix = null): string
    {
        if ($suffix !== null) {
            return OrderInvoiceNoGenerator::buildOrderNo($time, $suffix);
        }

        return OrderInvoiceNoGenerator::generatePair($time)['order_no'];
    }

    private function encodeSnapshotArray(?array $value): ?string
    {
        return is_array($value)
            ? json_encode($value, JSON_UNESCAPED_UNICODE | JSON_UNESCAPED_SLASHES)
            : null;
    }
}
