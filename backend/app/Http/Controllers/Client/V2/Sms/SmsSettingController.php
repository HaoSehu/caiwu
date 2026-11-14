<?php

declare(strict_types=1);

namespace App\Http\Controllers\Client\V2\Sms;

use App\Exceptions\BusinessException;
use App\Http\Controllers\Controller;
use App\Http\Requests\Client\V2\Sms\ListSmsAnomalyEventsRequest;
use App\Http\Requests\Client\V2\Sms\ListSmsGuardEventsRequest;
use App\Http\Requests\Client\V2\Sms\UpdateSmsAntiAbuseRequest;
use App\Http\Requests\Client\V2\Sms\UpdateSmsSmartCheckRequest;
use App\Http\Resources\Client\V2\Sms\SmsAnomalyEventResource;
use App\Http\Resources\Client\V2\Sms\SmsGuardEventResource;
use App\Models\ApiKey;
use App\Models\SmsAccount;
use App\Models\SmsAnomalyEvent;
use App\Models\User;
use App\Services\Sms\SmsAnomalyService;
use App\Services\Sms\SmsQueryService;
use App\Services\System\OperationLogService;
use Illuminate\Http\JsonResponse;
use Illuminate\Http\Request;

/**
 * 用户端短信设置：防刷（拦截型）与智能检查（告警型）。
 *
 * 放在同一个控制器里是因为它们共用 sms_accounts 一行、且前端在同一个「设置」
 * 页面里并排展示；但**语义必须严格分开**（见两个方法的注释）。
 * 配置写操作全部记 activity_logs：这两组开关直接决定「能不能发」与「会不会被通知」，
 * 事后必须能回答「谁在什么时候改过」。
 */
class SmsSettingController extends Controller
{
    public function __construct(
        private readonly SmsAnomalyService $anomaly,
        private readonly SmsQueryService $query,
        private readonly OperationLogService $operationLogs,
    ) {}

    /**
     * 读取防刷配置。0 在所有字段上都表示「不限制」。
     */
    public function antiAbuse(Request $request): JsonResponse
    {
        return $this->success($this->antiAbusePayload($this->account($request)));
    }

    /**
     * 写入防刷配置（**拦截型**：命中即不发送、不计费）。
     */
    public function updateAntiAbuse(UpdateSmsAntiAbuseRequest $request): JsonResponse
    {
        $account = $this->account($request);
        $before = $this->antiAbusePayload($account);
        $payload = $request->payload();

        $account->forceFill([
            'anti_abuse_enabled' => $payload['enabled'],
            'anti_abuse_interval_seconds' => $payload['interval_seconds'],
            'anti_abuse_phone_hour_limit' => $payload['phone_hour_limit'],
            'anti_abuse_phone_day_limit' => $payload['phone_day_limit'],
            'anti_abuse_account_day_limit' => $payload['account_day_limit'],
        ])->save();

        $this->audit($request, 'sms.anti_abuse.update', $before, $this->antiAbusePayload($account));

        return $this->success($this->antiAbusePayload($account->fresh() ?? $account), '防刷设置已保存');
    }

    public function guardEvents(ListSmsGuardEventsRequest $request): JsonResponse
    {
        return $this->paginate(
            $this->query->paginateGuardEvents($this->user($request), $request->filters(), $request->perPage()),
            SmsGuardEventResource::class,
        );
    }

    /**
     * 读取智能检查配置（**告警型**：只发提醒，绝不拦截）。
     *
     * 返回的是「生效值」而不是原始覆盖值：用户需要知道当前实际阈值是多少，
     * 以及它来自平台默认还是自己的覆盖。
     */
    public function smartCheck(Request $request): JsonResponse
    {
        return $this->success($this->smartCheckPayload($this->account($request)));
    }

    /**
     * 写入智能检查配置。关闭它只是不再提醒，不影响发送。
     */
    public function updateSmartCheck(UpdateSmsSmartCheckRequest $request): JsonResponse
    {
        $account = $this->account($request);
        $before = $this->smartCheckPayload($account);
        $payload = $request->payload();

        $overrides = [];
        foreach ($payload['rules'] as $ruleCode => $config) {
            $ruleCode = trim((string) $ruleCode);
            if ($ruleCode === '' || ! is_array($config)) {
                continue;
            }

            $entry = [];
            if (isset($config['threshold'])) {
                $entry['threshold'] = (int) $config['threshold'];
            }
            if (isset($config['multiplier'])) {
                $entry['multiplier'] = (int) $config['multiplier'];
            }

            if ($entry !== []) {
                $overrides[$ruleCode] = $entry;
            }
        }

        $account->forceFill([
            'smart_check_enabled' => $payload['enabled'],
            'notify_email' => (string) ($payload['alert_email'] ?? ''),
            'smart_check_overrides_json' => $overrides === [] ? null : $overrides,
        ])->save();

        $this->audit($request, 'sms.smart_check.update', $before, $this->smartCheckPayload($account));

        return $this->success($this->smartCheckPayload($account->fresh() ?? $account), '智能检查设置已保存');
    }

    public function anomalyEvents(ListSmsAnomalyEventsRequest $request): JsonResponse
    {
        return $this->paginate(
            $this->query->paginateAnomalyEvents($this->user($request), $request->filters(), $request->perPage()),
            SmsAnomalyEventResource::class,
        );
    }

    /**
     * 接入信息（模块 8，只读）：api_id 明文 + apikey 末 4 位 + scope 授予情况。
     *
     * apikey 明文服务端不存，无法二次查看——这是既有安全口径，
     * 短信模块不开例外；丢失只能删除重建（跳转到既有 API 密钥页）。
     */
    public function accessInfo(Request $request): JsonResponse
    {
        $user = $this->user($request);
        $keys = ApiKey::query()
            ->where('user_id', (int) $user->id)
            ->orderByDesc('id')
            ->get();

        $smsScopes = ['sms:read', 'sms:send'];
        $list = $keys->map(static function (ApiKey $key): array {
            $granted = array_values(array_map('strval', (array) ($key->scopes ?? [])));

            return [
                'id' => (int) $key->id,
                'name' => (string) $key->name,
                'api_id' => (string) $key->api_id,
                'secret_hint' => (string) $key->secret_hint,
                'status' => $key->disabled_at !== null ? 'disabled' : ($key->isExpired() ? 'expired' : 'active'),
                'scopes' => $granted,
                'sms_scope_granted' => in_array('sms:send', $granted, true),
                'last_used_at' => $key->last_used_at?->format('Y-m-d H:i:s'),
            ];
        })->values()->all();

        return $this->success([
            'keys' => $list,
            'api_id' => $list[0]['api_id'] ?? '',
            'secret_hint' => $list[0]['secret_hint'] ?? '',
            'sms_scope_granted' => (bool) ($list[0]['sms_scope_granted'] ?? false),
            'scope_catalog' => array_map(
                static fn (string $scope): array => ['key' => $scope, 'label' => (string) config('open_api.scopes.'.$scope, $scope)],
                $smsScopes,
            ),
            'api_manage_path' => '/client/api-keys',
            'docs_path' => '/client/api-docs',
        ]);
    }

    /**
     * @return array<string, mixed>
     */
    private function antiAbusePayload(SmsAccount $account): array
    {
        return [
            'enabled' => (bool) $account->anti_abuse_enabled,
            'interval_seconds' => (int) $account->anti_abuse_interval_seconds,
            'phone_hour_limit' => (int) $account->anti_abuse_phone_hour_limit,
            'phone_day_limit' => (int) $account->anti_abuse_phone_day_limit,
            'account_day_limit' => (int) $account->anti_abuse_account_day_limit,
            // 说明文案由后端给：拦截型功能的措辞必须与产品口径一致，避免前端各写一版
            'description' => '命中以下规则时，该号码不会被发送、也不会计费。',
        ];
    }

    /**
     * @return array<string, mixed>
     */
    private function smartCheckPayload(SmsAccount $account): array
    {
        $resolved = $this->anomaly->resolvedRules($account);
        $overrides = is_array($account->smart_check_overrides_json) ? $account->smart_check_overrides_json : [];

        $rules = [];
        foreach ($resolved as $ruleCode => $config) {
            $rules[] = [
                'code' => $ruleCode,
                'label' => SmsAnomalyEvent::ruleLabel($ruleCode),
                'threshold' => $config['threshold'],
                'multiplier' => $config['multiplier'],
                'source' => isset($overrides[$ruleCode]) ? 'tenant' : 'platform',
            ];
        }

        return [
            'enabled' => (bool) $account->smart_check_enabled,
            'alert_email' => $account->alertEmail(),
            'observation' => [
                'until' => $account->observation_until?->format('Y-m-d H:i:s'),
                'in_observation' => $account->inObservationWindow(),
            ],
            'rules' => $rules,
            'description' => '命中以下规则时，系统只会发送提醒，不会拦截任何发送。拦截由防刷设置负责。',
        ];
    }

    /**
     * @param  array<string, mixed>  $before
     * @param  array<string, mixed>  $after
     */
    private function audit(Request $request, string $action, array $before, array $after): void
    {
        $this->operationLogs->write(
            userId: (int) $this->user($request)->id,
            userType: 'client',
            action: $action,
            module: 'sms_setting',
            targetId: null,
            detail: ['before' => $before, 'after' => $after],
            ipAddress: (string) $request->ip(),
        );
    }

    private function account(Request $request): SmsAccount
    {
        $user = $this->user($request);
        $account = SmsAccount::query()->where('user_id', (int) $user->id)->first();

        if (! $account instanceof SmsAccount) {
            throw new BusinessException('短信服务尚未开通，请先购买资源包', 40300, 403);
        }

        return $account;
    }

    private function user(Request $request): User
    {
        $user = $request->user();

        if (! $user instanceof User) {
            throw new BusinessException('未登录或登录已过期', 40100, 401);
        }

        return $user;
    }
}
