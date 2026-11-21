package adapter

// services 域的插件调用客户端装配（VNC 票据 / NAT 规则）。
//
// # 为什么要单独一个构造函数
//
// `plugincall.Client` 的构造需要三样东西：
//
//	1. 一个 `SecretResolver`（凭据从 `platform_secrets` 解密）；
//	2. 凭据附加风格（Bearer / Header / Query）；
//	3. HTTP 客户端（plugincall 自带连接池实现）。
//
// 把它们散落在 `cmd/api` 的装配函数里，会让「VNC/NAT 端点是否带凭据」
// 成为一个只能靠读装配代码回答的问题。集中在这里，装配处只需一行。
//
// # fail-closed 的三层
//
//  1. `db` 为 nil → 拒绝（凭据无处读取）；
//  2. `APP_KEY` 为空/非法 → 拒绝（**不能**退化成「发无凭据请求」：
//     那会让插件回 401，而真正原因是部署缺密钥）；
//  3. `plugincall.NewClient` 的 nil resolver 检查（本函数已保证非 nil）。
//
// # 与 power.go 的关系
//
// power/password 两个端点用的是同一个 `plugincall.Client` 类型；本函数
// 返回的就是它，因此装配层可以**共用一个实例**（连接池共享），也可以各建
// 一个（凭据风格不同时）。本函数不缓存实例——调用方决定生命周期。

import (
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/platform/plugincall"
)

// ServicesPluginClientOptions 是插件客户端的构造参数。
type ServicesPluginClientOptions struct {
	// DB 必填：凭据从 `platform_secrets` 读。
	DB *sql.DB
	// AppKey 是 Laravel `APP_KEY`（形如 `base64:...`）。必填。
	AppKey string
	// Style 是凭据附加风格；空串 = Bearer。
	Style string
	// CredentialHeader 是 Style=header 时的头名；空串 = plugincall 默认值。
	CredentialHeader string
	// CredentialParam 是 Style=query 时的参数名；空串 = plugincall 默认值。
	CredentialParam string
}

// NewServicesPluginClient 构造 VNC/NAT 端点使用的插件客户端。
//
// 返回的客户端**可并发共享**（内部 http.Client 有连接池），并且**不含**
// 任何明文凭据：凭据在每次 `Do` 时经 SecretResolver 解密一次、用完即弃。
func NewServicesPluginClient(opts *ServicesPluginClientOptions) (*plugincall.Client, error) {
	if opts == nil {
		return nil, errors.New("adapter: ServicesPluginClientOptions 不能为 nil")
	}
	if opts.DB == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（插件凭据无处读取）")
	}
	cipher, err := NewLaravelCryptCipher(opts.AppKey)
	if err != nil {
		// 不把 err 原文再包一层：NewLaravelCryptCipher 的文案已说明是 APP_KEY 问题，
		// 而这里再包会让调用方以为还有别的配置要查。
		return nil, fmt.Errorf("adapter: 构造插件凭据解密器失败（VNC/NAT 无法调用上游）: %w", err)
	}
	secrets, err := NewPluginSecretRepo(opts.DB, cipher)
	if err != nil {
		return nil, err
	}

	style := plugincall.CredentialStyle(opts.Style)
	if style == "" {
		style = plugincall.StyleBearer
	}
	client, err := plugincall.NewClient(plugincall.Options{
		Secrets:          secrets,
		Style:            style,
		CredentialHeader: opts.CredentialHeader,
		CredentialParam:  opts.CredentialParam,
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 构造插件调用客户端失败: %w", err)
	}
	return client, nil
}
