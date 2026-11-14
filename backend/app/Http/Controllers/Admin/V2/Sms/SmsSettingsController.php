<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Admin\V2\Sms\UpdateSmsPricingRequest;
use App\Http\Requests\Admin\V2\Sms\UpdateSmsSmartCheckSettingsRequest;
use App\Http\Resources\Client\V2\Sms\SmsAnomalyEventResource;
use App\Http\Resources\Client\V2\Sms\SmsPackageCatalogResource;
use App\Models\Setting;
use App\Models\SmsAnomalyEvent;
use App\Models\SmsPackageSku;
use App\Models\SmsPricingRule;
use App\Models\SmsResourcePack;
use App\Services\Sms\SmsAnomalyService;
use App\Services\Sms\SmsTemplateService;
use App\Services\System\OperationLogService;
use App\Services\System\SettingService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;
use Illuminate\Support\Facades\DB;

/**
 * 管理端短信全局配置：智能检查默认阈值与观察期、按量单价与阶梯。
 *
 * 全局设置存 settings 分组（`sms_smart_check` / `sms_pricing`），不放新表：
 * 这两组是「少量键值的平台配置」，用 settings 能与其它平台配置共用
 * 缓存失效、审计与权限口径；新表反而要再写一套读写。
 */
class SmsSettingsController extends Controller
{
    private const GROUP_SMART_CHECK = 'sms_smart_check';

    public function __construct(
        private readonly SettingService $settings,
        private readonly OperationLogService $operationLogs,
        private readonly SmsTemplateService $templates,
    ) {}

    /**
     * 读取智能检查全局配置：默认阈值 + 观察期天数 + 告警冷却。
     */
    public function smartCheck(): JsonResponse
    {
        $stored = $this->decodeRules(
            Setting::getValue(self::GROUP_SMART_CHECK, 'rules', '')
        );
        $observationDays = (int) Setting::getValue(
            self::GROUP_SMART_CHECK,
            'observation_days',
            (int) config('sms.smart_check.observation_days', 7),
        );

        $rules = [];
        foreach (SmsAnomalyEvent::ruleLabels() as $code => $label) {
            $rules[] = [
                'code' => $code,
                'label' => $label,
                'threshold' => (int) ($stored[$code]['threshold'] ?? SmsAnomalyService::DEFAULT_RULES[$code]['threshold'] ?? 1),
                'multiplier' => (int) ($stored[$code]['multiplier'] ?? SmsAnomalyService::DEFAULT_RULES[$code]['multiplier'] ?? 0),
            ];
        }

        return $this->success([
            'observation_days' => $observationDays,
            'cooldown_hours' => (int) Setting::getValue(self::GROUP_SMART_CHECK, 'cooldown_hours', 24),
            'rules' => $rules,
            'email_template_code' => (string) config('sms.smart_check.email_template_code', ''),
            // 明确写清楚：这是告警配置，不是拦截配置
            'description' => '这里的阈值只影响「是否发提醒」，不会拦截任何发送。',
        ]);
    }

    /**
     * 写入智能检查全局配置。
     *
     * 观察期改动**不追溯**已开通租户：他们的 observation_until 在开通时已固化。
     */
    public function updateSmartCheck(UpdateSmsSmartCheckSettingsRequest $request): JsonResponse
    {
        $payload = $request->payload();
        $before = $this->decodeRules(Setting::getValue(self::GROUP_SMART_CHECK, 'rules', ''));

        $rules = [];
        foreach ($payload['rules'] as $code => $config) {
            $code = trim((string) $code);
            if ($code === '' || ! is_array($config)) {
                continue;
            }

            $rules[$code] = [
                'threshold' => max(1, (int) ($config['threshold'] ?? 1)),
                'multiplier' => max(0, (int) ($config['multiplier'] ?? 0)),
            ];
        }

        $this->settings->saveGroupSettings(self::GROUP_SMART_CHECK, [
            // settings.item_value 是文本列，复合配置必须以 JSON 字符串存储；
            // 直接传数组会触发 "Array to string conversion" 并落库失败。
            'rules' => json_encode($rules, JSON_UNESCAPED_UNICODE),
            'observation_days' => $payload['observation_days'],
            'cooldown_hours' => $payload['cooldown_hours'],
        ]);

        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: 'sms.settings.smart_check.update',
            module: 'sms_settings',
            targetId: null,
            detail: ['before' => $before, 'after' => $rules, 'observation_days' => $payload['observation_days']],
            ipAddress: (string) $request->ip(),
        );

        return $this->smartCheck();
    }

    /**
     * 读取「用户模板提交」开关。
     *
     * 关着时租户端不能新建/提审模板（已有模板的发送不受影响）；
     * 单个租户可在短信账户页用 allow_template_submit 覆盖。
     */
    public function templateSubmit(): JsonResponse
    {
        return $this->success([
            'enabled' => $this->templates->platformSubmitEnabled(),
            'description' => '关闭后租户无法新建或提交模板，只能在平台提供的免审核模板中选择；已通过的模板仍可继续发送。',
            'overridable' => true,
        ]);
    }

    public function updateTemplateSubmit(Request $request): JsonResponse
    {
        $enabled = (bool) $request->boolean('enabled');

        $this->settings->saveGroupSettings(SmsTemplateService::SETTING_GROUP, [
            SmsTemplateService::SETTING_CLIENT_SUBMIT => $enabled ? '1' : '0',
        ]);

        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: 'sms.settings.template_submit.update',
            module: 'sms_settings',
            targetId: null,
            detail: ['enabled' => $enabled],
            ipAddress: (string) $request->ip(),
        );

        return $this->templateSubmit();
    }

    /**
     * 读取按量单价与阶梯。
     */
    public function pricing(): JsonResponse
    {
        $rules = SmsPricingRule::query()
            ->where('scope', SmsPricingRule::SCOPE_GLOBAL)
            ->whereNull('user_id')
            ->orderBy('min_count')
            ->get();

        // 未配置过全局定价时可能没有 0 档：用显式 null 判断而不是 ?->，
        // 既保住防 500 的语义，也避免静态分析把「可能为 null」判成恒不为 null。
        $default = $rules->firstWhere('min_count', 0);
        $hasDefault = $default instanceof SmsPricingRule;

        return $this->success([
            'default_unit_price_cents' => $hasDefault ? (int) $default->unit_price_cents : 0,
            'currency' => $hasDefault ? (string) $default->currency : 'CNY',
            'tiers' => $rules->map(static fn (SmsPricingRule $rule): array => [
                'id' => (int) $rule->id,
                'min_count' => (int) $rule->min_count,
                'unit_price_cents' => (int) $rule->unit_price_cents,
                'status' => (bool) $rule->status,
            ])->values()->all(),
            'effective_from' => $default?->effective_from?->format('Y-m-d H:i:s'),
        ]);
    }

    /**
     * 写入全局单价与阶梯（历史消息已快照单价，不受影响）。
     */
    public function updatePricing(UpdateSmsPricingRequest $request): JsonResponse
    {
        $payload = $request->payload();
        $tiers = (array) $payload['tiers'];

        // 保证 0 档存在：没有兜底档时 resolveUnitPriceCents 会对小批量返回 0（未定价）
        if (! collect($tiers)->contains(static fn (array $tier): bool => (int) $tier['min_count'] === 0)) {
            $tiers[] = ['min_count' => 0, 'unit_price_cents' => (int) $payload['default_unit_price_cents']];
        }

        DB::transaction(function () use ($tiers): void {
            SmsPricingRule::query()
                ->where('scope', SmsPricingRule::SCOPE_GLOBAL)
                ->whereNull('user_id')
                ->delete();

            foreach ($tiers as $tier) {
                SmsPricingRule::query()->create([
                    'scope' => SmsPricingRule::SCOPE_GLOBAL,
                    'user_id' => null,
                    'min_count' => max(0, (int) $tier['min_count']),
                    'unit_price_cents' => max(0, (int) $tier['unit_price_cents']),
                    'currency' => 'CNY',
                    'status' => true,
                ]);
            }
        });

        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: 'sms.settings.pricing.update',
            module: 'sms_settings',
            targetId: null,
            detail: ['tiers' => $tiers],
            ipAddress: (string) $request->ip(),
        );

        return $this->pricing();
    }

    /**
     * 智能检查触发记录（管理端，与监控 anomalies 同源但按设置页口径返回）。
     */
    public function anomalyEvents(Request $request): JsonResponse
    {
        $query = SmsAnomalyEvent::query()->orderByDesc('id');

        if ($request->filled('rule_code')) {
            $query->where('rule_code', (string) $request->input('rule_code'));
        }
        if ($request->filled('user_id')) {
            $query->where('user_id', (int) $request->input('user_id'));
        }

        return $this->paginate(
            $query->paginate(20),
            SmsAnomalyEventResource::class,
        );
    }

    /**
     * 资源包货架列表（管理端）。
     *
     * 不过滤 status：运营需要看到已下架项并重新上架。
     */
    public function catalog(): JsonResponse
    {
        $skus = SmsPackageSku::query()
            ->orderBy('sort_order')
            ->orderBy('id')
            ->get();

        return $this->success([
            'list' => $skus->map(static fn (SmsPackageSku $sku): array => (new SmsPackageCatalogResource($sku))->resolve())->values()->all(),
        ]);
    }

    /**
     * 新增货架项。价格由短信域自持（price_cents），不再绑定商品。
     */
    public function storeCatalog(Request $request): JsonResponse
    {
        $validated = $request->validate([
            'code' => ['required', 'string', 'max:32', 'alpha_dash'],
            'name' => ['required', 'string', 'max:100'],
            'count' => ['required', 'integer', 'min:1'],
            'valid_days' => ['required', 'integer', 'min:1', 'max:3650'],
            'price_cents' => ['required', 'integer', 'min:1', 'max:'.SmsPackageSku::MAX_PRICE_CENTS],
            'sort_order' => ['sometimes', 'integer', 'min:0'],
            'description' => ['sometimes', 'nullable', 'string', 'max:500'],
        ]);

        if (SmsPackageSku::query()->where('code', (string) $validated['code'])->exists()) {
            throw new BusinessException('货架编码已存在', 42200, 422);
        }

        $sku = SmsPackageSku::query()->create([
            'code' => (string) $validated['code'],
            'name' => (string) $validated['name'],
            'count' => (int) $validated['count'],
            'valid_days' => (int) $validated['valid_days'],
            'price_cents' => (int) $validated['price_cents'],
            'status' => true,
            'sort_order' => (int) ($validated['sort_order'] ?? 0),
            'description' => (string) ($validated['description'] ?? ''),
        ]);

        return $this->success((new SmsPackageCatalogResource($sku))->resolve(), '货架项已创建');
    }

    /**
     * 编辑货架项。
     *
     * code 不允许改：它是官网 /products/sms/{code} 的唯一标识，改码会让已经发出去的
     * 链接、收藏与统计口径同时失效。要换码就新建一条，再把旧的删掉/下架。
     *
     * 改名称、条数、有效期、售价都只影响此后新发放的资源包：
     * SmsResourcePack 在发放时已快照 name_snapshot / total_count / unit_price_cents /
     * expires_at，已售出的包不会因为改价改量而变（也就构成「不影响已购」的保证）。
     */
    public function updateCatalog(Request $request, SmsPackageSku $sku): JsonResponse
    {
        $validated = $request->validate([
            'name' => ['required', 'string', 'max:100'],
            'count' => ['required', 'integer', 'min:1'],
            'valid_days' => ['required', 'integer', 'min:1', 'max:3650'],
            'price_cents' => ['required', 'integer', 'min:1', 'max:'.SmsPackageSku::MAX_PRICE_CENTS],
            'sort_order' => ['sometimes', 'integer', 'min:0'],
            'description' => ['sometimes', 'nullable', 'string', 'max:500'],
            'status' => ['sometimes', 'boolean'],
        ]);

        $before = (new SmsPackageCatalogResource($sku))->resolve();

        $sku->fill([
            'name' => (string) $validated['name'],
            'count' => (int) $validated['count'],
            'valid_days' => (int) $validated['valid_days'],
            'price_cents' => (int) $validated['price_cents'],
            'sort_order' => (int) ($validated['sort_order'] ?? $sku->sort_order),
            'description' => (string) ($validated['description'] ?? $sku->description),
        ]);

        if (array_key_exists('status', $validated)) {
            $sku->status = (bool) $validated['status'];
        }

        $sku->save();

        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: 'sms.settings.sku.update',
            module: 'sms_settings',
            targetId: (int) $sku->id,
            detail: ['before' => $before, 'after' => (new SmsPackageCatalogResource($sku))->resolve()],
            ipAddress: (string) $request->ip(),
        );

        return $this->success((new SmsPackageCatalogResource($sku))->resolve(), '货架项已更新');
    }

    /**
     * 删除货架项。
     *
     * 已经有人买过（存在 sms_resource_packs.sku_id 指向它）时不做物理删除，改成下架：
     * 存量包的条数/单价/有效期在发放时已快照，删掉货架项不会少发一条短信，
     * 但 sku_id 关系一旦悬空，客服按包号查来源、运营按货架统计销量都会缺一块。
     * 所以这类货架项「删除」的实际效果是下架，返回 mode=offline，前端据此提示。
     */
    public function destroyCatalog(Request $request, SmsPackageSku $sku): JsonResponse
    {
        $skuId = (int) $sku->id;
        $purchased = SmsResourcePack::query()->where('sku_id', $skuId)->exists();

        if ($purchased) {
            $sku->status = false;
            $sku->save();

            $this->operationLogs->write(
                userId: (int) $request->user()->id,
                userType: 'admin',
                action: 'sms.settings.sku.offline',
                module: 'sms_settings',
                targetId: $skuId,
                detail: ['code' => (string) $sku->code, 'reason' => 'has_packs'],
                ipAddress: (string) $request->ip(),
            );

            return $this->success(
                ['mode' => 'offline', 'id' => $skuId],
                '该货架项已有售出资源包，已改为下架（存量资源包不受影响）'
            );
        }

        $code = (string) $sku->code;
        $sku->delete();

        $this->operationLogs->write(
            userId: (int) $request->user()->id,
            userType: 'admin',
            action: 'sms.settings.sku.delete',
            module: 'sms_settings',
            targetId: $skuId,
            detail: ['code' => $code],
            ipAddress: (string) $request->ip(),
        );

        return $this->success(['mode' => 'deleted', 'id' => $skuId], '货架项已删除');
    }

    /**
     * settings.item_value 是文本列，复合配置以 JSON 字符串存取。
     *
     * @return array<string, array{threshold?: int, multiplier?: int}>
     */
    private function decodeRules(mixed $raw): array
    {
        if (is_array($raw)) {
            return $raw;
        }

        $text = trim((string) ($raw ?? ''));
        if ($text === '') {
            return [];
        }

        $decoded = json_decode($text, true);

        return is_array($decoded) ? $decoded : [];
    }
}
