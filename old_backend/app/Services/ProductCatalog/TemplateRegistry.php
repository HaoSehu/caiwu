<?php

declare(strict_types=1);

namespace App\Services\ProductCatalog;

use App\Exceptions\BusinessException;
use App\Models\ExperienceTemplate;
use Illuminate\Support\Facades\Cache;

/**
 * 体验模板注册表：购买页与控制台模板的唯一白名单。
 *
 * 破坏性重构后的规则：
 * - 写入时 key 必须已注册且启用，否则拒绝保存（不再静默归一为 compute）；
 * - 读取时未注册/已停用 → 返回 null，由调用方 fail-closed；
 * - 模板与前端组件是「key 契约」：后端只下发 key、版本与 schema，渲染在前端注册表。
 */
class TemplateRegistry
{
    private const CACHE_TTL_SECONDS = 300;

    /** @var array<string, array<string, ExperienceTemplate>> */
    private array $memo = [];

    public function purchase(string $key): ?ExperienceTemplate
    {
        return $this->find(ExperienceTemplate::KIND_PURCHASE, $key);
    }

    public function console(string $key): ?ExperienceTemplate
    {
        return $this->find(ExperienceTemplate::KIND_CONSOLE, $key);
    }

    /**
     * 写入前校验：购买/控制台模板 key 必须存在。
     */
    public function assertPurchaseKey(string $key): string
    {
        $key = trim($key);

        throw_if($key === '', new BusinessException('购买页模板不能为空'));
        throw_if($this->purchase($key) === null, new BusinessException('购买页模板未注册或已停用：'.$key));

        return $key;
    }

    public function assertConsoleKey(string $key): string
    {
        $key = trim($key);

        throw_if($key === '', new BusinessException('控制台模板不能为空'));
        throw_if($this->console($key) === null, new BusinessException('控制台模板未注册或已停用：'.$key));

        return $key;
    }

    /**
     * @return array<string, array{key: string, name: string, version: int}>
     */
    public function purchaseOptions(): array
    {
        return $this->options(ExperienceTemplate::KIND_PURCHASE);
    }

    /**
     * @return array<string, array{key: string, name: string, version: int}>
     */
    public function consoleOptions(): array
    {
        return $this->options(ExperienceTemplate::KIND_CONSOLE);
    }

    /**
     * @return array<string, array{key: string, name: string, version: int}>
     */
    public function options(string $kind): array
    {
        $templates = $this->allOfKind($kind);
        $options = [];

        foreach ($templates as $template) {
            $options[$template->key] = [
                'key' => $template->key,
                'name' => $template->name,
                'version' => (int) $template->version,
            ];
        }

        return $options;
    }

    public function flush(): void
    {
        $this->memo = [];
        Cache::forget('catalog:templates:purchase');
        Cache::forget('catalog:templates:console');
    }

    private function find(string $kind, string $key): ?ExperienceTemplate
    {
        $key = trim($key);

        if ($key === '') {
            return null;
        }

        return $this->allOfKind($kind)[$key] ?? null;
    }

    /**
     * @return array<string, ExperienceTemplate>
     */
    private function allOfKind(string $kind): array
    {
        if (isset($this->memo[$kind])) {
            return $this->memo[$kind];
        }

        $rows = Cache::remember(
            'catalog:templates:'.$kind,
            self::CACHE_TTL_SECONDS,
            static fn () => ExperienceTemplate::query()
                ->where('kind', $kind)
                ->where('is_enabled', true)
                ->orderBy('id')
                ->get()
                ->all()
        );

        $mapped = [];

        foreach ($rows as $row) {
            $mapped[$row->key] = $row;
        }

        return $this->memo[$kind] = $mapped;
    }
}
