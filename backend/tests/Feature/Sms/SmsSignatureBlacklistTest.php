<?php

declare(strict_types=1);

namespace Tests\Feature\Sms;

use App\Exceptions\BusinessException;
use App\Models\SmsSignatureBlacklist;
use App\Models\User;
use App\Services\Sms\SmsSignatureBlacklistService;
use App\Services\Sms\SmsSignatureService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 签名黑名单：两种匹配方式的边界。
 *
 * 要守住的口径：
 * 1. `contains` 只判包含，不能把「银联」当成「银行」拦掉；
 * 2. `exact` 只判完全相等，不能把「创欧云科技」连带封死；
 * 3. 停用的规则一律不生效，且与启用规则同词共存时以启用那条为准；
 * 4. 归一化口径与签名名一致：`【银行】`、`银 行`、`BANK` 都必须命中同一条规则。
 */
class SmsSignatureBlacklistTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-blacklist-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'bl-'.$suffix,
        ]);
    }

    private function makeRule(string $keyword, string $matchType = SmsSignatureBlacklist::MATCH_CONTAINS, bool $status = true): SmsSignatureBlacklist
    {
        return app(SmsSignatureBlacklistService::class)->create([
            'keyword' => $keyword,
            'match_type' => $matchType,
            'reason' => '平台风控',
            'status' => $status,
        ]);
    }

    public function test_contains_rule_blocks_signature_that_contains_keyword(): void
    {
        $this->makeRule('银行');

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('命中黑名单');

        app(SmsSignatureService::class)->createForUser($this->makeUser(), '创欧云银行');
    }

    public function test_contains_rule_does_not_block_similar_but_unrelated_name(): void
    {
        $this->makeRule('银行');

        $signature = app(SmsSignatureService::class)->createForUser($this->makeUser(), '创欧云银联');

        $this->assertSame('创欧云银联', $signature->normalized_name);
    }

    public function test_exact_rule_blocks_only_identical_name(): void
    {
        $this->makeRule('创欧云', SmsSignatureBlacklist::MATCH_EXACT);

        $service = app(SmsSignatureService::class);
        $allowed = $service->createForUser($this->makeUser(), '创欧云科技');

        $this->assertSame('创欧云科技', $allowed->normalized_name);

        $this->expectException(BusinessException::class);
        $service->createForUser($this->makeUser(), '创欧云');
    }

    public function test_disabled_rule_never_matches(): void
    {
        $this->makeRule('公安', SmsSignatureBlacklist::MATCH_CONTAINS, false);

        $signature = app(SmsSignatureService::class)->createForUser($this->makeUser(), '公安宣传');

        $this->assertSame('公安宣传', $signature->normalized_name);
    }

    public function test_keyword_and_signature_are_normalized_the_same_way(): void
    {
        // 关键词带括号与空格也要收敛：规则「【银行】」应命中签名「银 行」
        $this->makeRule('【银 行】');

        $this->expectException(BusinessException::class);
        app(SmsSignatureService::class)->createForUser($this->makeUser(), '银 行');
    }

    public function test_english_keywords_are_case_insensitive(): void
    {
        $this->makeRule('bank', SmsSignatureBlacklist::MATCH_CONTAINS);

        $this->expectException(BusinessException::class);
        app(SmsSignatureService::class)->createForUser($this->makeUser(), 'CoBank');
    }

    public function test_exact_match_wins_over_contains(): void
    {
        $contains = $this->makeRule('创欧云', SmsSignatureBlacklist::MATCH_CONTAINS);
        $exact = $this->makeRule('创欧云', SmsSignatureBlacklist::MATCH_EXACT);

        $hit = app(SmsSignatureBlacklistService::class)->match('创欧云');

        $this->assertNotNull($hit);
        $this->assertSame((int) $exact->id, (int) $hit->id);
        $this->assertNotSame((int) $contains->id, (int) $hit->id);
    }

    public function test_renaming_signature_into_blacklist_is_rejected(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云测试');

        $this->makeRule('银行');

        $this->expectException(BusinessException::class);
        $service->updateForUser($user, (int) $signature->id, ['name' => '创欧云银行']);
    }

    public function test_same_keyword_allowed_under_different_match_types(): void
    {
        $service = app(SmsSignatureBlacklistService::class);

        $contains = $service->create(['keyword' => '创欧云', 'match_type' => SmsSignatureBlacklist::MATCH_CONTAINS]);
        $exact = $service->create(['keyword' => '创欧云', 'match_type' => SmsSignatureBlacklist::MATCH_EXACT]);

        $this->assertNotSame((int) $contains->id, (int) $exact->id);
    }

    public function test_duplicate_keyword_under_same_match_type_is_rejected(): void
    {
        $service = app(SmsSignatureBlacklistService::class);
        $service->create(['keyword' => '银行', 'match_type' => SmsSignatureBlacklist::MATCH_CONTAINS]);

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('已存在相同关键词');

        $service->create(['keyword' => '【银行】', 'match_type' => SmsSignatureBlacklist::MATCH_CONTAINS]);
    }
}
