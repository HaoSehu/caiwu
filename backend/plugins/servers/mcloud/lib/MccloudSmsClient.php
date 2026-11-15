<?php

declare(strict_types=1);

namespace Caiwu\Plugins\Servers\Mccloud\Lib;

use App\Support\PhoneMasker;
use Illuminate\Http\Client\PendingRequest;
use Illuminate\Support\Facades\Http;
use Illuminate\Support\Facades\Log;

/**
 * MC 云短信客户端（售卖链路）。
 *
 * 与 `plugins/sms/stay33` 的客户端刻意分开：那份服务「平台自身通知短信」，
 * 这份服务「对外售卖的短信」。协议相同（同一个上游），但职责不同——
 * 分开后任一侧改配置或改判定口径都不会影响另一侧。
 *
 * 协议要点（依据仓库内已核实的契约：stay33 客户端 + MC 插件重构执行计划的决策日志）：
 * - 发送端点 `GET https://api.freescdn.com/api/v1/sms/send`，参数走 query；
 * - 鉴权 `X-Api-Key` + `X-Uid`（凭据不进 URL，避免进代理与上游访问日志）；
 * - 号码 `phones`（换行或英文逗号分隔）、正文 `content`（变量 `${code}`）、
 *   签名 `signature`（可不带【】）、通道 `channel_id`（int，空不传）；
 * - 响应 `{"code":0,"message":"...","data":{...}}`：
 *   `code=0` 只代表接口调用成功，`data.success/failed/blocked` 才是投递结果。
 *
 * 官方文档（https://freescdn.com/api-docs?id=99&product=25）为本机网络策略所阻，
 * 无法抓取正文；**若与官方文档冲突，以官方文档为准**。通道与余额两个端点
 * 未经核实，客户端按「探测 + 优雅降级」处理（见 channels()/balance()）。
 */
class MccloudSmsClient
{
    /** 官方文档中的发送端点 */
    public const DEFAULT_ENDPOINT = 'https://api.freescdn.com/api/v1/sms/send';

    /** 单次上游请求超时（秒）：售卖批次按片串行请求，整批耗时约为「片数 × 超时」 */
    public const TIMEOUT_SECONDS = 10;

    /**
     * @param  array<string, mixed>  $config
     */
    public function __construct(
        private readonly array $config,
    ) {}

    /**
     * 单号码发送（售卖链路的默认路径）。
     *
     * 签名与通道**只从 options 取**：售卖侧由 `SmsSendService::deliverOne` 按
     * 租户签名与平台通道下发，插件不再保存默认值——否则升级后库里残留的旧默认值
     * 会盖过平台下发的真实签名/通道。
     *
     * @param  array<string, mixed>  $options  sign_name / channel / template_code
     * @return array<string, mixed> 统一结构：success / status / request_id / raw / reason / upstream_code
     */
    public function sendMessage(string $phone, string $content, array $options = []): array
    {
        $phone = $this->normalizePhone($phone);
        $content = trim($content);

        if ($phone === '' || $content === '') {
            return $this->failure('config_incomplete', '短信发送参数不完整');
        }

        $signature = $this->normalizeSignName($this->optionString($options, 'sign_name'));
        $channel = $this->resolveChannel($options);

        return $this->performSend($phone, $content, $signature, $channel);
    }

    /**
     * 批量发送（由 `batch_enabled` 开关控制，默认不走）。
     *
     * 上游是否返回可定位到号码的逐号明细**未经本机验证**，因此这里做两件事：
     * 1. 按 chunk 分片，逐片串行请求（不并发打满上游）；
     * 2. 上游给了逐号明细就用明细；没给就用 success/failed/blocked 计数
     *    按号码顺序均摊，并对无法确定的号码标 `uncertain=true`。
     *
     * 调用方（售卖侧）据 `uncertain` 决定记账口径，插件不替它猜。
     *
     * @param  list<string>  $phones
     * @param  array<string, mixed>  $options
     * @return array<string, mixed>
     */
    public function sendBatch(array $phones, string $content, array $options = []): array
    {
        $phones = array_values(array_filter(array_map(
            fn (string $phone): string => $this->normalizePhone($phone),
            $phones
        ), static fn (string $phone): bool => $phone !== ''));

        $content = trim($content);

        if ($phones === [] || $content === '') {
            return $this->failure('config_incomplete', '短信发送参数不完整');
        }

        $signature = $this->normalizeSignName($this->optionString($options, 'sign_name'));
        $channel = $this->resolveChannel($options);

        $chunkSize = max(1, min(1000, (int) $this->configValue('batch_chunk_size', 100)));
        $chunks = array_chunk($phones, $chunkSize);

        $results = [];
        $totals = ['total' => 0, 'success' => 0, 'failed' => 0, 'blocked' => 0, 'consumed' => 0];
        $messageId = '';
        $firstFailure = null;

        foreach ($chunks as $chunk) {
            $outcome = $this->performSend(implode(',', $chunk), $content, $signature, $channel, count($chunk));

            if (($outcome['success'] ?? false) !== true) {
                // 整片失败：该片全部号码记 failed，继续处理后续分片（不让一片拖垮整批）
                foreach ($chunk as $phone) {
                    $results[] = [
                        'phone' => $phone,
                        'status' => 'failed',
                        'uncertain' => false,
                        'upstream_code' => (string) ($outcome['upstream_code'] ?? ''),
                        'message' => (string) ($outcome['message'] ?? ''),
                        'message_id' => '',
                    ];
                }

                $totals['total'] += count($chunk);
                $totals['failed'] += count($chunk);
                $firstFailure ??= (string) ($outcome['message'] ?? '短信发送失败');

                continue;
            }

            $raw = is_array($outcome['raw'] ?? null) ? $outcome['raw'] : [];
            $chunkResults = $this->alignChunkResults($chunk, $raw);

            foreach ($chunkResults as $row) {
                $results[] = $row;
                $totals['total']++;
                $totals[$row['status'] === 'success' ? 'success' : ($row['status'] === 'blocked' ? 'blocked' : 'failed')]++;
            }

            $totals['consumed'] += (int) ($outcome['consumed'] ?? 0);

            if ($messageId === '' && (string) ($outcome['request_id'] ?? '') !== '') {
                $messageId = (string) $outcome['request_id'];
            }
        }

        // 整批没有任何一片成功：对调用方而言是一次失败请求
        $anySuccess = $totals['success'] > 0;

        return [
            'success' => $anySuccess,
            'message' => $anySuccess ? '' : ($firstFailure ?? '短信发送失败'),
            'status' => $anySuccess ? 'success' : 'failed',
            'request_id' => $messageId,
            'total' => $totals['total'],
            'success_count' => $totals['success'],
            'failed_count' => $totals['failed'],
            'blocked_count' => $totals['blocked'],
            'consumed' => $totals['consumed'],
            'results' => $results,
            'raw' => [],
        ];
    }

    /**
     * 查询签名列表（GET /sms/signatures）。
     *
     * 已核实：`data.list[]{id,name,status,status_text,carrier_ok,reason,sign_type,channel_name}`，
     * status 0 待审 / 1 通过 / 2 拒绝 / 3 删除。
     *
     * @return array{success: bool, message?: string, signs?: list<array<string, mixed>>}
     */
    public function querySignatures(): array
    {
        $result = $this->callApi('signatures');
        if (! is_array($result)) {
            return ['success' => false, 'message' => '签名列表请求失败，请稍后重试'];
        }

        if ((int) ($result['code'] ?? -1) !== 0) {
            return ['success' => false, 'message' => $this->resolveFailureMessage($result['message'] ?? '')];
        }

        $data = is_array($result['data'] ?? null) ? $result['data'] : [];
        $list = is_array($data['list'] ?? null) ? $data['list'] : [];

        $signs = [];
        foreach ($list as $item) {
            if (! is_array($item)) {
                continue;
            }

            $signs[] = [
                'id' => (string) ($item['id'] ?? ''),
                'name' => (string) ($item['name'] ?? ''),
                'status' => $this->normalizeSignStatus($item['status'] ?? null),
                'status_text' => (string) ($item['status_text'] ?? ''),
                'carrier_ok' => (bool) ($item['carrier_ok'] ?? false),
                'reason' => (string) ($item['reason'] ?? ''),
                'sign_type' => (string) ($item['sign_type'] ?? ''),
                'channel_name' => (string) ($item['channel_name'] ?? ''),
                'created_at' => (string) ($item['created_at'] ?? ''),
            ];
        }

        return ['success' => true, 'signs' => $signs];
    }

    /**
     * 提交签名申请（POST /sms/signatures）。
     *
     * 已核实契约（按上游控制台真实请求）：body `{id?, values{...}, channel_id?, vars[]}`，
     * 表单字段 `name / sign_type / remark / license_image? / url?` 必须装在 `values` 里；
     * 平铺到 body 顶层时上游读不到动态字段（如网站签名的 url），会被判成「没填」。
     * 响应 `data{id,status,status_text}`；带 `id` 表示修改既有签名（会重新进入上游审核）。
     *
     * 失败时返回可读文案，不抛异常：提审失败要给租户看到原因并能重试，
     * 抛异常会让上层只剩一句「提交失败」。
     *
     * @param  array<string, mixed>  $payload
     * @return array{success: bool, message?: string, id?: string, status?: string, status_text?: string}
     */
    public function submitSignature(array $payload): array
    {
        $name = trim((string) ($payload['name'] ?? ''));
        $remark = trim((string) ($payload['remark'] ?? ''));

        if ($name === '' || $remark === '') {
            return ['success' => false, 'message' => '签名名称与申请说明不能为空'];
        }

        $values = [
            'name' => $name,
            'sign_type' => $this->normalizeSignType($payload['sign_type'] ?? null),
            'remark' => mb_substr($remark, 0, 255),
        ];

        $licenseImage = trim((string) ($payload['license_image'] ?? ''));
        if ($licenseImage !== '') {
            $values['license_image'] = $licenseImage;
        }

        // 站点地址是通道表单声明出来的动态字段（如通道 #1 的网站签名）：
        // 上游只从 `values` 里读自定义字段，平铺在 body 顶层会被忽略。
        $siteUrl = trim((string) ($payload['url'] ?? ''));
        if ($siteUrl !== '') {
            $values['url'] = $siteUrl;
        }

        // 上游提交入口吃的是 `{id, values, channel_id, vars}`：
        // 动态表单字段必须装进 values，否则会被表单校验判成「没填」。
        $body = ['values' => $values, 'vars' => []];

        // channel_id 官方声明为 int：0/空表示交给上游用默认通道
        $channelId = (int) ($payload['channel_id'] ?? 0);
        if ($channelId > 0) {
            $body['channel_id'] = $channelId;
        }

        // 带 id = 修改已提交的签名，避免同名签名在上游堆出多条
        $remoteId = (int) ($payload['id'] ?? 0);
        if ($remoteId > 0) {
            $body['id'] = $remoteId;
        }

        $result = $this->postApi('signatures', $body);
        if (! is_array($result)) {
            return ['success' => false, 'message' => '签名提交请求失败，请稍后重试'];
        }

        if ((int) ($result['code'] ?? -1) !== 0) {
            return ['success' => false, 'message' => $this->resolveFailureMessage($result['message'] ?? '')];
        }

        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        return [
            'success' => true,
            'id' => (string) ($data['id'] ?? ''),
            'status' => $this->normalizeSignStatus($data['status'] ?? null),
            'status_text' => (string) ($data['status_text'] ?? ''),
        ];
    }

    /**
     * 查询模板列表（GET /sms/templates）。
     *
     * 已核实：`data.list[]{id,name,scene,status,status_text,content,reason,created_at,channel_name}`，
     * status 0 待审 / 1 通过 / 2 拒绝 / 3 删除；scene 为 verify/notify/marketing。
     *
     * @return array{success: bool, message?: string, templates?: list<array<string, mixed>>}
     */
    public function queryTemplates(): array
    {
        $result = $this->callApi('templates');
        if (! is_array($result)) {
            return ['success' => false, 'message' => '模板列表请求失败，请稍后重试'];
        }

        if ((int) ($result['code'] ?? -1) !== 0) {
            return ['success' => false, 'message' => $this->resolveFailureMessage($result['message'] ?? '')];
        }

        $data = is_array($result['data'] ?? null) ? $result['data'] : [];
        $list = is_array($data['list'] ?? null) ? $data['list'] : [];

        $templates = [];
        foreach ($list as $item) {
            if (! is_array($item)) {
                continue;
            }

            $templates[] = [
                'id' => (string) ($item['id'] ?? ''),
                'name' => (string) ($item['name'] ?? ''),
                'scene' => (string) ($item['scene'] ?? ''),
                'status' => $this->normalizeSignStatus($item['status'] ?? null),
                'status_text' => (string) ($item['status_text'] ?? ''),
                'content' => (string) ($item['content'] ?? ''),
                'reason' => (string) ($item['reason'] ?? ''),
                'channel_name' => (string) ($item['channel_name'] ?? ''),
                'created_at' => (string) ($item['created_at'] ?? ''),
            ];
        }

        return ['success' => true, 'templates' => $templates];
    }

    /**
     * 提交模板申请（POST /sms/templates）。
     *
     * 已核实契约：body `{id?, name, scene(verify|notify|marketing), content, remark?, sample_image?}`，
     * 响应 `data{id,status}`；带 `id` 表示修改既有模板（重新进入运营商审核）。
     *
     * @param  array<string, mixed>  $payload
     * @return array{success: bool, message?: string, id?: string, status?: string, status_text?: string}
     */
    public function submitTemplate(array $payload): array
    {
        $name = trim((string) ($payload['name'] ?? ''));
        $content = trim((string) ($payload['content'] ?? ''));

        if ($name === '' || $content === '') {
            return ['success' => false, 'message' => '模板名称与正文不能为空'];
        }

        $body = [
            'name' => $name,
            'scene' => $this->normalizeTemplateScene($payload['scene'] ?? null),
            'content' => $content,
        ];

        $remark = trim((string) ($payload['remark'] ?? ''));
        if ($remark !== '') {
            $body['remark'] = mb_substr($remark, 0, 255);
        }

        $sampleImage = trim((string) ($payload['sample_image'] ?? ''));
        if ($sampleImage !== '') {
            $body['sample_image'] = $sampleImage;
        }

        // 带 id = 修改已提交的模板，避免同名模板在上游堆出多条
        $remoteId = (int) ($payload['id'] ?? 0);
        if ($remoteId > 0) {
            $body['id'] = $remoteId;
        }

        $result = $this->postApi('templates', $body);
        if (! is_array($result)) {
            return ['success' => false, 'message' => '模板提交请求失败，请稍后重试'];
        }

        if ((int) ($result['code'] ?? -1) !== 0) {
            return ['success' => false, 'message' => $this->resolveFailureMessage($result['message'] ?? '')];
        }

        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        return [
            'success' => true,
            'id' => (string) ($data['id'] ?? ''),
            'status' => $this->normalizeSignStatus($data['status'] ?? null),
            'status_text' => (string) ($data['status_text'] ?? ''),
        ];
    }

    /**
     * 查询可用通道。
     *
     * **端点未经核实**：官方文档在本机不可达。这里按 `GET /sms/channels` 探测，
     * 任何失败都返回 success=false + `available=false`，调用方（管理端）
     * 据此回落到手工登记通道，不把它当成错误。
     *
     * @return array{success: bool, available: bool, message?: string, channels?: list<array<string, mixed>>}
     */
    public function channels(): array
    {
        $result = $this->callApi('channels');

        if (! is_array($result) || (int) ($result['code'] ?? -1) !== 0) {
            return [
                'success' => false,
                'available' => false,
                'message' => '上游暂无通道查询接口，请手工登记通道',
            ];
        }

        $data = is_array($result['data'] ?? null) ? $result['data'] : [];
        $list = is_array($data['list'] ?? null) ? $data['list'] : [];

        $channels = [];
        foreach ($list as $item) {
            if (! is_array($item)) {
                continue;
            }

            $channels[] = [
                'id' => (int) ($item['id'] ?? 0),
                'name' => (string) ($item['name'] ?? ''),
                'status' => (string) ($item['status'] ?? ''),
            ];
        }

        return ['success' => true, 'available' => true, 'channels' => $channels];
    }

    /**
     * 查询上游账户余额。
     *
     * **端点未经核实**（同上）。不可用时返回 available=false，
     * 管理端不展示该项而不报错。
     *
     * @return array{success: bool, available: bool, message?: string, balance?: string, currency?: string}
     */
    public function balance(): array
    {
        $result = $this->callApi('balance');

        if (! is_array($result) || (int) ($result['code'] ?? -1) !== 0) {
            return [
                'success' => false,
                'available' => false,
                'message' => '上游暂无余额查询接口',
            ];
        }

        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        return [
            'success' => true,
            'available' => true,
            // 官方文档（查询剩余条数）返回 {used,total,remaining}，兼容旧的 balance/amount 字段
            'balance' => (string) ($data['remaining'] ?? $data['balance'] ?? $data['amount'] ?? ''),
            'currency' => (string) ($data['currency'] ?? 'CNY'),
        ];
    }

    /**
     * 公共发送核心：拼报文 → 请求 → 业务码与投递结果判定。
     *
     * @return array<string, mixed>
     */
    private function performSend(string $phones, string $content, string $signature, string $channel, int $expectedCount = 1): array
    {
        if ($this->authHeaders() === []) {
            return $this->failure('config_incomplete', '短信接口配置不完整');
        }

        $params = [
            'phones' => $phones,
            'content' => $content,
        ];

        // 签名参数：不传则要求 content 自带【签名】。统一走参数，避免本地猜测位置。
        if ($signature !== '') {
            $params['signature'] = $signature;
        }

        // channel_id 官方声明为 int：空值不发，否则会被当成通道 0 或触发参数错误。
        if ($channel !== '') {
            $channelId = (int) $channel;
            if ($channelId > 0) {
                $params['channel_id'] = $channelId;
            }
        }

        $result = $this->request($params);
        if (! is_array($result)) {
            return $this->failure('transport_error', '短信接口请求失败，请稍后重试');
        }

        if ((int) ($result['code'] ?? -1) !== 0) {
            $message = $this->resolveFailureMessage($result['message'] ?? ($result['msg'] ?? ''));
            Log::warning('[MC短信] 上游业务失败', [
                'code' => $this->stringifyCode($result['code'] ?? -1),
                'message' => $message,
                'phones' => PhoneMasker::mask($this->firstPhone($phones)),
                'count' => $expectedCount,
            ]);

            return array_merge($this->failure('provider_rejected', $message), [
                'upstream_code' => $this->stringifyCode($result['code'] ?? -1),
                'raw' => $result,
            ]);
        }

        // code=0 只代表接口调用成功；data.success 才是个体受理数量。
        // 批量全部被拦截时仍是 code=0，不能据此记成功。
        $summary = $this->deliverySummary($result);

        if ($summary['success'] === 0) {
            $reason = trim((string) ($result['data']['error'] ?? ''));

            return array_merge(
                $this->failure('provider_blocked', $reason !== '' ? mb_substr($reason, 0, 120) : '短信全部被上游拦截'),
                [
                    'raw' => $result,
                    'consumed' => $summary['consumed'],
                    'blocked' => $summary['blocked'],
                    'total' => $summary['total'],
                ]
            );
        }

        return [
            'success' => true,
            'message' => '',
            'status' => ($summary['failed'] > 0 || $summary['blocked'] > 0) ? 'partial' : 'success',
            'request_id' => $this->resolveRequestId($result),
            'total' => $summary['total'],
            'success_count' => $summary['success'],
            'failed_count' => $summary['failed'],
            'blocked_count' => $summary['blocked'],
            'consumed' => $summary['consumed'],
            'raw' => $result,
        ];
    }

    /**
     * 把上游计数对齐到具体号码。
     *
     * 优先用上游逐号明细；没有明细时按「前 success 个成功、接着 failed 个失败、
     * 末尾 blocked 个被拦」的顺序均摊，并标 uncertain=true。
     *
     * @param  list<string>  $chunk
     * @param  array<string, mixed>  $raw
     * @return list<array<string, mixed>>
     */
    private function alignChunkResults(array $chunk, array $raw): array
    {
        $data = is_array($raw['data'] ?? null) ? $raw['data'] : [];

        // 上游若提供逐号数组，直接采用（字段名未核实，按常见形态探测）
        $detail = null;
        foreach (['results', 'details', 'list', 'items'] as $key) {
            if (is_array($data[$key] ?? null) && $data[$key] !== []) {
                $detail = array_values($data[$key]);
                break;
            }
        }

        if ($detail !== null && count($detail) === count($chunk)) {
            $rows = [];
            foreach ($chunk as $index => $phone) {
                $item = is_array($detail[$index]) ? $detail[$index] : [];
                $status = $this->normalizeItemStatus($item['status'] ?? null);

                $rows[] = [
                    'phone' => $phone,
                    'status' => $status,
                    'uncertain' => false,
                    'upstream_code' => (string) ($item['code'] ?? ''),
                    'message' => (string) ($item['message'] ?? ''),
                    'message_id' => (string) ($item['message_id'] ?? ''),
                ];
            }

            return $rows;
        }

        // 无逐号明细：按计数均摊，标 uncertain
        $summary = $this->deliverySummary($raw);
        $success = max(0, $summary['success']);
        $failed = max(0, $summary['failed']);
        $blocked = max(0, $summary['blocked']);
        $requestId = $this->resolveRequestId($raw);

        $rows = [];
        foreach ($chunk as $index => $phone) {
            if ($index < $success) {
                $status = 'success';
            } elseif ($index < $success + $failed) {
                $status = 'failed';
            } elseif ($index < $success + $failed + $blocked) {
                $status = 'blocked';
            } else {
                // 计数与实际号码数对不上（上游少报）：保守记 failed
                $status = 'failed';
            }

            $rows[] = [
                'phone' => $phone,
                'status' => $status,
                'uncertain' => true,
                'upstream_code' => '',
                'message' => '',
                'message_id' => $requestId,
            ];
        }

        return $rows;
    }

    /**
     * 通用 GET 调用：复用固定端点、鉴权头与超时。
     *
     * @return array<string, mixed>|false
     */
    private function callApi(string $resource): array|false
    {
        if ($this->authHeaders() === []) {
            return false;
        }

        $url = $this->apiUrl($resource);

        $request = $this->http()->acceptJson()->timeout(self::TIMEOUT_SECONDS);
        foreach ($this->authHeaders() as $name => $value) {
            $request = $request->withHeaders([$name => $value]);
        }

        try {
            $response = $request->get($url);
        } catch (\Throwable) {
            return false;
        }

        if (! $response->successful()) {
            return false;
        }

        $json = $response->json();

        return is_array($json) ? $json : false;
    }

    /**
     * 通用 POST 调用（JSON body），鉴权头与超时同上。
     *
     * 只用于签名/模板这类「申请」类接口：发送链路仍然固定走 GET /send，
     * 不把提审接口与计费发送混在一个方法里。
     *
     * @param  array<string, mixed>  $body
     * @return array<string, mixed>|false
     */
    private function postApi(string $resource, array $body): array|false
    {
        if ($this->authHeaders() === []) {
            return false;
        }

        $url = $this->apiUrl($resource);

        $request = $this->http()->acceptJson()->asJson()->timeout(self::TIMEOUT_SECONDS);
        foreach ($this->authHeaders() as $name => $value) {
            $request = $request->withHeaders([$name => $value]);
        }

        try {
            $response = $request->post($url, $body);
        } catch (\Throwable $exception) {
            Log::warning('[MC短信] 提审接口请求异常', [
                'endpoint' => $this->sanitizeEndpoint($url),
                'message' => $exception->getMessage(),
            ]);

            return false;
        }

        if (! $response->successful()) {
            Log::warning('[MC短信] 提审接口返回非 2xx', [
                'endpoint' => $this->sanitizeEndpoint($url),
                'status' => $response->status(),
            ]);

            return false;
        }

        $json = $response->json();

        return is_array($json) ? $json : false;
    }

    /**
     * 发送请求：固定官方端点，传输层失败不重试、不切备端点。
     *
     * 端点、超时与 TLS 都是代码常量而非插件配置：售卖链路的传输参数不该由运营在
     * 后台改写——改错一个端点或关掉证书校验，影响的是一整批计费短信。
     *
     * @param  array<string, mixed>  $params
     * @return array<string, mixed>|false
     */
    private function request(array $params): array|false
    {
        $request = $this->http()->acceptJson()->timeout(self::TIMEOUT_SECONDS);
        foreach ($this->authHeaders() as $name => $value) {
            $request = $request->withHeaders([$name => $value]);
        }

        try {
            $response = $request->get(self::DEFAULT_ENDPOINT, $params);
        } catch (\Throwable $exception) {
            // 传输层失败（连接/超时）：不重试，避免重复发送
            Log::warning('[MC短信] 发送端点请求异常', [
                'endpoint' => $this->sanitizeEndpoint(self::DEFAULT_ENDPOINT),
                'message' => $exception->getMessage(),
            ]);

            return false;
        }

        if (! $response->successful()) {
            Log::warning('[MC短信] 发送端点返回非 2xx', [
                'endpoint' => $this->sanitizeEndpoint(self::DEFAULT_ENDPOINT),
                'status' => $response->status(),
            ]);

            return false;
        }

        $json = $response->json();

        return is_array($json) ? $json : false;
    }

    /**
     * 由官方发送端点推导同域资源地址：…/api/v1/sms/send → …/api/v1/sms/{resource}。
     */
    private function apiUrl(string $resource): string
    {
        $base = preg_replace('#/send$#', '', self::DEFAULT_ENDPOINT) ?? self::DEFAULT_ENDPOINT;

        return $base.'/'.trim($resource, '/');
    }

    /**
     * 按官方文档组装鉴权头：X-Api-Key + X-Uid。
     *
     * 凭据放 header 而非 URL query，避免密钥进入上游访问日志、代理/CDN 日志。
     * 任一缺失返回空数组，由调用方提前判失败，不会发出未鉴权请求。
     *
     * @return array<string, string>
     */
    private function authHeaders(): array
    {
        $uid = $this->configString('uid');
        $apiKey = $this->configString('api_key');

        if ($uid === '' || $apiKey === '') {
            return [];
        }

        return [
            'X-Api-Key' => $apiKey,
            'X-Uid' => $uid,
        ];
    }

    /**
     * 号码归一：只剥大陆 +86/0086/86 前缀，国际号码原样保留。
     *
     * 与 stay33 客户端规则一致——本地改写国际号码会改变号码语义。
     */
    private function normalizePhone(string $phone): string
    {
        $phone = trim($phone);
        if ($phone === '') {
            return '';
        }

        $compact = preg_replace('/[\s\-()]/u', '', $phone) ?? $phone;

        foreach (['+86', '0086', '86'] as $prefix) {
            if (! str_starts_with($compact, $prefix)) {
                continue;
            }

            $rest = substr($compact, strlen($prefix));
            if (preg_match('/^1[3-9]\d{9}$/', $rest) === 1) {
                return $rest;
            }
        }

        return preg_match('/^1[3-9]\d{9}$/', $compact) === 1 ? $compact : $phone;
    }

    /**
     * 签名归一：去掉【】与首尾空白（官方要求可不带括号）。
     */
    private function normalizeSignName(string $signName): string
    {
        return trim(str_replace(['【', '】', '〖', '〗'], '', $signName));
    }

    /**
     * 签名状态归一：0 待审 / 1 通过 / 2 拒绝 / 3 删除。
     */
    private function normalizeSignStatus(mixed $status): string
    {
        return match ((string) (is_scalar($status) ? $status : '')) {
            '1' => 'approved',
            '2' => 'rejected',
            '3' => 'deleted',
            default => 'pending',
        };
    }

    /**
     * 签名类型归一：上游文档写 personal / enterprise / other，但通道表单可以覆盖枚举，
     * 例如通道 #1 的网站签名只接受 `website`。因此这里按原值透传（小写），
     * 只对空值兜底成 other，不再把 website 强行改写成 other——那会让上游判「签名类型不正确」。
     */
    private function normalizeSignType(mixed $signType): string
    {
        $value = strtolower(trim((string) (is_scalar($signType) ? $signType : '')));

        return $value !== '' ? $value : 'other';
    }

    /**
     * 模板场景归一：上游只认 verify / notify / marketing。
     *
     * 未知场景一律按 notify 提交（通知类审核口径最稳），不替租户猜成营销。
     */
    private function normalizeTemplateScene(mixed $scene): string
    {
        $value = strtolower(trim((string) (is_scalar($scene) ? $scene : '')));

        return match ($value) {
            'verify', 'notify', 'marketing' => $value,
            default => 'notify',
        };
    }

    /**
     * 逐号状态归一：上游可能用不同字面量表达同一语义。
     */
    private function normalizeItemStatus(mixed $status): string
    {
        $value = strtolower(trim((string) (is_scalar($status) ? $status : '')));

        return match (true) {
            in_array($value, ['success', 'sent', 'ok', '1', 'delivered'], true) => 'success',
            in_array($value, ['blocked', 'rejected', 'filtered'], true) => 'blocked',
            default => 'failed',
        };
    }

    /**
     * 上游 `data` 计数：total / success / failed / blocked / consumed。
     *
     * 缺失时按 0 处理，并靠 `hasSummary` 判定是否「上游没给计数」（精简响应），
     * 那种情况按成功处理以保持兼容——与 stay33 的口径一致。
     *
     * @param  array<string, mixed>  $result
     * @return array{total: int, success: int, failed: int, blocked: int, consumed: int, has_summary: bool}
     */
    private function deliverySummary(array $result): array
    {
        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        $total = $this->nullableInt($data['total'] ?? null);
        $success = $this->nullableInt($data['success'] ?? null);
        $failed = $this->nullableInt($data['failed'] ?? null);
        $blocked = $this->nullableInt(
            $data['blocked_count'] ?? (is_array($data['blocked'] ?? null) ? count($data['blocked']) : null)
        );
        $consumed = $this->nullableInt($data['consumed'] ?? null);

        $hasSummary = $total !== null || $success !== null || $failed !== null || $blocked !== null;

        // 上游没给计数（精简响应）：按请求全成功处理，避免把正常发送记成失败
        $success ??= $hasSummary ? 0 : 1;

        return [
            'total' => $total ?? ($success + ($failed ?? 0) + ($blocked ?? 0)),
            'success' => $success,
            'failed' => $failed ?? 0,
            'blocked' => $blocked ?? 0,
            'consumed' => $consumed ?? 0,
            'has_summary' => $hasSummary,
        ];
    }

    /**
     * 回执号：按常见字段依次探测，全部缺失时返回空串，不伪造。
     *
     * @param  array<string, mixed>  $result
     */
    private function resolveRequestId(array $result): string
    {
        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        foreach (['id', 'sms_id', 'batch_id', 'message_id', 'task_id', 'request_id'] as $key) {
            $value = $data[$key] ?? $result[$key] ?? null;
            if (is_scalar($value) && trim((string) $value) !== '') {
                return (string) $value;
            }
        }

        return '';
    }

    /**
     * 上游错误文案：保留可读部分，去掉第三方原始堆栈式噪音。
     */
    private function resolveFailureMessage(mixed $message): string
    {
        $text = trim((string) (is_scalar($message) ? $message : ''));
        if ($text === '') {
            return '短信发送失败，请稍后重试';
        }

        return mb_substr($text, 0, 120);
    }

    /**
     * @param  array<string, mixed>  $options
     */
    private function resolveChannel(array $options): string
    {
        // 通道同理：只认调用方下发的 provider_channel_id，不回落插件配置。
        return $this->optionString($options, 'channel');
    }

    private function firstPhone(string $phones): string
    {
        $first = preg_split('/[\s,，;；]+/u', $phones) ?: [];

        return trim((string) ($first[0] ?? ''));
    }

    /**
     * 端点脱敏：配置里若误填带上凭据，日志里不整段输出。
     */
    private function sanitizeEndpoint(string $endpoint): string
    {
        $parts = parse_url($endpoint);
        if (! is_array($parts)) {
            return $endpoint;
        }

        $host = (string) ($parts['host'] ?? '');
        $path = (string) ($parts['path'] ?? '');

        return ($host !== '' ? $host : '(host?)').$path;
    }

    /**
     * @return array<string, mixed>
     */
    private function failure(string $reason, string $message): array
    {
        return [
            'success' => false,
            'message' => $message,
            'status' => 'failed',
            'reason' => $reason,
            'upstream_code' => '',
            'request_id' => '',
            'raw' => [],
        ];
    }

    private function nullableInt(mixed $value): ?int
    {
        return is_numeric($value) ? (int) $value : null;
    }

    private function stringifyCode(mixed $code): string
    {
        return is_scalar($code) ? (string) $code : '-1';
    }

    /**
     * @param  array<string, mixed>  $options
     */
    private function optionString(array $options, string $key, string $default = ''): string
    {
        $value = $options[$key] ?? null;

        return is_scalar($value) && trim((string) $value) !== '' ? trim((string) $value) : $default;
    }

    private function configString(string $key, string $default = ''): string
    {
        $value = $this->config[$key] ?? null;

        return is_scalar($value) && trim((string) $value) !== '' ? trim((string) $value) : $default;
    }

    private function configValue(string $key, mixed $default = null): mixed
    {
        return $this->config[$key] ?? $default;
    }

    private function http(): PendingRequest
    {
        return Http::withOptions([
            'verify' => $this->sslVerifyOption(),
        ]);
    }

    /**
     * TLS 校验策略与 stay33 / aliyun 保持同一口径：由系统配置 `idc.sms` 决定，
     * 不进插件表单，避免运营在插件后台关掉证书校验。
     *
     * 有效 `ca_bundle` 作为 cafile 下发；路径不存在时退回 verify_peer 开关值，
     * 不把无效路径交给 cURL 触发 77（那只会表现为一句笼统的「请求失败」）。
     */
    private function sslVerifyOption(): bool|string
    {
        $caBundle = $this->resolveCaBundle();

        if ($this->resolveSslVerify() && $caBundle !== '' && is_file($caBundle)) {
            return $caBundle;
        }

        return $this->resolveSslVerify();
    }

    private function resolveSslVerify(): bool
    {
        return filter_var(config('idc.sms.ssl_verify', true), FILTER_VALIDATE_BOOL);
    }

    private function resolveCaBundle(): string
    {
        return trim((string) config('idc.sms.ca_bundle', ''));
    }
}
