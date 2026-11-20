<?php

declare(strict_types=1);

namespace Tests\Unit;

use Caiwu\Plugins\Servers\Mccloud\Lib\MccloudSmsClient;
use Illuminate\Http\Client\Request;
use Illuminate\Support\Facades\Http;
use Tests\TestCase;

// 插件类由运行时 PluginFileLoader 按 require 加载，测试中需手动引入
require_once __DIR__.'/../lib/MccloudSmsClient.php';

/**
 * MC 云售卖插件的客户端契约回归。
 *
 * 契约依据：仓库内已核实的上游协议（stay33 客户端 + MC 插件重构执行计划的决策日志）。
 * 官方文档 freescdn.com/api-docs?id=99 在本机被网络策略阻断，无法据此核对；
 * 任何与官方文档的差异以官方为准，这里的断言覆盖的是「已核实的部分」。
 *
 * 关注六件事：
 * 1. 配置不全必须在拼报文之前失败，不能带着空凭据打上游；
 * 2. 鉴权走 header（X-Api-Key + X-Uid），凭据不得出现在 URL query；
 * 3. 成功判定分两层：code=0 只是接口成功，data.success/failed/blocked 才是个体结果；
 * 4. signature 走参数、channel_id 空值不发；
 * 5. 号码只剥大陆 +86，国际号码原样；
 * 6. 批量分片与「无逐号明细时标 uncertain」是显式行为，不静默糊弄。
 */
class MccloudSmsClientTest extends TestCase
{
    /**
     * @param  array<string, mixed>  $overrides
     * @return array<string, mixed>
     */
    private function config(array $overrides = []): array
    {
        return array_merge([
            'uid' => '123456',
            'api_key' => 'mcloud-key',
        ], $overrides);
    }

    /**
     * @param  array<string, mixed>  $config
     */
    private function client(array $config = []): MccloudSmsClient
    {
        return new MccloudSmsClient($this->config($config));
    }

    public function test_missing_credentials_fails_before_any_request(): void
    {
        Http::fake();

        $result = $this->client(['uid' => '', 'api_key' => ''])->sendMessage('13800138000', '正文');

        $this->assertFalse($result['success']);
        $this->assertSame('config_incomplete', $result['reason']);
        Http::assertNothingSent();
    }

    public function test_sends_with_header_auth_and_signature_param(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1, 'failed' => 0, 'blocked' => 0, 'message_id' => '2509150001'],
            ], 200),
        ]);

        $result = $this->client()->sendMessage('13800138000', '您的验证码为 ${code}', [
            'sign_name' => '测试站点',
            'channel' => '10',
        ]);

        $this->assertTrue($result['success']);
        $this->assertSame('2509150001', $result['request_id']);

        Http::assertSent(function (Request $request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            // 凭据只走 header，不进 URL
            $this->assertStringNotContainsString('mcloud-key', $request->url());
            $this->assertSame('mcloud-key', $request->header('X-Api-Key')[0] ?? '');
            $this->assertSame('123456', $request->header('X-Uid')[0] ?? '');

            $this->assertSame('13800138000', $query['phones']);
            $this->assertSame('您的验证码为 ${code}', $query['content']);
            $this->assertSame('测试站点', $query['signature']);
            $this->assertSame('10', (string) $query['channel_id']);

            return true;
        });
    }

    public function test_channel_empty_is_not_sent(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1],
            ], 200),
        ]);

        // 未下发 channel（或下发空值）时不带 channel_id，由上游选默认通道
        $this->client()->sendMessage('13800138000', '正文', ['sign_name' => '测试站点']);

        Http::assertSent(function (Request $request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return ! array_key_exists('channel_id', $query);
        });
    }

    /**
     * 插件不再保存默认签名/通道：库里残留的旧配置值不得参与发送。
     *
     * 这条锁的是升级场景——config_json 在显式保存前不会被重写，
     * 若客户端仍回落配置，界面上已移除的字段会继续悄悄生效。
     */
    public function test_saved_config_defaults_are_ignored(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1],
            ], 200),
        ]);

        $this->client(['sign_name' => '残留签名', 'channel' => '77'])
            ->sendMessage('13800138000', '正文', ['sign_name' => '本次签名']);

        Http::assertSent(function (Request $request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return $query['signature'] === '本次签名'
                && ! array_key_exists('channel_id', $query);
        });
    }

    /**
     * TLS 校验策略与 stay33 同源：读系统配置 `idc.sms`，插件表单不再有开关。
     *
     * 锁两件事：库内残留的 ssl_verify 不生效；无效 ca_bundle 不被直接交给 cURL。
     */
    public function test_ssl_policy_comes_from_system_config_not_plugin_config(): void
    {
        $method = new \ReflectionMethod(MccloudSmsClient::class, 'sslVerifyOption');
        $method->setAccessible(true);

        config(['idc.sms.ssl_verify' => true, 'idc.sms.ca_bundle' => '']);
        $this->assertTrue($method->invoke($this->client(['ssl_verify' => false])), '插件残留配置不得关闭证书校验');

        // 无效路径退回 verify_peer 开关值，而不是把无效路径交给 cURL 触发 77
        config(['idc.sms.ca_bundle' => 'E:/definitely/not/a/ca.pem']);
        $this->assertTrue($method->invoke($this->client()));

        // 有效路径作为 cafile 生效
        $caFile = tempnam(sys_get_temp_dir(), 'mcloud-ca-');
        try {
            file_put_contents($caFile, "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n");
            config(['idc.sms.ca_bundle' => $caFile]);
            $this->assertSame($caFile, $method->invoke($this->client()));
        } finally {
            @unlink($caFile);
            config(['idc.sms.ca_bundle' => '']);
        }
    }

    public function test_signature_brackets_are_stripped(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1],
            ], 200),
        ]);

        $this->client()->sendMessage('13800138000', '正文', ['sign_name' => '【测试站点】']);

        Http::assertSent(function (Request $request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return $query['signature'] === '测试站点';
        });
    }

    public function test_upstream_business_code_non_zero_is_failure(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 1002,
                'message' => '余额不足',
            ], 200),
        ]);

        $result = $this->client()->sendMessage('13800138000', '正文');

        $this->assertFalse($result['success']);
        $this->assertSame('provider_rejected', $result['reason']);
        $this->assertSame('1002', $result['upstream_code']);
        $this->assertStringContainsString('余额不足', $result['message']);
    }

    public function test_code_zero_but_all_blocked_is_failure(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 0, 'failed' => 0, 'blocked_count' => 1, 'blocked' => ['风控']],
            ], 200),
        ]);

        $result = $this->client()->sendMessage('13800138000', '正文');

        $this->assertFalse($result['success'], 'code=0 但全部被拦截，不能记成功');
        $this->assertSame('provider_blocked', $result['reason']);
    }

    public function test_partial_delivery_reports_partial_status(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 2, 'success' => 1, 'failed' => 1, 'blocked' => 0, 'message_id' => 'M-1'],
            ], 200),
        ]);

        $result = $this->client()->sendMessage('13800138000', '正文');

        $this->assertTrue($result['success']);
        $this->assertSame('partial', $result['status']);
    }

    public function test_compact_response_without_counts_is_treated_as_success(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['message_id' => 'M-2'],
            ], 200),
        ]);

        $result = $this->client()->sendMessage('13800138000', '正文');

        $this->assertTrue($result['success'], '上游没给计数时不判定投递失败，保持兼容');
        $this->assertSame('M-2', $result['request_id']);
    }

    /**
     * 端点固定为官方地址：配置里写什么都不得改变出站目标。
     */
    public function test_endpoint_cannot_be_overridden_by_config(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1, 'message_id' => 'M-3'],
            ], 200),
        ]);

        $result = $this->client([
            'api_endpoint' => 'https://attacker.example/api/v1/sms/send',
            'backup_endpoint' => 'https://backup.attacker.example/api/v1/sms/send',
        ])->sendMessage('13800138000', '正文');

        $this->assertTrue($result['success']);
        $this->assertSame('M-3', $result['request_id']);

        Http::assertSentCount(1);
        Http::assertSent(function (Request $request): bool {
            return str_starts_with($request->url(), MccloudSmsClient::DEFAULT_ENDPOINT);
        });
    }

    public function test_international_phone_is_preserved(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1],
            ], 200),
        ]);

        $this->client()->sendMessage('+85261234567', '正文');

        Http::assertSent(function (Request $request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return $query['phones'] === '+85261234567';
        });
    }

    public function test_mainland_country_code_is_stripped(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 1, 'success' => 1],
            ], 200),
        ]);

        $this->client()->sendMessage('+8613800138000', '正文');

        Http::assertSent(function (Request $request): bool {
            parse_str((string) parse_url($request->url(), PHP_URL_QUERY), $query);

            return $query['phones'] === '13800138000';
        });
    }

    public function test_batch_splits_into_chunks_and_marks_uncertain_without_detail(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => ['total' => 2, 'success' => 2, 'failed' => 0, 'blocked' => 0, 'message_id' => 'B-1'],
            ], 200),
        ]);

        $result = $this->client(['batch_chunk_size' => 2])->sendBatch(
            ['13800138000', '13800138001', '13800138002'],
            '正文'
        );

        // 3 个号码按 2 一片 → 2 片
        Http::assertSentCount(2);

        $this->assertTrue($result['success']);
        $this->assertSame(3, $result['total']);
        $this->assertCount(3, $result['results']);
        // 无逐号明细时必须显式标 uncertain
        foreach ($result['results'] as $row) {
            $this->assertTrue($row['uncertain'], '上游没给逐号明细时必须标 uncertain');
        }
    }

    public function test_batch_uses_upstream_detail_when_available(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response([
                'code' => 0,
                'data' => [
                    'total' => 2,
                    'success' => 1,
                    'failed' => 1,
                    'blocked' => 0,
                    'message_id' => 'B-2',
                    'results' => [
                        ['status' => 'success', 'message_id' => 'R-1'],
                        ['status' => 'failed', 'code' => 'E1', 'message' => '空号'],
                    ],
                ],
            ], 200),
        ]);

        $result = $this->client(['batch_chunk_size' => 10])->sendBatch(
            ['13800138000', '13800138001'],
            '正文'
        );

        $this->assertFalse($result['results'][0]['uncertain'], '上游给了逐号明细就不标 uncertain');
        $this->assertSame('success', $result['results'][0]['status']);
        $this->assertSame('failed', $result['results'][1]['status']);
        $this->assertSame('空号', $result['results'][1]['message']);
    }

    public function test_batch_all_chunks_failing_reports_failure(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/send*' => Http::response(['code' => 1003, 'message' => '账号被冻结'], 200),
        ]);

        $result = $this->client()->sendBatch(['13800138000'], '正文');

        $this->assertFalse($result['success']);
        $this->assertSame(1, $result['failed_count']);
    }

    public function test_query_signatures_maps_official_response(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'data' => ['list' => [
                    ['id' => 1, 'name' => '创欧云', 'status' => 1, 'status_text' => '已通过', 'carrier_ok' => true],
                    ['id' => 2, 'name' => '待审签名', 'status' => 0, 'status_text' => '审核中', 'carrier_ok' => false],
                ]],
            ], 200),
        ]);

        $result = $this->client()->querySignatures();

        $this->assertTrue($result['success']);
        $this->assertCount(2, $result['signs']);
        $this->assertSame('创欧云', $result['signs'][0]['name']);
        $this->assertSame('approved', $result['signs'][0]['status']);
        $this->assertSame('pending', $result['signs'][1]['status']);
    }

    public function test_channels_degrades_gracefully_when_endpoint_missing(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/channels' => Http::response('Not Found', 404),
        ]);

        $result = $this->client()->channels();

        $this->assertFalse($result['success']);
        $this->assertFalse($result['available'], '端点不存在时必须返回 available=false 而不是抛错');
        $this->assertNotSame('', (string) $result['message']);
    }

    public function test_balance_degrades_gracefully_when_endpoint_missing(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/balance' => Http::response('Not Found', 404),
        ]);

        $result = $this->client()->balance();

        $this->assertFalse($result['success']);
        $this->assertFalse($result['available']);
    }

    /**
     * 提交签名：POST JSON，鉴权走 header，返回上游 id/status/status_text。
     *
     * 契约依据官方文档「提交签名 POST /sms/signatures」：
     * body `{name, sign_type, remark, license_image?, channel_id?}`，
     * 响应 `data{id,status,status_text}`。
     */
    public function test_submit_signature_posts_json_body_and_maps_response(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'message' => '签名已提交，等待审核',
                'data' => ['id' => 12, 'status' => 0, 'status_text' => '待审核'],
            ], 200),
        ]);

        $result = $this->client()->submitSignature([
            'name' => '创欧云',
            'sign_type' => 'enterprise',
            'remark' => '用于登录验证码短信',
        ]);

        $this->assertTrue($result['success']);
        $this->assertSame('12', $result['id']);
        $this->assertSame('pending', $result['status']);
        $this->assertSame('待审核', $result['status_text']);

        Http::assertSent(function (Request $request): bool {
            $this->assertSame('POST', $request->method());
            $this->assertSame('mcloud-key', $request->header('X-Api-Key')[0] ?? '');
            $this->assertSame('123456', $request->header('X-Uid')[0] ?? '');

            $body = $request->data();
            $this->assertIsArray($body['values'] ?? null, '表单字段必须装在 values 里');
            $this->assertSame('创欧云', $body['values']['name']);
            $this->assertSame('enterprise', $body['values']['sign_type']);
            $this->assertSame('用于登录验证码短信', $body['values']['remark']);
            // 选填项为空时不下发，让上游用自己的默认值
            $this->assertArrayNotHasKey('license_image', $body['values']);
            $this->assertArrayNotHasKey('url', $body['values']);
            $this->assertArrayNotHasKey('channel_id', $body);
            $this->assertSame([], $body['vars']);

            return true;
        });
    }

    public function test_submit_signature_with_remote_id_means_modify(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'data' => ['id' => 12, 'status' => 0, 'status_text' => '待审核'],
            ], 200),
        ]);

        $this->client()->submitSignature([
            'id' => 12,
            'name' => '创欧云',
            'sign_type' => 'personal',
            'remark' => '用于登录验证码短信',
        ]);

        Http::assertSent(function (Request $request): bool {
            $body = $request->data();

            return (int) $body['id'] === 12 && $body['values']['sign_type'] === 'personal';
        });
    }

    /**
     * 网站签名的站点地址必须进 values：平铺在顶层时上游读不到，会被判「没填站点地址」。
     */
    public function test_submit_signature_puts_dynamic_fields_into_values(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 0,
                'data' => ['id' => 12, 'status' => 0, 'status_text' => '待审核'],
            ], 200),
        ]);

        $result = $this->client()->submitSignature([
            'name' => '创欧云',
            'sign_type' => 'website',
            'url' => 'https://www.coyjs.cn/',
            'remark' => '用于官网登录验证码',
            'channel_id' => 1,
        ]);

        $this->assertTrue($result['success']);

        Http::assertSent(function (Request $request): bool {
            $body = $request->data();

            return $body['values']['sign_type'] === 'website'
                && $body['values']['url'] === 'https://www.coyjs.cn/'
                && (int) $body['channel_id'] === 1;
        });
    }

    public function test_submit_signature_failure_returns_upstream_message(): void
    {
        Http::fake([
            'api.freescdn.com/api/v1/sms/signatures' => Http::response([
                'code' => 1001,
                'message' => '签名名称已存在',
            ], 200),
        ]);

        $result = $this->client()->submitSignature([
            'name' => '创欧云',
            'sign_type' => 'enterprise',
            'remark' => '用于登录验证码短信',
        ]);

        $this->assertFalse($result['success']);
        $this->assertStringContainsString('签名名称已存在', (string) $result['message']);
    }

    public function test_submit_signature_requires_name_and_remark(): void
    {
        Http::fake();

        $result = $this->client()->submitSignature(['name' => '', 'remark' => '']);

        $this->assertFalse($result['success']);
        Http::assertNothingSent();
    }
}
