<?php

declare(strict_types=1);

namespace Caiwu\Plugins\Servers\Mccloud\Lib;

use App\Services\Upstream\Contracts\ProvidesSmsSending;

/**
 * MC 云短信售卖上游服务层。
 *
 * 职责边界（破坏性重构后）：
 * - 只做**售卖短信**的上游协议翻译：平台编排好号码/正文/签名/通道后调用本插件；
 * - 不再实现验证码、运营商模板、平台通知等 action——那属于 `sms` 域驱动（stay33 等）；
 * - 不再声明 `sms_driver` 绑定：售卖链路按通道 `provider_key` 解析到这里。
 *
 * action 契约（返回值必须含 success 与 data，平台会 array_merge 覆盖归一化字段）：
 * - `sms.send_message` 单号发送（售卖链路入口）
 * - `sms.send_batch`   批量发送（仅在 batch_enabled 打开时由售卖侧直调）
 * - `sms.fetch_signs`  上游签名列表（签名回填与状态同步用）
 * - `sms.apply_sign`   提交签名审核（租户提交签名时由平台直传上游）
 * - `sms.fetch_templates` 上游模板列表（模板回填与状态同步用）
 * - `sms.apply_template`  提交模板审核（租户提交模板时由平台直传上游）
 * - `sms.channels`     上游通道（端点未核实，失败即降级）
 * - `sms.balance`      上游余额（端点未核实，失败即降级）
 * - `sms.account_info` 上述三项聚合
 */
class MccloudSmsService implements ProvidesSmsSending
{
    private ?MccloudSmsClient $client = null;

    /**
     * 签名提审缺省落到的上游通道：平台只对接通道 #1（个人/网站签名通道）。
     * 0 表示不传、交回上游默认通道，这里刻意不用 0。
     */
    private const DEFAULT_SIGN_CHANNEL_ID = 1;

    public function key(): string
    {
        return 'mcloud';
    }

    public function label(): string
    {
        return 'MC 云短信（售卖）';
    }

    /**
     * @param  array<string, mixed>  $request
     * @return array<string, mixed>
     */
    public function execute(array $request): array
    {
        $action = trim((string) ($request['action'] ?? ''));
        $payload = is_array($request['payload'] ?? null) ? $request['payload'] : [];
        $config = is_array($request['config'] ?? null) ? $request['config'] : [];

        return match ($action) {
            'sms.send_message' => $this->sendMessage($action, $payload, $config),
            'sms.send_batch' => $this->sendBatch($action, $payload, $config),
            'sms.fetch_signs' => $this->fetchSigns($action, $config),
            'sms.apply_sign' => $this->applySign($action, $payload, $config),
            'sms.fetch_templates' => $this->fetchTemplates($action, $config),
            'sms.apply_template' => $this->applyTemplate($action, $payload, $config),
            'sms.channels' => $this->channels($action, $config),
            'sms.balance' => $this->balance($action, $config),
            'sms.account_info' => $this->accountInfo($action, $config),
            default => $this->failed($action, 'Unsupported plugin action', 'unsupported'),
        };
    }

    /**
     * 单号发送：售卖链路默认路径。
     *
     * 返回值必须让 `PluginUpstreamSmsDriver::normalizeResult` 能正确解析：
     * `data.status='success'` 或 `data.request_id` 非空即视为受理。
     *
     * @param  array<string, mixed>  $payload
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function sendMessage(string $action, array $payload, array $config): array
    {
        $phone = trim((string) ($payload['phone'] ?? ''));
        $content = trim((string) ($payload['content'] ?? ''));
        $options = is_array($payload['options'] ?? null) ? $payload['options'] : [];

        if ($phone === '' || $content === '') {
            return $this->failed($action, '缺少必要参数：phone / content', 'config_incomplete');
        }

        $result = $this->client($config)->sendMessage($phone, $content, $options);

        return $this->fromSendResult($action, $result, $payload);
    }

    /**
     * 批量发送：仅在 `batch_enabled` 打开时由售卖侧直调。
     *
     * 关着的时候直接拒绝，而不是「悄悄退化成单号」——调用方需要知道它拿到的是
     * 哪一种语义（逐号精确 vs 分片均摊），否则会把 uncertain 的记账当精确值用。
     *
     * @param  array<string, mixed>  $payload
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function sendBatch(string $action, array $payload, array $config): array
    {
        if (! $this->isBatchEnabled($config)) {
            return $this->failed($action, '批量发送未启用，请在插件配置中开启', 'batch_disabled');
        }

        $phones = $payload['phones'] ?? [];
        if (! is_array($phones)) {
            $phones = is_string($phones) ? (preg_split('/[\s,，;；]+/u', $phones) ?: []) : [];
        }

        $content = trim((string) ($payload['content'] ?? ''));
        $options = is_array($payload['options'] ?? null) ? $payload['options'] : [];

        if ($phones === [] || $content === '') {
            return $this->failed($action, '缺少必要参数：phones / content', 'config_incomplete');
        }

        $result = $this->client($config)->sendBatch(
            array_values(array_map(static fn (mixed $phone): string => (string) $phone, $phones)),
            $content,
            $options
        );

        return $this->fromSendResult($action, $result, ['template_code' => (string) ($payload['template_code'] ?? '')]);
    }

    /**
     * 上游签名列表。
     *
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function fetchSigns(string $action, array $config): array
    {
        $result = $this->client($config)->querySignatures();

        if ($result['success'] !== true) {
            return $this->failed($action, (string) ($result['message'] ?? '获取签名列表失败'), 'provider_error');
        }

        return $this->success($action, ['signs' => $result['signs'] ?? []]);
    }

    /**
     * 提交签名审核。
     *
     * payload：name（必填）/ sign_type（主体或通道表单枚举，如 website）/ remark（必填）/
     * license_image（选填）/ url（选填，网站签名必填）/ channel_id（选填，缺省落到通道 #1）/
     * id（选填，带=修改）。
     *
     * 上游的签名申请表单是按通道配置的，不指定通道时取「可用通道第一个」，
     * 默认通道一旦漂移，签名就会落到别的表单上被拒（如通道 #1 只收网站签名）。
     * 平台当前只对接通道 #1，故缺省按 #1 提交；调用方可显式覆盖。
     *
     * data 回传上游签名 ID 与状态，平台据此写 `provider_sign_id` / `provider_status`。
     *
     * @param  array<string, mixed>  $payload
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function applySign(string $action, array $payload, array $config): array
    {
        $name = trim((string) ($payload['name'] ?? ''));
        $remark = trim((string) ($payload['remark'] ?? ''));

        if ($name === '' || $remark === '') {
            return $this->failed($action, '缺少必要参数：name / remark', 'config_incomplete');
        }

        $result = $this->client($config)->submitSignature([
            'name' => $name,
            'sign_type' => (string) ($payload['sign_type'] ?? ''),
            'remark' => $remark,
            'license_image' => (string) ($payload['license_image'] ?? ''),
            'url' => (string) ($payload['url'] ?? ''),
            'channel_id' => (int) ($payload['channel_id'] ?? self::DEFAULT_SIGN_CHANNEL_ID),
            'id' => (int) ($payload['id'] ?? 0),
        ]);

        if (! $result['success']) {
            return $this->failed($action, (string) ($result['message'] ?? '签名提交失败'), 'provider_error');
        }

        return $this->success($action, [
            'provider_sign_id' => (string) ($result['id'] ?? ''),
            'provider_status' => (string) ($result['status'] ?? 'pending'),
            'provider_status_text' => (string) ($result['status_text'] ?? ''),
        ]);
    }

    /**
     * 上游模板列表（GET /sms/templates）。
     *
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function fetchTemplates(string $action, array $config): array
    {
        $result = $this->client($config)->queryTemplates();

        if ($result['success'] !== true) {
            return $this->failed($action, (string) ($result['message'] ?? '获取模板列表失败'), 'provider_error');
        }

        return $this->success($action, ['templates' => $result['templates'] ?? []]);
    }

    /**
     * 提交模板审核（POST /sms/templates）。
     *
     * payload：name（必填）/ scene（verify|notify|marketing）/ content（必填）/
     * remark（选填）/ sample_image（选填）/ id（选填，带=修改）。
     *
     * data 回传上游模板 ID 与状态，平台据此写 `provider_template_id` / `provider_status`。
     *
     * @param  array<string, mixed>  $payload
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function applyTemplate(string $action, array $payload, array $config): array
    {
        $name = trim((string) ($payload['name'] ?? ''));
        $content = trim((string) ($payload['content'] ?? ''));

        if ($name === '' || $content === '') {
            return $this->failed($action, '缺少必要参数：name / content', 'config_incomplete');
        }

        $result = $this->client($config)->submitTemplate([
            'name' => $name,
            'scene' => (string) ($payload['scene'] ?? ''),
            'content' => $content,
            'remark' => (string) ($payload['remark'] ?? ''),
            'sample_image' => (string) ($payload['sample_image'] ?? ''),
            'id' => (int) ($payload['id'] ?? 0),
        ]);

        if (! $result['success']) {
            return $this->failed($action, (string) ($result['message'] ?? '模板提交失败'), 'provider_error');
        }

        return $this->success($action, [
            'provider_template_id' => (string) ($result['id'] ?? ''),
            'provider_status' => (string) ($result['status'] ?? 'pending'),
            'provider_status_text' => (string) ($result['status_text'] ?? ''),
        ]);
    }

    /**
     * 上游通道（端点未核实，不可用时返回 available=false 而非失败）。
     *
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function channels(string $action, array $config): array
    {
        $result = $this->client($config)->channels();

        return $this->success($action, [
            'available' => $result['available'],
            'channels' => $result['channels'] ?? [],
            'notice' => (string) ($result['message'] ?? ''),
        ]);
    }

    /**
     * 上游余额（端点未核实，不可用时返回 available=false）。
     *
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function balance(string $action, array $config): array
    {
        $result = $this->client($config)->balance();

        return $this->success($action, [
            'available' => $result['available'],
            'balance' => (string) ($result['balance'] ?? ''),
            'currency' => (string) ($result['currency'] ?? 'CNY'),
            'notice' => (string) ($result['message'] ?? ''),
        ]);
    }

    /**
     * 账户信息聚合：管理端「插件详情」一次拿全，避免三次往返。
     *
     * @param  array<string, mixed>  $config
     * @return array<string, mixed>
     */
    private function accountInfo(string $action, array $config): array
    {
        $balance = $this->client($config)->balance();
        $channels = $this->client($config)->channels();
        $signs = $this->client($config)->querySignatures();

        $signList = $signs['success'] === true ? ($signs['signs'] ?? []) : [];
        $approved = array_values(array_filter(
            $signList,
            static fn (array $sign): bool => ($sign['status'] ?? '') === 'approved'
        ));

        return $this->success($action, [
            'balance' => [
                'available' => $balance['available'],
                'value' => (string) ($balance['balance'] ?? ''),
                'currency' => (string) ($balance['currency'] ?? 'CNY'),
            ],
            'channels' => [
                'available' => $channels['available'],
                'list' => $channels['channels'] ?? [],
            ],
            'signatures' => [
                'available' => $signs['success'] === true,
                'total' => count($signList),
                'approved' => count($approved),
                'list' => $signList,
            ],
            'unavailable' => array_values(array_filter([
                $balance['available'] ? null : 'balance',
                $channels['available'] ? null : 'channels',
                $signs['success'] === true ? null : 'signatures',
            ])),
        ]);
    }

    /**
     * 把客户端结果整形成插件契约：success / message / data。
     *
     * `data` 里同时放适配器需要的 status/request_id 与售卖侧需要的逐号结果，
     * 两者互不干扰（适配器只读它认识的键，其余原样透传进 SmsSendResult::raw）。
     *
     * @param  array<string, mixed>  $result
     * @param  array<string, mixed>  $extra  额外回显（template_code / code）
     * @return array<string, mixed>
     */
    private function fromSendResult(string $action, array $result, array $extra = []): array
    {
        // 逐号结果必须放进 `data.raw`，不能只放 `data.results`：
        // 适配器在 `data.raw` 存在时**只取 data.raw** 作为 SmsSendResult::raw，
        // 平级的 data.results 会被直接丢弃。所以这里把 results 嵌进 raw，
        // 既能被适配器透传，也不影响上游原始响应。
        $raw = is_array($result['raw'] ?? null) ? $result['raw'] : [];
        if (array_key_exists('results', $result)) {
            $raw['results'] = $result['results'];
        }

        $data = array_merge([
            'status' => (string) ($result['status'] ?? 'failed'),
            'request_id' => (string) ($result['request_id'] ?? ''),
            'total' => (int) ($result['total'] ?? 0),
            'success_count' => (int) ($result['success_count'] ?? 0),
            'failed_count' => (int) ($result['failed_count'] ?? 0),
            'blocked_count' => (int) ($result['blocked_count'] ?? 0),
            'consumed' => (int) ($result['consumed'] ?? 0),
            'reason' => (string) ($result['reason'] ?? ''),
            'upstream_code' => (string) ($result['upstream_code'] ?? ''),
            'raw' => $raw,
        ], $extra);

        if (($result['success'] ?? false) !== true) {
            // 适配器会把 data.success 当作失败判据，这里必须显式置 false
            $data['success'] = false;
            $data['message'] = (string) ($result['message'] ?? '短信发送失败');

            return [
                'success' => false,
                'action' => $action,
                'message' => (string) ($result['message'] ?? '短信发送失败'),
                'data' => $data,
            ];
        }

        return $this->success($action, $data);
    }

    /**
     * @param  array<string, mixed>  $data
     * @return array<string, mixed>
     */
    private function success(string $action, array $data): array
    {
        return [
            'success' => true,
            'action' => $action,
            'message' => '',
            'data' => $data,
        ];
    }

    /**
     * @return array<string, mixed>
     */
    private function failed(string $action, string $message, string $reason = ''): array
    {
        return [
            'success' => false,
            'action' => $action,
            'message' => $message,
            'data' => [
                'success' => false,
                'status' => 'failed',
                'message' => $message,
                'reason' => $reason,
            ],
        ];
    }

    /**
     * 批量开关：只有显式打开才走批量。
     *
     * @param  array<string, mixed>  $config
     */
    private function isBatchEnabled(array $config): bool
    {
        $value = $config['batch_enabled'] ?? false;

        if (is_bool($value)) {
            return $value;
        }

        return in_array((string) $value, ['1', 'true', 'on'], true);
    }

    /**
     * @param  array<string, mixed>  $config
     */
    private function client(array $config): MccloudSmsClient
    {
        if ($this->client === null) {
            $this->client = new MccloudSmsClient($config);
        }

        return $this->client;
    }
}
