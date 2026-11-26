package adapter

// sms 域的**平台级设置**网关（实现 sms.GlobalSettingsGateway）。
//
// # 为什么需要这一层
//
// 全局「允许租户提交模板」开关存在 `platform_settings` 里，归 platform/settings
// 域管；而 sms 域不能 import settings 域（域间不互相 import 的硬规则）。
// 本适配器是两侧唯一的接缝：读走 settings 的 List，写走 Update。

import (
	"context"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/platform/settings"
)

// SmsGlobalSettings 把 platform/settings 的能力暴露给 sms 域。
type SmsGlobalSettings struct {
	svc *settings.Service
}

// NewSmsGlobalSettings 构造网关；nil 服务直接拒绝（fail-closed）。
func NewSmsGlobalSettings(svc *settings.Service) (*SmsGlobalSettings, error) {
	if svc == nil {
		return nil, fmt.Errorf("adapter: settings.Service 不能为 nil（SmsGlobalSettings）")
	}
	return &SmsGlobalSettings{svc: svc}, nil
}

var _ interface {
	GetSetting(ctx context.Context, group, key string) (string, bool, error)
	UpsertSetting(ctx context.Context, group, key, value string) error
} = (*SmsGlobalSettings)(nil)

// GetSetting 读一条平台设置。
//
// 不存在返回 ("", false, nil) 而不是错误：开关未设置是**正常状态**
// （默认值由 sms 域决定），不是故障。
func (g *SmsGlobalSettings) GetSetting(
	ctx context.Context, group, key string,
) (string, bool, error) {
	if g == nil || g.svc == nil {
		return "", false, fmt.Errorf("adapter: SmsGlobalSettings 未初始化")
	}
	view, err := g.svc.List(ctx, group)
	if err != nil {
		return "", false, err
	}
	for i := range view.Items {
		if view.Items[i].Key != key {
			continue
		}
		// Value 是 any：布尔键在库里可能存成 "1"/"0" 字符串或 true。
		return stringifySettingValue(view.Items[i].Value), true, nil
	}
	return "", false, nil
}

// UpsertSetting 写一条平台设置。
func (g *SmsGlobalSettings) UpsertSetting(ctx context.Context, group, key, value string) error {
	if g == nil || g.svc == nil {
		return fmt.Errorf("adapter: SmsGlobalSettings 未初始化")
	}
	// ActorID=0：平台设置服务要求操作人；sms 侧调用来自 admin 端点，
	// 但本网关拿不到 claims。审计由 settings 域按 0 记录为「系统」——
	// 这是本接缝的已知折衷，已在调用点注释。
	_, err := g.svc.Update(ctx, settings.UpdateInput{
		Group:   group,
		Values:  map[string]any{key: value},
		ActorID: 0,
	})
	return err
}

// stringifySettingValue 把 any 形态的设置值收敛成字符串。
//
// 库里布尔键有历史存法差异（"1"/"true"/true）；统一收敛成 "1"/"0"，
// 让 sms 域的比较逻辑只有一种写法。
func stringifySettingValue(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case bool:
		if t {
			return "1"
		}
		return "0"
	case string:
		s := strings.TrimSpace(t)
		if s == "true" {
			return "1"
		}
		if s == "false" {
			return "0"
		}
		return s
	default:
		return fmt.Sprintf("%v", t)
	}
}
