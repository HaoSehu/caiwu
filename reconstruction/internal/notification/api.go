package notification

// 本文件是 **notification 域的唯一导出面**（域隔离硬规则第 6 条：每域只经 api.go 导出）。
//
// 其它域只能依赖本包的公开符号，不得 import 本域的子目录（本域当前没有子包，
// 但规则仍然成立：新增子包时不得被跨域引用）。
//
// 对外能力分三组：
//
//	模板：TemplateService.Resolve / ResolveForScene / Render
//	投递：DeliveryService.Enqueue / Claim / Complete / RecoverExpired
//	仓储契约：TemplateRepository / DeliveryRepository（由 `cmd/` 用 db/gen 适配注入）
//
// 消费方**不需要**本域的实现：支付成功等事件经 `platform/contract` 的
// 领域事件进入 Outbox，再由投递 worker 调用本服务。反向同步调用（如
// 「这个用户能不能收到营销短信」）由消费方在自己包里定义接口，本域不反向依赖。

import "context"

// DeliveryNotifier 是供其它域（经 `cmd/` 注入）使用的**入队**能力。
//
// 只暴露入队，不暴露领取/完成：worker 是本域自己的进程内组件，
// 把它开放给其它域等于允许别人改写投递状态机。
type DeliveryNotifier interface {
	Enqueue(ctx context.Context, in EnqueueInput) (*EnqueueResult, error)
}

// 编译期断言：服务实现对外接口，防止重命名后接口悄悄失去实现。
var _ DeliveryNotifier = (*DeliveryService)(nil)

// TemplateRenderer 是模板渲染能力（供管理端预览与投递 worker 使用）。
type TemplateRenderer interface {
	Resolve(ctx context.Context, channel Channel, code string) (*Template, error)
	Render(t *Template, vars map[string]string) (*Rendered, error)
}

var _ TemplateRenderer = (*TemplateService)(nil)
