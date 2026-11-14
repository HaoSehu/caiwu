<?php

declare(strict_types=1);

namespace App\Services\ClientServiceConsole;

use App\Constants\ServiceStatus;
use App\Models\CustomerMenuProfile;
use App\Models\Service;
use App\Models\User;
use App\Services\ProductCatalog\ProductTypeResolver;
use App\Services\ProductCatalog\TemplateRegistry;

/**
 * 控制台动作策略：allowed_actions 的唯一计算入口。
 *
 * 破坏性重构后的规则：
 * - 前端只消费 allowed_actions / visible_screens，不再按模板常量或中文类型推断；
 * - 未知/未注册控制台模板 → 返回空动作集并标记 console_unavailable（fail-closed），
 *   绝不回落 compute；否则会把电源/重装/VNC 暴露给不支持这些动作的品类；
 * - 动作除能力与状态外，还要过客户类型动作白名单（null=不额外限制）。
 *
 * 动作键保持与既有前端契约一致（power/password_reset/reinstall/traffic_package/vnc 等），
 * 避免这次重构把前端一次性打散。
 */
class ConsoleActionPolicy
{
    public const ACTION_REFRESH = 'refresh';

    public const ACTION_POWER = 'power';

    public const ACTION_MODULE_STATUS = 'module_status';

    public const ACTION_POWER_STATUS = 'power_status';

    public const ACTION_PASSWORD_RESET = 'password_reset';

    public const ACTION_REINSTALL = 'reinstall';

    public const ACTION_TRAFFIC_PACKAGE = 'traffic_package';

    public const ACTION_VNC = 'vnc';

    public function __construct(
        private readonly ProductTypeResolver $typeResolver,
        private readonly TemplateRegistry $templateRegistry,
    ) {}

    /**
     * @return array{
     *     console_template: string|null,
     *     console_available: bool,
     *     visible_screens: list<string>,
     *     allowed_actions: array<string, bool>,
     *     action_keys: list<string>,
     *     reason: string
     * }
     */
    public function resolve(
        Service $service,
        string $serviceStatus,
        string $runtimeState,
        bool $canManage,
        bool $canResetPassword,
        bool $trafficPackageEnabled,
    ): array {
        $product = $service->product;
        $user = $service->user;
        $customerType = $user instanceof User
            ? (string) $user->customer_type
            : CustomerMenuProfile::TYPE_PERSONAL;

        if ($product === null) {
            return $this->unavailable('product_missing');
        }

        $templateKey = $this->typeResolver->resolveConsoleTemplateKey($product);

        // fail-closed：未注册模板不回落 compute
        $template = $templateKey === null ? null : $this->templateRegistry->console($templateKey);

        // fail-closed：未注册模板不回落 compute
        if ($template === null) {
            return $this->unavailable('console_template_unregistered');
        }

        $screens = $this->screensFromTemplate($template->schema_json ?? []);
        $canExecute = $canManage && $serviceStatus !== '' && ! $this->isTerminalStatus($service);

        $actions = [
            self::ACTION_REFRESH => true,
            self::ACTION_POWER => $canExecute,
            self::ACTION_MODULE_STATUS => $canManage,
            self::ACTION_POWER_STATUS => $canManage,
            self::ACTION_PASSWORD_RESET => $canResetPassword,
            self::ACTION_REINSTALL => $canExecute,
            self::ACTION_TRAFFIC_PACKAGE => $canManage && $trafficPackageEnabled,
            self::ACTION_VNC => $canExecute,
        ];

        $whitelist = CustomerMenuProfile::actionWhitelistFor($customerType);

        if ($whitelist !== null) {
            foreach (array_keys($actions) as $action) {
                $actions[$action] = $actions[$action] && in_array($action, $whitelist, true);
            }
        }

        // 模板声明了哪些屏，就只暴露哪些屏；VNC 还要求对应动作可用
        $visibleScreens = array_values(array_filter(
            $screens,
            fn (string $screen): bool => $screen !== 'vnc' || $actions[self::ACTION_VNC]
        ));

        return [
            'console_template' => $templateKey,
            'console_available' => true,
            'visible_screens' => $visibleScreens,
            'allowed_actions' => $actions,
            'action_keys' => array_keys(array_filter($actions)),
            'reason' => 'ok',
        ];
    }

    /**
     * @return array{
     *     console_template: null,
     *     console_available: false,
     *     visible_screens: list<string>,
     *     allowed_actions: array<string, bool>,
     *     action_keys: list<string>,
     *     reason: string
     * }
     */
    private function unavailable(string $reason): array
    {
        return [
            'console_template' => null,
            'console_available' => false,
            'visible_screens' => [],
            'allowed_actions' => [],
            'action_keys' => [],
            'reason' => $reason,
        ];
    }

    /**
     * @return list<string>
     */
    private function screensFromTemplate(array $schema): array
    {
        $screens = $schema['screens'] ?? [];

        if (! is_array($screens)) {
            return [];
        }

        return array_values(array_filter(
            $screens,
            static fn ($value): bool => is_string($value) && trim($value) !== ''
        ));
    }

    private function isTerminalStatus(Service $service): bool
    {
        return (int) $service->status === ServiceStatus::TERMINATED;
    }
}
