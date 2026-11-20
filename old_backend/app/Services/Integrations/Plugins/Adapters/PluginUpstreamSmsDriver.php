<?php

declare(strict_types=1);

namespace App\Services\Integrations\Plugins\Adapters;

use App\Exceptions\BusinessException;
use App\Services\Integrations\Plugins\PluginManifest;
use App\Services\Integrations\Plugins\PluginRuntimeRegistry;
use App\Services\Sms\Contracts\SmsUpstreamSender;
use App\Services\Sms\Data\SmsMessageRequest;
use App\Services\Sms\Data\SmsSendResult;

/**
 * 把 upstream 域插件适配成售卖链路的短信上游。
 *
 * 为什么不复用 {@see PluginSmsDriver}：那个适配器属于 sms 域，契约里带
 * `sendVerifyCode`，并且只被 `SmsDriverManager` 注册。售卖上游一旦能用它，
 * 两套语义又粘回去了——正是这次拆分要消除的东西。
 *
 * 动作名沿用插件既有的 `sms.send_message`（插件内部按 sms.* 分派），但调用入口
 * 走 upstream 域：`PluginRuntimeRegistry::execute('upstream', slug, ...)`。
 */
final readonly class PluginUpstreamSmsDriver implements SmsUpstreamSender
{
    public function __construct(
        private PluginRuntimeRegistry $runtime,
        private PluginManifest $manifest,
    ) {}

    public function key(): string
    {
        return $this->manifest->key;
    }

    public function label(): string
    {
        return $this->manifest->name;
    }

    public function sendMessage(SmsMessageRequest $request): SmsSendResult
    {
        $result = $this->runtime->execute($this->manifest->domain, $this->manifest->slug, 'sms.send_message', [
            'phone' => $request->phone,
            'template_code' => $request->templateCode,
            'content' => $request->content,
            'options' => $request->options,
        ]);

        return $this->normalizeResult($result);
    }

    /**
     * @param  array<string, mixed>  $result
     */
    private function normalizeResult(array $result): SmsSendResult
    {
        $data = is_array($result['data'] ?? null) ? $result['data'] : [];

        if (($result['success'] ?? true) === false || ($data['success'] ?? true) === false) {
            throw new BusinessException((string) ($data['message'] ?? $result['message'] ?? '短信发送失败，请稍后重试'), 42200);
        }

        return new SmsSendResult(
            status: (string) ($data['status'] ?? 'success'),
            requestId: isset($data['request_id']) ? (string) $data['request_id'] : null,
            bizId: isset($data['biz_id']) ? (string) $data['biz_id'] : null,
            templateCode: (string) ($data['template_code'] ?? ''),
            templateParams: is_array($data['template_params'] ?? null) ? $data['template_params'] : [],
            raw: is_array($data['raw'] ?? null) ? $data['raw'] : $data,
        );
    }
}
