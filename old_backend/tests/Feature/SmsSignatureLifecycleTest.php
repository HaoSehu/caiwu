<?php

declare(strict_types=1);

namespace Tests\Feature;

use App\Exceptions\BusinessException;
use App\Models\SmsSignature;
use App\Models\User;
use App\Services\Sms\SmsSignatureService;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Tests\TestCase;

/**
 * 签名状态机与发送约束。
 *
 * 两条最容易出错的口径：
 * 1. 只有 approved **且已回填上游签名 ID** 的签名能发送——上游没有创建签名的 API，
 *    平台审核通过不等于上游存在该签名；
 * 2. 任何字段修改都把 approved 打回 pending 并清空审核记录，否则改完名还能继续发，
 *    等于绕过审核。
 */
class SmsSignatureLifecycleTest extends TestCase
{
    use DatabaseTransactions;

    private function makeUser(): User
    {
        $suffix = bin2hex(random_bytes(4));

        return User::query()->create([
            'email' => 'sms-sign-'.$suffix.'@example.test',
            'password' => 'Temp@123456',
            'nickname' => 'sign-'.$suffix,
        ]);
    }

    public function test_create_starts_as_draft_and_normalizes_brackets(): void
    {
        $user = $this->makeUser();

        $signature = app(SmsSignatureService::class)->createForUser($user, '【创欧云】', '备注');

        $this->assertSame(SmsSignature::STATUS_DRAFT, $signature->status);
        $this->assertSame('创欧云', $signature->normalized_name);
        $this->assertSame('【创欧云】', $signature->name);
    }

    public function test_duplicate_normalized_name_is_rejected(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $service->createForUser($user, '创欧云');

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('同名签名');
        $service->createForUser($user, '【创欧云】');
    }

    public function test_same_name_allowed_across_tenants(): void
    {
        $a = $this->makeUser();
        $b = $this->makeUser();
        $service = app(SmsSignatureService::class);

        $service->createForUser($a, '创欧云');
        $signature = $service->createForUser($b, '创欧云');

        $this->assertSame((int) $b->id, (int) $signature->user_id);
    }

    public function test_same_name_retry_reuses_row_after_upstream_failure(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);

        $first = $service->createForUser($user, '创欧云测试', '测试', 'personal', 'website');
        // 模拟「本地已落库，但上游提审失败」：记录留在 pending + provider_status=failed
        $first->forceFill([
            'status' => SmsSignature::STATUS_PENDING,
            'provider_status' => SmsSignature::PROVIDER_STATUS_FAILED,
            'provider_status_text' => '提交失败',
            'provider_reason' => '请选择正确的签名类型',
        ])->save();

        $retry = $service->createForUser($user, '创欧云测试', '第二次说明', 'enterprise', 'app');

        $this->assertSame((int) $first->id, (int) $retry->id);
        $this->assertSame(SmsSignature::STATUS_DRAFT, $retry->status);
        $this->assertSame('enterprise', $retry->channel_type);
        $this->assertSame('app', $retry->sign_type);
        $this->assertSame('第二次说明', $retry->remark);
        $this->assertSame('', (string) $retry->provider_status);
        $this->assertSame('', (string) $retry->provider_reason);
    }

    public function test_same_name_still_rejected_while_upstream_review_pending(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);

        $first = $service->createForUser($user, '创欧云测试');
        $first->forceFill([
            'status' => SmsSignature::STATUS_PENDING,
            'provider_status' => SmsSignature::PROVIDER_STATUS_PENDING,
        ])->save();

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('同名签名');
        $service->createForUser($user, '创欧云测试');
    }

    public function test_submit_moves_draft_to_pending(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云');

        $submitted = $service->submit($user, (int) $signature->id);

        $this->assertSame(SmsSignature::STATUS_PENDING, $submitted->status);
        $this->assertNotNull($submitted->submitted_at);
    }

    public function test_editing_approved_signature_resets_to_pending(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云');
        $service->submit($user, (int) $signature->id);
        $service->approve((int) $signature->id, 'SIGN-001', '创欧云', 1);

        $updated = $service->updateForUser($user, (int) $signature->id, ['name' => '创欧云科技']);

        $this->assertSame(SmsSignature::STATUS_PENDING, $updated->status);
        $this->assertNull($updated->reviewed_at);
        $this->assertSame('', $updated->provider_sign_id);
    }

    public function test_reject_records_reason_and_allows_resubmit(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云');
        $service->submit($user, (int) $signature->id);

        $rejected = $service->reject((int) $signature->id, '签名与主体不一致', 1);
        $this->assertSame(SmsSignature::STATUS_REJECTED, $rejected->status);
        $this->assertSame('签名与主体不一致', $rejected->reject_reason);

        $resubmitted = $service->submit($user, (int) $signature->id);
        $this->assertSame(SmsSignature::STATUS_PENDING, $resubmitted->status);
        $this->assertSame('', $resubmitted->reject_reason);
    }

    public function test_offline_is_terminal_for_sending(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云');
        $service->submit($user, (int) $signature->id);
        $service->approve((int) $signature->id, 'SIGN-001', '创欧云', 1);

        $offline = $service->offline((int) $signature->id, '违规', null);
        $this->assertSame(SmsSignature::STATUS_OFFLINE, $offline->status);

        $this->expectException(BusinessException::class);
        $service->submit($user, (int) $signature->id);
    }

    public function test_approved_without_provider_sign_id_is_not_sendable(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云');
        // 直接置 approved 但不给上游签名 ID：模拟「平台审过了、上游还没建」
        $signature->forceFill([
            'status' => SmsSignature::STATUS_APPROVED,
            'provider_sign_id' => '',
        ])->save();

        $this->assertFalse($signature->fresh()->isSendable());

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('签名不可用');
        $service->resolveForSend($user, (int) $signature->id, null);
    }

    public function test_resolve_for_send_picks_default_signature_when_not_specified(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $first = $service->createForUser($user, '创欧云A');
        $service->submit($user, (int) $first->id);
        $service->approve((int) $first->id, 'SIGN-A', '创欧云A', 1);
        $second = $service->createForUser($user, '创欧云B');
        $service->submit($user, (int) $second->id);
        $service->approve((int) $second->id, 'SIGN-B', '创欧云B', 1);
        $service->setDefault($user, (int) $second->id);

        $resolved = $service->resolveForSend($user, null, null);

        $this->assertSame((int) $second->id, (int) $resolved->id);
    }

    public function test_resolve_for_send_requires_signature_when_no_default(): void
    {
        $user = $this->makeUser();

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('签名不可用');
        app(SmsSignatureService::class)->resolveForSend($user, null, null);
    }

    /**
     * 默认签名因改名重新进入待审后，发送不能就此卡死：
     * 租户往往还有别的已通过签名，应按「可用默认 → 任意可用」降级。
     */
    public function test_resolve_for_send_falls_back_when_default_is_pending(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);

        $default = $service->createForUser($user, '创欧云默认');
        $service->submit($user, (int) $default->id);
        $service->approve((int) $default->id, 'SIGN-D', '创欧云默认', 1);
        $service->setDefault($user, (int) $default->id);

        $other = $service->createForUser($user, '创欧云备用');
        $service->submit($user, (int) $other->id);
        $service->approve((int) $other->id, 'SIGN-O', '创欧云备用', 1);

        // 改名让默认签名回到待审（provider_sign_id 被清空，is_default 保留）
        $service->updateForUser($user, (int) $default->id, ['name' => '创欧云默认改名']);

        $resolved = $service->resolveForSend($user, null, null);

        $this->assertSame((int) $other->id, (int) $resolved->id, '应回落到另一条可用签名，而不是报签名不可用');
    }

    public function test_resolve_for_send_matches_by_normalized_name(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($user, '创欧云');
        $service->submit($user, (int) $signature->id);
        $service->approve((int) $signature->id, 'SIGN-001', '创欧云', 1);

        $resolved = $service->resolveForSend($user, null, '【创欧云】');

        $this->assertSame((int) $signature->id, (int) $resolved->id);
    }

    public function test_cannot_resolve_signature_of_another_tenant(): void
    {
        $owner = $this->makeUser();
        $intruder = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $signature = $service->createForUser($owner, '创欧云');
        $service->submit($owner, (int) $signature->id);
        $service->approve((int) $signature->id, 'SIGN-001', '创欧云', 1);

        $this->expectException(BusinessException::class);
        $service->resolveForSend($intruder, (int) $signature->id, null);
    }

    public function test_delete_allowed_only_for_non_sendable_states(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $approved = $service->createForUser($user, '已通过');
        $service->submit($user, (int) $approved->id);
        $service->approve((int) $approved->id, 'SIGN-001', '已通过', 1);

        $this->expectException(BusinessException::class);
        $this->expectExceptionMessage('先下线');
        $service->deleteForUser($user, (int) $approved->id);
    }

    public function test_only_one_default_signature_per_tenant(): void
    {
        $user = $this->makeUser();
        $service = app(SmsSignatureService::class);
        $a = $service->createForUser($user, '签名甲');
        $b = $service->createForUser($user, '签名乙');

        $service->setDefault($user, (int) $a->id);
        $service->setDefault($user, (int) $b->id);

        $this->assertFalse((bool) $a->fresh()->is_default);
        $this->assertTrue((bool) $b->fresh()->is_default);
    }
}
