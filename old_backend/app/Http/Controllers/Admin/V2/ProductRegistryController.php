<?php

declare(strict_types=1);

namespace App\Http\Controllers\Admin\V2;

use App\Http\Controllers\Controller;
use App\Models\CatalogAttributeSchema;
use App\Models\CustomerMenuProfile;
use App\Models\ExperienceTemplate;
use App\Models\ProductTypeRecord;
use App\Services\ProductCatalog\ProductTypeResolver;
use App\Services\ProductCatalog\TemplateRegistry;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;
use Illuminate\Support\Facades\DB;
use Illuminate\Validation\Rule;

/**
 * 产品类型 / 体验模板 / 属性 Schema / 客户菜单模板的注册表管理。
 *
 * 这些是「配置化的四张表」：类型决定默认模板与能力，模板决定前端渲染，
 * Schema 决定服务端校验，客户菜单模板决定菜单裁剪。管理端不直接改代码常量。
 */
class ProductRegistryController extends Controller
{
    public function __construct(
        private readonly ProductTypeResolver $typeResolver,
        private readonly TemplateRegistry $templates,
    ) {}

    // ── 产品类型 ────────────────────────────────────────────────

    public function types(Request $request): JsonResponse
    {
        $items = ProductTypeRecord::query()
            ->orderBy('sort_order')
            ->orderBy('id')
            ->get()
            ->map(fn (ProductTypeRecord $type): array => $this->typePayload($type))
            ->all();

        return $this->success(['list' => $items]);
    }

    public function updateType(Request $request, string $code): JsonResponse
    {
        $payload = $request->validate([
            'label' => ['sometimes', 'string', 'max:50'],
            'icon' => ['sometimes', 'string', 'max:50'],
            'purchase_template_key' => ['sometimes', 'nullable', 'string', 'max:64'],
            'console_template_key' => ['sometimes', 'nullable', 'string', 'max:64'],
            'capabilities_json' => ['sometimes', 'array'],
            'billing_mode' => ['sometimes', Rule::in(['recurring', 'one_time', 'usage'])],
            'fulfillment_mode' => ['sometimes', Rule::in(['provisioning', 'entitlement_grant', 'manual'])],
            'sort_order' => ['sometimes', 'integer', 'min:0'],
            'is_enabled' => ['sometimes', 'boolean'],
        ]);

        $type = ProductTypeRecord::query()->where('code', $code)->firstOrFail();

        if (array_key_exists('purchase_template_key', $payload) && $payload['purchase_template_key'] !== null) {
            $this->templates->assertPurchaseKey((string) $payload['purchase_template_key']);
        }

        if (array_key_exists('console_template_key', $payload) && $payload['console_template_key'] !== null) {
            $this->templates->assertConsoleKey((string) $payload['console_template_key']);
        }

        $type->fill($payload)->save();
        $this->typeResolver->flush($code);

        return $this->success($this->typePayload($type->refresh()), '产品类型已更新');
    }

    // ── 体验模板 ────────────────────────────────────────────────

    public function templates(Request $request): JsonResponse
    {
        $kind = trim((string) $request->query('kind', ''));

        $items = ExperienceTemplate::query()
            ->when($kind !== '', fn ($query) => $query->where('kind', $kind))
            ->orderBy('kind')
            ->orderBy('id')
            ->get()
            ->map(fn (ExperienceTemplate $template): array => [
                'id' => (int) $template->id,
                'kind' => (string) $template->kind,
                'key' => (string) $template->key,
                'name' => (string) $template->name,
                'version' => (int) $template->version,
                'schema' => $template->schema_json,
                'component_whitelist' => $template->component_whitelist_json,
                'is_builtin' => (bool) $template->is_builtin,
                'is_enabled' => (bool) $template->is_enabled,
            ])
            ->all();

        return $this->success(['list' => $items]);
    }

    public function storeTemplate(Request $request): JsonResponse
    {
        $payload = $request->validate([
            'kind' => ['required', Rule::in([ExperienceTemplate::KIND_PURCHASE, ExperienceTemplate::KIND_CONSOLE])],
            'key' => ['required', 'string', 'max:64', 'regex:/^[a-z][a-z0-9_]*$/'],
            'name' => ['required', 'string', 'max:64'],
            'schema_json' => ['nullable', 'array'],
            'component_whitelist_json' => ['nullable', 'array'],
        ]);

        $exists = ExperienceTemplate::query()
            ->where('kind', $payload['kind'])
            ->where('key', $payload['key'])
            ->exists();

        if ($exists) {
            return $this->error(42201, '该模板 key 已存在');
        }

        $schema = (array) ($payload['schema_json'] ?? []);

        $template = ExperienceTemplate::query()->create([
            'kind' => $payload['kind'],
            'key' => $payload['key'],
            'name' => $payload['name'],
            'version' => 1,
            'schema_json' => $schema,
            'component_whitelist_json' => (array) ($payload['component_whitelist_json'] ?? []),
            'checksum' => hash('sha256', json_encode($schema, JSON_UNESCAPED_UNICODE)),
            'is_builtin' => false,
            'is_enabled' => true,
        ]);

        $this->templates->flush();

        return $this->success(['id' => (int) $template->id], '模板已创建');
    }

    public function updateTemplate(Request $request, int $template): JsonResponse
    {
        $payload = $request->validate([
            'name' => ['sometimes', 'string', 'max:64'],
            'schema_json' => ['sometimes', 'array'],
            'component_whitelist_json' => ['sometimes', 'array'],
            'is_enabled' => ['sometimes', 'boolean'],
        ]);

        $record = ExperienceTemplate::query()->findOrFail($template);

        if (array_key_exists('schema_json', $payload)) {
            $record->version = (int) $record->version + 1;
            $record->checksum = hash('sha256', json_encode($payload['schema_json'], JSON_UNESCAPED_UNICODE));
        }

        $record->fill($payload)->save();
        $this->templates->flush();

        return $this->success(['id' => (int) $record->id, 'version' => (int) $record->version], '模板已更新');
    }

    // ── 属性 Schema ────────────────────────────────────────────

    public function attributeSchema(Request $request, string $code): JsonResponse
    {
        $items = CatalogAttributeSchema::query()
            ->where('product_type_code', $code)
            ->orderByDesc('version')
            ->get()
            ->map(fn (CatalogAttributeSchema $schema): array => [
                'id' => (int) $schema->id,
                'version' => (int) $schema->version,
                'is_active' => (bool) $schema->is_active,
                'checksum' => (string) $schema->checksum,
                'schema' => $schema->schema_json,
            ])
            ->all();

        return $this->success(['list' => $items]);
    }

    public function storeAttributeSchema(Request $request, string $code): JsonResponse
    {
        $payload = $request->validate([
            'schema_json' => ['required', 'array'],
            'activate' => ['sometimes', 'boolean'],
        ]);

        $type = ProductTypeRecord::query()->where('code', $code)->firstOrFail();

        $schema = DB::transaction(function () use ($type, $payload): CatalogAttributeSchema {
            $version = ((int) CatalogAttributeSchema::query()
                ->where('product_type_code', $type->code)
                ->max('version')) + 1;

            $record = CatalogAttributeSchema::query()->create([
                'product_type_code' => $type->code,
                'version' => $version,
                'schema_json' => $payload['schema_json'],
                'checksum' => hash('sha256', json_encode($payload['schema_json'], JSON_UNESCAPED_UNICODE)),
                'is_active' => false,
            ]);

            if ((bool) ($payload['activate'] ?? false)) {
                CatalogAttributeSchema::query()
                    ->where('product_type_code', $type->code)
                    ->update(['is_active' => false]);

                $record->forceFill(['is_active' => true])->save();
            }

            return $record;
        });

        return $this->success([
            'id' => (int) $schema->id,
            'version' => (int) $schema->version,
            'is_active' => (bool) $schema->is_active,
        ], '属性 Schema 已保存');
    }

    // ── 客户菜单模板 ────────────────────────────────────────────

    public function menuProfiles(Request $request): JsonResponse
    {
        $items = CustomerMenuProfile::query()->orderBy('id')->get()
            ->map(fn (CustomerMenuProfile $profile): array => [
                'customer_type' => (string) $profile->customer_type,
                'menu_keys' => $profile->menu_keys_json,
                'action_whitelist' => $profile->action_whitelist_json,
                'version' => (int) $profile->version,
            ])
            ->all();

        return $this->success(['list' => $items]);
    }

    public function saveMenuProfile(Request $request, string $customerType): JsonResponse
    {
        $payload = $request->validate([
            'menu_keys' => ['required', 'array'],
            'menu_keys.*' => ['string', 'max:64'],
            'action_whitelist' => ['sometimes', 'nullable', 'array'],
            'action_whitelist.*' => ['string', 'max:64'],
        ]);

        $profile = CustomerMenuProfile::query()->updateOrCreate(
            ['customer_type' => $customerType],
            [
                'menu_keys_json' => array_values($payload['menu_keys']),
                'action_whitelist_json' => array_key_exists('action_whitelist', $payload)
                    ? $payload['action_whitelist']
                    : null,
                'version' => ((int) (CustomerMenuProfile::query()
                    ->where('customer_type', $customerType)
                    ->value('version') ?? 0)) + 1,
            ]
        );

        return $this->success([
            'customer_type' => (string) $profile->customer_type,
            'version' => (int) $profile->version,
        ], '菜单模板已保存');
    }

    /**
     * @return array<string, mixed>
     */
    private function typePayload(ProductTypeRecord $type): array
    {
        return [
            'code' => (string) $type->code,
            'label' => (string) $type->label,
            'icon' => (string) $type->icon,
            'purchase_template_key' => $type->purchase_template_key,
            'console_template_key' => $type->console_template_key,
            'capabilities' => $type->capabilities(),
            'billing_mode' => (string) $type->billing_mode,
            'fulfillment_mode' => (string) $type->fulfillment_mode,
            'plugin_driven' => (bool) $type->plugin_driven,
            'sort_order' => (int) $type->sort_order,
            'is_enabled' => (bool) $type->is_enabled,
        ];
    }
}
