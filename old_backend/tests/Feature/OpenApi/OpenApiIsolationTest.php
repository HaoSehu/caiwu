<?php

declare(strict_types=1);

namespace Tests\Feature\OpenApi;

use App\Constants\InvoiceStatus;
use App\Models\Invoice;
use App\Models\Product;
use App\Models\Service;
use App\Models\User;
use Illuminate\Foundation\Testing\DatabaseTransactions;

/**
 * 开放 API 数据隔离：A 的密钥永远读不到 B 的资源。
 *
 * 隔离由各 Service 内的 where('user_id', ...) 保证（项目没有 Policy 层），
 * 这里锁定「换一条鉴权入口后隔离仍然成立」——开放 API 复用了同一批 Service。
 */
class OpenApiIsolationTest extends OpenApiTestCase
{
    use DatabaseTransactions;

    public function test_key_cannot_read_another_users_service(): void
    {
        $owner = $this->makeUser('owner');
        $intruder = $this->makeUser('intruder');
        $service = $this->makeService($owner);

        [$apiKey, $secret] = $this->makeApiKey($intruder);

        $this->signedGet($apiKey, $secret, '/api/open/v1/services/'.$service->id)
            ->assertNotFound()
            ->assertJsonPath('code', 40400);
    }

    public function test_key_cannot_read_another_users_invoice(): void
    {
        $owner = $this->makeUser('owner');
        $intruder = $this->makeUser('intruder');
        $invoice = $this->makeInvoice($owner);

        [$apiKey, $secret] = $this->makeApiKey($intruder);

        $this->signedGet($apiKey, $secret, '/api/open/v1/invoices/'.$invoice->id)
            ->assertNotFound()
            ->assertJsonPath('code', 40400);
    }

    public function test_key_can_read_own_service_and_invoice(): void
    {
        $owner = $this->makeUser('self');
        $service = $this->makeService($owner);
        $invoice = $this->makeInvoice($owner);

        [$apiKey, $secret] = $this->makeApiKey($owner);

        // 详情依赖上游读取，这里只断言归属校验通过（不是 403/404）
        $this->signedGet($apiKey, $secret, '/api/open/v1/invoices/'.$invoice->id)
            ->assertOk()
            ->assertJsonPath('code', 0);

        $serviceResponse = $this->signedGet($apiKey, $secret, '/api/open/v1/services/'.$service->id);
        $this->assertNotSame(40400, $serviceResponse->json('code'));
    }

    private function makeService(User $user): Service
    {
        // services.product_id 非空：按现有测试（ClientSecurityGroupGuardTest）先建商品再挂实例
        $product = Product::query()->create([
            'product_type' => 'cloud_host',
            'status' => 1,
            'pricing' => ['monthly' => '10.00'],
        ]);

        return Service::query()->create([
            'user_id' => (int) $user->id,
            'product_id' => (int) $product->id,
            'name' => '隔离测试实例',
            'billing_cycle' => 'monthly',
            'amount' => '10.00',
            'status' => 1,
            'expires_at' => now()->addMonth(),
        ]);
    }

    private function makeInvoice(User $user): Invoice
    {
        return Invoice::query()->create([
            'invoice_no' => 'INV-OPEN-'.uniqid(),
            'user_id' => (int) $user->id,
            'type' => 'new',
            'amount' => '100.00',
            'paid_amount' => '0.00',
            'status' => InvoiceStatus::UNPAID,
        ]);
    }
}
