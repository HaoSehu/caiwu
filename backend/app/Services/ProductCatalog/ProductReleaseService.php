<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog;

use App\Exceptions\BusinessException;
use App\Models\ApprovalRequest;
use App\Models\CatalogAttributeSchema;
use App\Models\Product;
use App\Models\ProductRelease;
use App\Models\ReleaseEvent;
use App\Models\ReleaseRollout;
use Illuminate\Support\Facades\Cache;
use Illuminate\Support\Facades\DB;

/**
 * 商品发布服务：不可变发布包 + 审批 + 灰度 + 回滚的唯一写入口。
 *
 * 边界（必须写死，否则运营会绕过）：
 * - 已发布版本不可原地修改；任何编辑都生成新版本；
 * - 未经审批（APPROVED/SCHEDULED）不能进 PUBLISHED；
 * - 回滚 = 把 active_release_id 指回上一版，并新建一条 SUPERSEDED 记录，不删历史；
 * - 发布/审批/回滚全部写 release_events，不进 activity_logs。
 *
 * 回滚的边界：只对页面、模板、Schema、展示与未执行规则有效；
 * 已下单订单与已开通实例走自身快照（provision_plan_json），不随回滚改变。
 */
class ProductReleaseService
{
    public function __construct(
        private readonly ProductTypeResolver $typeResolver,
        private readonly ReleaseResolver $releaseResolver,
    ) {}

    /**
     * 以商品当前行生成一条不可变发布包并切为活动指针。
     *
     * 用于「保存商品」路径：编辑即发布（地基期），后续接入审批时改为生成 DRAFT。
     */
    public function snapshotFromProduct(Product $product, int $actorId, string $actorName, string $reason = 'save'): ProductRelease
    {
        return DB::transaction(function () use ($product, $actorId, $actorName, $reason): ProductRelease {
            $product->refresh();

            $manifest = $this->buildManifest($product);
            $checksum = hash('sha256', json_encode($manifest, JSON_UNESCAPED_UNICODE));
            $version = ((int) ProductRelease::query()->where('product_id', $product->id)->max('version')) + 1;

            $release = ProductRelease::query()->create([
                'product_id' => $product->id,
                'version' => $version,
                'manifest_json' => $manifest,
                'checksum' => $checksum,
                'status' => ProductRelease::STATUS_PUBLISHED,
                'requested_by' => $actorId > 0 ? $actorId : null,
                'approved_by' => $actorId > 0 ? $actorId : null,
                'published_at' => now(),
                'reason' => $reason,
            ]);

            // 上一版标记为被替代，不删除
            ProductRelease::query()
                ->where('product_id', $product->id)
                ->where('id', '<>', $release->id)
                ->where('status', ProductRelease::STATUS_PUBLISHED)
                ->update([
                    'status' => ProductRelease::STATUS_SUPERSEDED,
                    'superseded_by' => $release->id,
                    'updated_at' => now(),
                ]);

            $previousActive = (int) ($product->active_release_id ?? 0);

            $product->forceFill(['active_release_id' => $release->id])->save();

            ReleaseEvent::record(
                ReleaseEvent::EVENT_PUBLISHED,
                (int) $release->id,
                (int) $product->id,
                $actorId,
                $actorName,
                ['previous_release_id' => $previousActive ?: null],
                ['release_id' => (int) $release->id, 'version' => $version, 'checksum' => $checksum],
                $reason
            );

            $this->releaseResolver->flush((int) $release->id);

            return $release;
        });
    }

    /**
     * 提交审批：把发布包从 DRAFT 推到 REVIEWING，并建一条待审请求。
     */
    public function submitForReview(ProductRelease $release, int $actorId, string $actorName, string $reason = ''): ApprovalRequest
    {
        return DB::transaction(function () use ($release, $actorId, $actorName, $reason): ApprovalRequest {
            throw_if($release->status !== ProductRelease::STATUS_DRAFT, new BusinessException('只有草稿版本可以提交审核'));

            $release->forceFill([
                'status' => ProductRelease::STATUS_REVIEWING,
                'requested_by' => $actorId > 0 ? $actorId : null,
                'reason' => $reason,
            ])->save();

            $risk = $this->riskLevel($release);

            $approval = ApprovalRequest::query()->create([
                'subject_type' => ApprovalRequest::SUBJECT_RELEASE,
                'subject_id' => (int) $release->id,
                'action' => ApprovalRequest::ACTION_PUBLISH,
                'risk_level' => $risk,
                'payload_hash' => (string) $release->checksum,
                'status' => ApprovalRequest::STATUS_PENDING,
                'requested_by' => $actorId > 0 ? $actorId : null,
                'reason' => $reason,
            ]);

            ReleaseEvent::record(
                ReleaseEvent::EVENT_SUBMITTED,
                (int) $release->id,
                (int) $release->product_id,
                $actorId,
                $actorName,
                null,
                ['approval_id' => (int) $approval->id, 'risk_level' => $risk],
                $reason
            );

            return $approval;
        });
    }

    /**
     * 审批通过：允许发布（或直接发布）。
     */
    public function approve(ApprovalRequest $approval, int $actorId, string $actorName, string $reason = ''): void
    {
        DB::transaction(function () use ($approval, $actorId, $actorName, $reason): void {
            throw_if($approval->status !== ApprovalRequest::STATUS_PENDING, new BusinessException('该审批已处理'));

            $release = ProductRelease::query()->find((int) $approval->subject_id);

            throw_if(! $release, new BusinessException('发布包不存在'));

            // 审批内容必须仍是提交时那份，防止「先审轻量改动、后追加价格」
            throw_if(
                (string) $release->checksum !== (string) $approval->payload_hash,
                new BusinessException('发布内容在提交后已变更，请重新提交审核')
            );

            // 禁止自审：中/高风险都要求审批人与提交人不同。
            // 原实现只对 high 抛错，medium 走了同一个 if 却什么都不做——等于放行自审。
            if (in_array($approval->risk_level, ['medium', 'high'], true) && $actorId > 0 && $actorId === (int) $approval->requested_by) {
                throw new BusinessException(
                    $approval->risk_level === 'high'
                        ? '高风险发布不允许提交人自审'
                        : '中风险发布不允许提交人自审，请由他人审批'
                );
            }

            $approval->forceFill([
                'status' => ApprovalRequest::STATUS_APPROVED,
                'decided_by' => $actorId > 0 ? $actorId : null,
                'decided_at' => now(),
                'reason' => $reason !== '' ? $reason : $approval->reason,
            ])->save();

            $release->forceFill([
                'status' => ProductRelease::STATUS_APPROVED,
                'approved_by' => $actorId > 0 ? $actorId : null,
            ])->save();

            ReleaseEvent::record(
                ReleaseEvent::EVENT_APPROVED,
                (int) $release->id,
                (int) $release->product_id,
                $actorId,
                $actorName,
                null,
                ['approval_id' => (int) $approval->id],
                $reason
            );
        });
    }

    public function reject(ApprovalRequest $approval, int $actorId, string $actorName, string $reason): void
    {
        DB::transaction(function () use ($approval, $actorId, $actorName, $reason): void {
            throw_if($approval->status !== ApprovalRequest::STATUS_PENDING, new BusinessException('该审批已处理'));

            $approval->forceFill([
                'status' => ApprovalRequest::STATUS_REJECTED,
                'decided_by' => $actorId > 0 ? $actorId : null,
                'decided_at' => now(),
                'reason' => $reason,
            ])->save();

            $release = ProductRelease::query()->find((int) $approval->subject_id);

            if ($release !== null) {
                $release->forceFill(['status' => ProductRelease::STATUS_DRAFT])->save();

                ReleaseEvent::record(
                    ReleaseEvent::EVENT_REJECTED,
                    (int) $release->id,
                    (int) $release->product_id,
                    $actorId,
                    $actorName,
                    null,
                    ['approval_id' => (int) $approval->id],
                    $reason
                );
            }
        });
    }

    /**
     * 发布已审批版本：切活动指针。
     */
    public function publish(ProductRelease $release, int $actorId, string $actorName, string $reason = ''): ProductRelease
    {
        return DB::transaction(function () use ($release, $actorId, $actorName, $reason): ProductRelease {
            throw_if(
                ! in_array($release->status, [ProductRelease::STATUS_APPROVED, ProductRelease::STATUS_SCHEDULED], true),
                new BusinessException('只有已审批版本可以发布')
            );

            $product = Product::query()->find((int) $release->product_id);
            throw_if(! $product, new BusinessException('商品不存在'));

            $previous = (int) ($product->active_release_id ?? 0);

            ProductRelease::query()
                ->where('product_id', $product->id)
                ->where('id', '<>', $release->id)
                ->where('status', ProductRelease::STATUS_PUBLISHED)
                ->update([
                    'status' => ProductRelease::STATUS_SUPERSEDED,
                    'superseded_by' => $release->id,
                    'updated_at' => now(),
                ]);

            $release->forceFill([
                'status' => ProductRelease::STATUS_PUBLISHED,
                'published_at' => now(),
            ])->save();

            $product->forceFill(['active_release_id' => $release->id])->save();

            ReleaseEvent::record(
                ReleaseEvent::EVENT_PUBLISHED,
                (int) $release->id,
                (int) $product->id,
                $actorId,
                $actorName,
                ['previous_release_id' => $previous ?: null],
                ['release_id' => (int) $release->id, 'version' => (int) $release->version],
                $reason
            );

            $this->releaseResolver->flush((int) $release->id);

            return $release;
        });
    }

    /**
     * 回滚：把活动指针切回指定历史版本，记录事件并让当前版本变为 SUPERSEDED。
     *
     * 只回滚配置与页面；已下单订单与已开通实例不受影响。
     */
    public function rollback(Product $product, int $targetReleaseId, int $actorId, string $actorName, string $reason): ProductRelease
    {
        return DB::transaction(function () use ($product, $targetReleaseId, $actorId, $actorName, $reason): ProductRelease {
            $target = ProductRelease::query()
                ->where('product_id', $product->id)
                ->find($targetReleaseId);

            throw_if(! $target, new BusinessException('目标发布包不存在或不属于该商品'));

            $current = (int) ($product->active_release_id ?? 0);

            throw_if($current === (int) $target->id, new BusinessException('目标版本已是当前版本'));

            ProductRelease::query()
                ->where('product_id', $product->id)
                ->where('id', '<>', $target->id)
                ->where('status', ProductRelease::STATUS_PUBLISHED)
                ->update([
                    'status' => ProductRelease::STATUS_SUPERSEDED,
                    'superseded_by' => $target->id,
                    'updated_at' => now(),
                ]);

            $target->forceFill([
                'status' => ProductRelease::STATUS_PUBLISHED,
                'published_at' => now(),
            ])->save();

            $product->forceFill(['active_release_id' => $target->id])->save();

            ReleaseEvent::record(
                ReleaseEvent::EVENT_ROLLED_BACK,
                (int) $target->id,
                (int) $product->id,
                $actorId,
                $actorName,
                ['previous_release_id' => $current ?: null],
                ['release_id' => (int) $target->id, 'version' => (int) $target->version],
                $reason
            );

            $this->releaseResolver->flush((int) $target->id);

            return $target;
        });
    }

    /**
     * 配置灰度：替换该发布包的定向规则。
     *
     * @param  array<string, mixed>  $payload
     */
    public function setRollout(ProductRelease $release, array $payload, int $actorId, string $actorName): ReleaseRollout
    {
        return DB::transaction(function () use ($release, $payload, $actorId, $actorName): ReleaseRollout {
            throw_if(
                ! in_array($release->status, ProductRelease::PUBLISHED_STATUSES, true),
                new BusinessException('只有已发布或排期中的版本可以配置灰度')
            );

            $scopeType = trim((string) ($payload['scope_type'] ?? ''));
            $scopeType = $scopeType === '' ? ReleaseRollout::SCOPE_ALL : $scopeType;

            throw_if(
                ! in_array($scopeType, [ReleaseRollout::SCOPE_ALL, ReleaseRollout::SCOPE_USER, ReleaseRollout::SCOPE_SEGMENT, ReleaseRollout::SCOPE_PERCENT], true),
                new BusinessException('灰度范围类型非法')
            );

            $percentage = (int) ($payload['percentage'] ?? 100);
            $percentage = max(0, min(100, $percentage));

            // 同一发布包同时只保留一条启用规则，避免多条百分比规则叠加产生不可解释的命中
            ReleaseRollout::query()->where('release_id', $release->id)->delete();

            $rollout = ReleaseRollout::query()->create([
                'release_id' => $release->id,
                'scope_type' => $scopeType,
                'scope_value' => $payload['scope_value'] ?? null,
                'percentage' => $percentage,
                'starts_at' => $payload['starts_at'] ?? null,
                'ends_at' => $payload['ends_at'] ?? null,
                'is_enabled' => true,
            ]);

            ReleaseEvent::record(
                ReleaseEvent::EVENT_ROLLOUT_CHANGED,
                (int) $release->id,
                (int) $release->product_id,
                $actorId,
                $actorName,
                null,
                ['rollout_id' => (int) $rollout->id, 'scope_type' => $scopeType, 'percentage' => $percentage],
                ''
            );

            Cache::forget('catalog:rollouts:'.$release->product_id);

            return $rollout;
        });
    }

    /**
     * 冻结清单：发布包的唯一内容定义。字段一旦增加，必须在这里显式加，避免「顺手带出」内部字段。
     *
     * @return array<string, mixed>
     */
    public function buildManifest(Product $product): array
    {
        $productType = $this->typeResolver->resolveForProduct($product);

        return [
            'schema_version' => 1,
            'product_id' => (int) $product->id,
            'name' => (string) ($product->name ?? ''),
            'custom_display_name' => $product->custom_display_name,
            'product_type' => $productType,
            'purchase_template_key' => $this->typeResolver->resolvePurchaseTemplateKey($product),
            'console_template_key' => $this->typeResolver->resolveConsoleTemplateKey($product),
            'billing_mode' => $this->typeResolver->billingMode($productType),
            'fulfillment_mode' => $this->typeResolver->fulfillmentMode($productType),
            'capabilities' => $this->typeResolver->capabilities($productType),
            'pricing' => (array) ($product->pricing ?? []),
            'setup_fee' => (float) ($product->setup_fee ?? 0),
            'config_options' => (array) ($product->config_options ?? []),
            'purchase_requires' => (array) ($product->purchase_requires ?? []),
            'stock' => (int) ($product->stock ?? -1),
            'auto_setup' => (int) ($product->auto_setup ?? 0),
            'product_group_id' => (int) ($product->product_group_id ?? 0),
            'attribute_schema' => $this->activeAttributeSchema($productType),
        ];
    }

    /**
     * @return array{version: int, schema: array}|null
     */
    private function activeAttributeSchema(string $productType): ?array
    {
        $schema = CatalogAttributeSchema::activeFor($productType);

        if ($schema === null) {
            return null;
        }

        return [
            'version' => (int) $schema->version,
            'schema' => (array) $schema->schema_json,
        ];
    }

    /**
     * 价格、履约、权限变更视为高风险；纯展示变更低风险。
     */
    private function riskLevel(ProductRelease $release): string
    {
        $manifest = (array) ($release->manifest_json ?? []);
        $previous = ProductRelease::query()
            ->where('product_id', $release->product_id)
            ->where('id', '<>', $release->id)
            ->orderByDesc('version')
            ->first();

        if ($previous === null) {
            return 'high';
        }

        $previousManifest = (array) ($previous->manifest_json ?? []);

        $highRiskKeys = ['pricing', 'setup_fee', 'purchase_requires', 'auto_setup', 'fulfillment_mode', 'capabilities'];

        foreach ($highRiskKeys as $key) {
            if (json_encode($manifest[$key] ?? null) !== json_encode($previousManifest[$key] ?? null)) {
                return 'high';
            }
        }

        $mediumRiskKeys = ['purchase_template_key', 'console_template_key', 'config_options', 'attribute_schema'];

        foreach ($mediumRiskKeys as $key) {
            if (json_encode($manifest[$key] ?? null) !== json_encode($previousManifest[$key] ?? null)) {
                return 'medium';
            }
        }

        return 'low';
    }
}
