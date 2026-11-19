<?php

declare(strict_types=1);

namespace Tests\Unit;

use App\Models\Supplier;
use App\Services\Upstream\Drivers\HostingPanelApi\HostingPanelApiTransport;
use GuzzleHttp\Psr7\Response;
use Illuminate\Support\Facades\Cache;
use ReflectionMethod;
use Tests\TestCase;

/**
 * 上游传输层解析响应时的两个健壮性回归：
 *
 * 1) PHP 8.5 下 file_get_contents() 请求失败（DNS 失败、连接被重置、超时）时
 *    不会定义 $http_response_header，直接读取会抛 ErrorException
 *    "Undefined variable $http_response_header"，把真实的网络错误吞掉。
 *    生产表现：[ZJMF 财务认证刷新失败] / [上游商品库存同步失败] 报这条异常。
 *
 * 2) 并发池里上游返回 HTTP 200 + application/json 但 body 不是合法 JSON 时，
 *    normalizePoolResponses 必须落成 error 而不是抛异常——只有这样上层
 *    状态同步才能把"电源状态读不到"降级处理，而不是整批失败。
 */
class HostingPanelApiResponseRobustnessTest extends TestCase
{
    protected function setUp(): void
    {
        parent::setUp();
        config(['cache.default' => 'array', 'idc.hosting_panel_api.jwt_cache_store' => 'array']);
        Cache::flush();
    }

    private function supplier(): Supplier
    {
        $supplier = new Supplier;
        $supplier->id = 31;
        $supplier->api_url = 'https://finance.example.test';
        $supplier->api_username = 'test-user';
        $supplier->api_key = 'test-key';

        return $supplier;
    }

    private function invoke(string $method, mixed ...$arguments): mixed
    {
        $reflection = new ReflectionMethod(HostingPanelApiTransport::class, $method);
        $reflection->setAccessible(true);

        return $reflection->invoke(new HostingPanelApiTransport, ...$arguments);
    }

    /**
     * 取响应头的兜底路径必须在任何情况下都返回数组、且不触发弃用告警：
     *  - PHP 8.5 下直接读 $http_response_header 会产生 Deprecated；
     *  - 请求失败时该变量不存在，直接读会抛 "Undefined variable"。
     * 修复后统一走 lastResponseHeaders()，无响应时得空数组。
     */
    public function test_last_response_headers_never_throws_and_returns_array(): void
    {
        $headers = $this->invoke('lastResponseHeaders');

        $this->assertIsArray($headers);
        // 空响应头解析出的 HTTP 码是 0，调用方据此判定"没拿到 HTTP 响应"
        $this->assertSame(0, $this->invoke('resolveHttpCode', $headers));
    }

    /**
     * 在 8.4+ 环境下，取响应头不得触碰预定义变量（否则产生弃用告警）。
     * 这里用自定义错误处理器把任何 Deprecated/E_NOTICE 升级为断言失败。
     */
    public function test_last_response_headers_does_not_emit_deprecation(): void
    {
        if (! function_exists('http_get_last_response_headers')) {
            $this->markTestSkipped('当前 PHP < 8.4，走的是预定义变量兜底分支');
        }

        $captured = [];
        set_error_handler(function (int $errno, string $message) use (&$captured): bool {
            $captured[] = $message;

            return true;
        });

        try {
            $this->invoke('lastResponseHeaders');
        } finally {
            restore_error_handler();
        }

        $deprecations = array_values(array_filter(
            $captured,
            static fn (string $message): bool => str_contains($message, 'http_response_header')
        ));

        $this->assertSame([], $deprecations, '不得再访问被弃用的 $http_response_header');
    }

    /**
     * 200 + application/json + 非 JSON body：沿用既有提示文案，且不得把
     * 上层逻辑带崩。这条覆盖生产里 3000 次/天的电源状态失败路径。
     */
    public function test_non_json_body_with_json_content_type_reports_invalid_payload(): void
    {
        $message = $this->invoke(
            'buildInvalidJsonMessage',
            200,
            'application/json; charset=utf-8',
            '<!DOCTYPE html><html><body>edge error</body></html>'
        );

        $this->assertStringContainsString('HTTP 200', $message);
        $this->assertStringContainsString('application/json', $message);
        $this->assertStringContainsString('未解析到有效数据', $message);
    }

    /**
     * 并发池解析：合法 JSON 正常解码，非法 JSON 落成 error 字段，
     * 两者互不影响（detail_ 成功而 runtime_ 失败的真实形态）。
     */
    public function test_pool_normalization_keeps_valid_json_and_flags_invalid_json(): void
    {
        $requests = [
            'detail_1' => ['pool_alias' => 'detail_1', 'url' => 'https://finance.example.test/v1/hosts/45548'],
            'runtime_1' => ['pool_alias' => 'runtime_1', 'url' => 'https://finance.example.test/v1/hosts/45548/module/status'],
        ];

        $responses = [
            'detail_1' => \Illuminate\Http\Client\Response::fromPsrResponse(
                new Response(200, ['Content-Type' => 'application/json'], '{"status":200,"data":{"host":{"id":45548}}}')
            ),
            'runtime_1' => \Illuminate\Http\Client\Response::fromPsrResponse(
                new Response(200, ['Content-Type' => 'application/json;'], 'not-json')
            ),
        ];

        $normalized = $this->invoke('normalizePoolResponses', $requests, $responses, 'jwt-abc', $this->supplier());

        $this->assertSame(200, $normalized['detail_1']['status_code']);
        $this->assertSame(45548, $normalized['detail_1']['response']['data']['host']['id']);
        $this->assertSame('', $normalized['detail_1']['error']);

        $this->assertSame(200, $normalized['runtime_1']['status_code']);
        $this->assertSame([], $normalized['runtime_1']['response']);
        $this->assertNotSame('', $normalized['runtime_1']['error'], '非法 JSON 必须落成 error，供上层降级');
        $this->assertStringContainsString('未解析到有效数据', $normalized['runtime_1']['error']);
    }
}
