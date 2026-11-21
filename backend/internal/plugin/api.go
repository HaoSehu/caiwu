package plugin

// 本文件是本域的**对外导出面清单**（供审计与装配层核对）。
//
// 《重构任务文档》第一节域隔离硬规则：其它域只能 import `internal/plugin`
// （本包根），不得 import 其子目录；`cmd/adapter` 只实现这里声明的接口。
// 把导出符号集中列在一个文件里，便于审计「这个域暴露了什么」——
// 尤其是本域的敏感面：凭据与密文**不在**导出面里。
//
// # 本批对外导出的符号
//
//	模型：Plugin / Config / ConfigField / ConfigView / RuntimeLog /
//	      RuntimeLogQuery / RuntimeLogPage / Summary /
//	      StatusChange / Status / RuntimeLogStatus
//	枚举：DomainPayment / DomainVerification / DomainCaptcha / DomainMail /
//	      DomainSMS / DomainUpstream / DomainAddons /
//	      StatusDisabled / StatusEnabled /
//	      LogStatusOK / LogStatusFailed / LogStatusTimeout
//	函数：AllDomains / IsValidDomain / RequiresSingleEnabled /
//	      MapStoredStatus / StoredStatusAliases / ParseCapabilities /
//	      NewService / NewHandler / WithTasks
//	方法：(*Service).List / .GetConfig / .UpdateConfig /
//	      .UpdateStatus / .ListRuntimeLogs /
//	      .RequestUpgrade / .RequestScan
//	      (*Handler).MountAdmin / .Routes
//	接口：Repository / Writer / Tasks
//	错误：ErrNotFound / ErrDomainConflict / ErrSecretWriteUnsupported /
//	      ErrConfigRequiredMissing / ErrUnknownField / ErrInvalidDomain /
//	      ErrManifestSourceUndefined /
//	      CodePLGDomainConflict（本地错误码，见 http.go 文件头）
//	依赖：Deps / Option
//
// # 刻意**不**导出的
//
//   - 任何带密文的类型或字段：`secret_json` 的读写都不在本批能力范围内
//     （Go 侧没有加密实现）。`Config` 只有 `SecretConfigured` 布尔投影。
//   - `schemaItem` / `parseConfigSchema` / `isBlankValue` / `previewValue`：
//     它们是本包的内部展示规则，外部不需要也不应该依赖其形状。
//   - `scanTaskPayload` / `upgradeTaskPayload` / `scanDedupeKey` /
//     `upgradeDedupeKey` / `executeTask` / `goDispatch`：
//     任务参数与执行体是内部实现，清单真源裁决后其形状会变。
//     **去重键的拼法也不导出**：它是本域与任务表之间的约定，
//     外部依赖它会让「改键格式」变成跨域破坏性变更。
//   - `writeProblemWithStatus` / `pathID` / `decodeJSONBody`：传输层细节。
//
// # 装配清单（协调者用）
//
//	repo, err := adapter.NewPluginRepo(db)                       // cmd/adapter/plugin.go
//	taskRepo, err := adapter.NewBackgroundTaskRepo(db)           // cmd/adapter/background_tasks.go
//	taskSvc, err := background.NewService(taskRepo, nil)         // internal/platform/background
//	svc,  err := plugin.NewService(repo, repo, plugin.WithTasks(taskSvc))
//	h,    err := plugin.NewHandler(plugin.Deps{
//	                 Service:    svc,
//	                 ClaimsFrom: claimsFromContext,              // cmd/api 现有 helper
//	             })
//	// 路由：/admin 组内（requireAuth(authz.TypAdmin) + captureClaims 之后）
//	h.MountAdmin(r)
//	// 路由表：cmd/api/routes.go 的 apiRoutes 需加 7 条，auth=authAdmin，wired=true
//	// probeCovered：加 `handlers.plugin.MountAdmin(r)`
//	// apiHandlers 需新增字段 plugin *plugin.Handler（buildHandlers 里构造）
//
// # 升级/扫描的执行体是显式桩（见 tasks.go 文件头）
//
// 两个端点受理任务后，worker 认领即失败，原因固定为
// ErrManifestSourceUndefined。**不要**为了「让前端看到成功」把 Fail 改成
// Complete：没有清单真源，任何「扫描完成、未发现篡改」都是编造的结论，
// 而这类结论会被用来做安全判断。
