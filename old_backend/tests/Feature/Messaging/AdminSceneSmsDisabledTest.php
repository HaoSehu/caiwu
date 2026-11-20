<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Support\MessageTypeCatalog;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\Crypt;
use Illuminate\Support\Facades\DB;
use Tests\TestCase;

/**
 * 管理员通知只保留邮件：管理员账号没有手机号字段，sms 渠道必须下线。
 */
class AdminSceneSmsDisabledTest extends TestCase
{
    use DatabaseTransactions;

    public function test_admin_scenes_do_not_declare_sms(): void
    {
        foreach (MessageTypeCatalog::admin() as $scene => $type) {
            $this->assertNotContains('sms', $type['channels'], '管理员场景仍声明短信：'.$scene);
        }
    }

    public function test_admin_scene_sms_links_and_stored_channels_are_removed(): void
    {
        $smsLinks = DB::table('message_scene_templates')
            ->where('audience', 'admin')
            ->where('channel', 'sms')
            ->whereIn('scene_code', array_keys(MessageTypeCatalog::admin()))
            ->count();
        $this->assertSame(0, $smsLinks);

        $rows = DB::table('message_configurations')
            ->where('audience', 'admin')
            ->whereIn('message_type', array_keys(MessageTypeCatalog::admin()))
            ->get(['configuration_encrypted']);

        foreach ($rows as $row) {
            $config = json_decode(
                Crypt::decryptString((string) $row->configuration_encrypted),
                true,
                512,
                JSON_THROW_ON_ERROR
            );
            $this->assertIsArray($config);
            $this->assertArrayNotHasKey('sms', $config);

            foreach ((array) ($config['_groups'] ?? []) as $group) {
                $this->assertArrayNotHasKey('sms', (array) ($group['configurations'] ?? []));
            }
        }
    }
}
