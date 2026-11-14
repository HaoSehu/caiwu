<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Constants\FinanceLedgerEventType;
use App\Http\Requests\Client\V2\ApiKey\StoreApiKeyRequest;
use App\Services\Admin\Rbac\PermissionCatalogService;
use App\Support\AdminPermissions;
use Tests\TestCase;

/**
 * 短信模块的契约地基：开放 API scope、台账事件类型、管理端权限码。
 *
 * 这三处是「跨模块契约」，任何一处漏登记都会在运行期才暴露：
 * - 缺 scope → 控制台建不出带短信权限的密钥，发送接口无法挂 open.api:sms:send；
 * - 缺 ledger 事件类型 → 按量扣费写台账时被 normalize 成 system_adjustment，
 *   流水页显示成「系统调账」，用户与财务都无法识别这是短信费；
 * - 缺权限码 → 管理端路由 permission 中间件找不到 key，权限目录页也选不到。
 *
 * 全部断言的是「目录/常量存在且语义正确」，不涉及具体业务实现。
 */
class SmsContractFoundationTest extends TestCase
{
    public function test_open_api_scope_catalog_contains_sms_scopes(): void
    {
        $scopes = (array) config('open_api.scopes', []);

        $this->assertArrayHasKey('sms:send', $scopes, '缺少 sms:send scope，发送接口无法挂权限');
        $this->assertArrayHasKey('sms:read', $scopes, '缺少 sms:read scope，客户查不了发送记录');
        $this->assertNotSame('', trim((string) $scopes['sms:send']));
        $this->assertNotSame('', trim((string) $scopes['sms:read']));
    }

    /**
     * 只读档必须含 sms:read、不含 sms:send；读写档两者都有。
     *
     * 现存的「读写档包含只读档全部 scope」不变式不能被破坏。
     */
    public function test_api_key_mode_templates_include_sms_scopes(): void
    {
        $read = StoreApiKeyRequest::SCOPES_BY_MODE[StoreApiKeyRequest::MODE_READ];
        $readwrite = StoreApiKeyRequest::SCOPES_BY_MODE[StoreApiKeyRequest::MODE_READWRITE];

        $this->assertContains('sms:read', $read);
        $this->assertNotContains('sms:send', $read, '只读档不能授予发送（花钱的写操作）');

        $this->assertContains('sms:read', $readwrite);
        $this->assertContains('sms:send', $readwrite);

        // 只读档是读写档的子集：这条不变式被破坏时，调用方「先查后改」会断链
        foreach ($read as $scope) {
            $this->assertContains($scope, $readwrite, "读写档缺少只读档的 {$scope}");
        }
    }

    public function test_api_key_scope_catalog_covers_every_mode_template_scope(): void
    {
        $catalog = array_keys((array) config('open_api.scopes', []));

        foreach (StoreApiKeyRequest::SCOPES_BY_MODE as $mode => $scopes) {
            foreach ($scopes as $scope) {
                $this->assertContains($scope, $catalog, "{$mode} 档的 {$scope} 不在 open_api.scopes 目录里");
            }
        }
    }

    public function test_sms_fee_ledger_event_type_is_registered(): void
    {
        $this->assertSame('sms_fee', FinanceLedgerEventType::SMS_FEE);
        $this->assertSame('短信费用', FinanceLedgerEventType::label(FinanceLedgerEventType::SMS_FEE));
        $this->assertSame(FinanceLedgerEventType::DIRECTION_OUT, FinanceLedgerEventType::direction(FinanceLedgerEventType::SMS_FEE));
        $this->assertSame(FinanceLedgerEventType::CATEGORY_BALANCE, FinanceLedgerEventType::category(FinanceLedgerEventType::SMS_FEE));
        $this->assertContains(FinanceLedgerEventType::SMS_FEE, FinanceLedgerEventType::allowedFilterValues());
    }

    public function test_admin_permission_codes_are_catalogued(): void
    {
        $catalog = app(PermissionCatalogService::class);
        $keys = $catalog->validKeys();

        $expected = [
            AdminPermissions::SMS_ACCOUNT_LIST => ['group' => 'sms_ops', 'risk' => 'low'],
            AdminPermissions::SMS_ACCOUNT_MANAGE => ['group' => 'sms_ops', 'risk' => 'medium'],
            AdminPermissions::SMS_PACKAGE_ADJUST => ['group' => 'sms_ops', 'risk' => 'high'],
            AdminPermissions::SMS_SIGNATURE_REVIEW => ['group' => 'sms_ops', 'risk' => 'medium'],
            AdminPermissions::SMS_MONITOR_VIEW => ['group' => 'sms_ops', 'risk' => 'low'],
            AdminPermissions::SMS_CHANNEL_MANAGE => ['group' => 'sms_ops', 'risk' => 'medium'],
            AdminPermissions::SMS_SETTINGS_MANAGE => ['group' => 'sms_ops', 'risk' => 'medium'],
        ];

        $byKey = [];
        foreach ($catalog->list() as $entry) {
            $byKey[(string) $entry['key']] = $entry;
        }

        foreach ($expected as $key => $expectation) {
            $this->assertContains($key, $keys, "{$key} 未登记进权限目录");
            $this->assertSame($expectation['group'], $byKey[$key]['group'], "{$key} 分组不正确");
            $this->assertSame($expectation['risk'], $byKey[$key]['risk_level'], "{$key} 风险级别不正确");
            $this->assertNotSame($key, $byKey[$key]['name'], "{$key} 缺少中文名");
        }
    }

    /**
     * 资金类写口（发放/扣减资源包）默认不下发任何内置角色，只有 super_admin 能授权。
     */
    public function test_package_adjust_permission_is_not_granted_by_builtin_roles(): void
    {
        $this->assertNotContains(AdminPermissions::SMS_PACKAGE_ADJUST, AdminPermissions::visitorPermissions());
        $this->assertNotContains(AdminPermissions::SMS_PACKAGE_ADJUST, AdminPermissions::adminDefaultPermissions());
    }

    public function test_operational_permissions_are_granted_to_admin_role(): void
    {
        $admin = AdminPermissions::adminDefaultPermissions();

        foreach ([
            AdminPermissions::SMS_ACCOUNT_LIST,
            AdminPermissions::SMS_ACCOUNT_MANAGE,
            AdminPermissions::SMS_SIGNATURE_REVIEW,
            AdminPermissions::SMS_CHANNEL_MANAGE,
            AdminPermissions::SMS_SETTINGS_MANAGE,
        ] as $key) {
            $this->assertContains($key, $admin, "{$key} 应下发给普通管理员");
        }
    }

    public function test_monitor_view_is_visible_to_visitor_role(): void
    {
        $this->assertContains(AdminPermissions::SMS_MONITOR_VIEW, AdminPermissions::visitorPermissions());
    }
}
