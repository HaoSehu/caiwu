<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Models\SmsPackageSku;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 官网短信资源包公开货架。
 *
 * 为什么这个端点必须存在：客户端货架挂在 auth:sanctum 组里，官网未登录拿不到价格。
 * 因此这里要守住两条：未登录可读、且不泄露任何租户数据。
 */
class SiteSmsCatalogTest extends TestCase
{
    use DatabaseTransactions;

    private function makeSku(string $code, string $name, int $count, bool $status, string $price): SmsPackageSku
    {
        return SmsPackageSku::query()->create([
            'code' => $code,
            'name' => $name,
            'count' => $count,
            'valid_days' => 30,
            'price_cents' => (int) round(((float) $price) * 100),
            'status' => $status,
            'sort_order' => 1,
            'description' => '测试货架项',
        ]);
    }

    public function test_guest_can_read_catalog_without_login(): void
    {
        $this->makeSku('sms_guest_'.uniqid(), '1000 条 / 30 天', 1000, true, '19.00');

        $response = $this->getJson('/api/v2/site/sms-packages');

        $response->assertOk()->assertJsonPath('code', 0);
        $this->assertNotEmpty($response->json('data.list'));
    }

    public function test_catalog_exposes_price_and_count(): void
    {
        $code = 'sms_price_'.uniqid();
        $this->makeSku($code, '2000 条 / 30 天', 2000, true, '35.50');

        $response = $this->getJson('/api/v2/site/sms-packages');
        $list = (array) $response->json('data.list');

        $matched = null;
        foreach ($list as $item) {
            if ((string) ($item['code'] ?? '') === $code) {
                $matched = $item;
                break;
            }
        }

        $this->assertNotNull($matched);
        $this->assertSame(2000, (int) $matched['count']);
        $this->assertSame('35.50', (string) $matched['price']);
        $this->assertSame(3550, (int) $matched['price_cents']);
    }

    public function test_offline_sku_is_hidden(): void
    {
        $code = 'sms_off_'.uniqid();
        $this->makeSku($code, '下架资源包', 500, false, '9.00');

        $response = $this->getJson('/api/v2/site/sms-packages');
        $codes = array_map(
            static fn (array $item): string => (string) ($item['code'] ?? ''),
            (array) $response->json('data.list')
        );

        $this->assertNotContains($code, $codes);
    }

    public function test_catalog_does_not_leak_tenant_data(): void
    {
        $this->makeSku('sms_leak_'.uniqid(), '1000 条 / 30 天', 1000, true, '19.00');

        $response = $this->getJson('/api/v2/site/sms-packages');
        $body = (string) $response->getContent();

        // 公开货架只应有货架字段，不能出现用户/余量等租户维度信息
        $this->assertStringNotContainsString('user_id', $body);
        $this->assertStringNotContainsString('remaining_count', $body);
        $this->assertStringNotContainsString('package_no', $body);
    }
}
