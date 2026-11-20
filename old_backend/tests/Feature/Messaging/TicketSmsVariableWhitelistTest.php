<?php

declare(strict_types=1);

namespace Tests\Feature\Messaging;

use App\Support\MessageTypeCatalog;
use Illuminate\Foundation\Testing\DatabaseTransactions;
use Illuminate\Support\Facades\DB;
use Tests\TestCase;

/**
 * 工单短信模板占位符必须落在场景变量白名单内。
 *
 * MessageVariables::resolve() 只保留场景声明的变量；模板用了白名单外的
 * 变量（如 100023 的 {subject}）会被渲染成空字符串。这里锁死三条工单短信。
 */
class TicketSmsVariableWhitelistTest extends TestCase
{
    use DatabaseTransactions;

    public function test_ticket_sms_template_variables_are_declared_by_scenes(): void
    {
        $cases = [
            'ticket_opened' => ['100023'],
            'ticket_replied' => ['100024'],
            'ticket_pending_reminder' => ['100063'],
        ];

        foreach ($cases as $scene => $codes) {
            $allowed = MessageTypeCatalog::get('customer', $scene)['variables'];

            foreach ($codes as $code) {
                $variables = $this->templateVariables($code);
                $missing = array_values(array_diff($variables, $allowed));
                $this->assertSame([], $missing, sprintf(
                    '场景 %s 缺少短信模板 %s 的变量：%s',
                    $scene,
                    $code,
                    implode('、', $missing)
                ));
            }
        }
    }

    public function test_all_customer_sms_scenes_declare_template_variables(): void
    {
        foreach (MessageTypeCatalog::customer() as $scene => $type) {
            if (! in_array('sms', $type['channels'], true)) {
                continue;
            }

            $allowed = $type['variables'];
            $codes = DB::table('message_scene_templates')
                ->where('audience', 'customer')
                ->where('scene_code', $scene)
                ->where('channel', 'sms')
                ->pluck('template_code')
                ->all();

            foreach ($codes as $code) {
                $missing = array_values(array_diff($this->templateVariables((string) $code), $allowed));
                $this->assertSame([], $missing, sprintf(
                    '场景 %s 缺少短信模板 %s 的变量：%s',
                    $scene,
                    $code,
                    implode('、', $missing)
                ));
            }
        }
    }

    /**
     * @return list<string>
     */
    private function templateVariables(string $code): array
    {
        $template = DB::table('notification_templates')
            ->where('channel', 'sms')
            ->where('code', $code)
            ->first(['content', 'variables_json']);

        if ($template === null) {
            return [];
        }

        $declared = is_string($template->variables_json)
            ? (array) json_decode($template->variables_json, true, 512, JSON_THROW_ON_ERROR)
            : [];

        preg_match_all(
            '/\{\{\s*([a-zA-Z0-9_]+)\s*\}\}|(?<!\{)\{([a-zA-Z0-9_]+)\}(?!\})/u',
            (string) $template->content,
            $matches
        );
        $fromContent = array_merge($matches[1] ?? [], $matches[2] ?? []);

        return array_values(array_unique(array_filter(
            array_merge($declared, array_map('strval', $fromContent)),
            static fn (string $name): bool => $name !== ''
        )));
    }
}
