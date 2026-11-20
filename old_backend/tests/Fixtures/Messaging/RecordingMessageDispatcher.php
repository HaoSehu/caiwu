<?php

declare(strict_types=1);

namespace Tests\Fixtures\Messaging;

use App\Services\Messaging\MessageDispatcher;
use RuntimeException;

/**
 * 记录型调度器：只记录目标并可按邮箱模拟失败，不落库、不外发。
 */
final class RecordingMessageDispatcher extends MessageDispatcher
{
    /** @var list<array{email: string, scene: string}> */
    public array $sent = [];

    /** @var list<string> */
    public array $failingEmails = [];

    public function __construct() {}

    public function sendNow(
        string $eventKey,
        string $scene,
        string $businessType,
        int $businessId,
        array $recipients,
        array $variables,
        string $audience = 'customer',
        string $templateCode = '',
        array $channels = [],
    ): bool {
        $email = (string) ($recipients[0]['email'] ?? '');
        if (in_array($email, $this->failingEmails, true)) {
            throw new RuntimeException('邮件通知未启用');
        }

        $this->sent[] = ['email' => $email, 'scene' => $scene];

        return true;
    }
}
