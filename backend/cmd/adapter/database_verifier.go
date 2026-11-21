package adapter

// database 域的装配辅助：把 `backup.FileVerifier` 适配成本域需要的
// `database.FileVerifier`，以及一个「未接线」的下载签名器。
//
// # 为什么需要这两个薄适配器
//
// `internal/platform/database` 刻意不 import `internal/platform/backup`：
// 后者的 `Verifier` 与 `Restorer` 绑在一起，而本域的校验端点只需要
// 「读文件算 sha256」。依赖面越小，替身越难悄悄替换成生产实现。
//
// 装配层（`cmd/api`）两行即可接上：
//
//	h.database, err = database.NewHandler(database.Deps{
//	    Service: dbSvc, ClaimsFrom: claimsFromContext,
//	})
//
// 其中 dbSvc 由 `NewBackgroundTaskRepo(db)` + `background.NewService(...)`
// 与本包的 `NewDatabaseRepo(db)` 组装（详见 `cmd/api/database_wiring.go`
// 的接线清单，协调者按那张清单一次性加齐）。

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/backup"
	"caiwu/reconstruction/internal/platform/database"
)

// DatabaseFileVerifier 把 `backup.FileVerifier` 适配成 `database.FileVerifier`。
//
// 两者形状完全一致，直接嵌入即可；单独成类型的理由是：
//   - 编译期断言让「backup 改了 Verifier 签名」在装配层暴露，而不是在
//     第一个校验请求到来时；
//   - 若将来 backup 的 Verifier 长出方法，本域不会被动获得它（依赖面不扩大）。
type DatabaseFileVerifier struct{}

// 编译期断言。
var _ database.FileVerifier = DatabaseFileVerifier{}

// Sum 计算文件 sha256（委托给 backup.FileVerifier）。
func (DatabaseFileVerifier) Sum(ctx context.Context, path string) (string, error) {
	return backup.FileVerifier{}.Sum(ctx, path)
}

// ErrDownloadSignerNotWired 是「下载签名能力未装配」的哨兵。
//
// 用哨兵而不是直接返回 nil：调用方传 nil 的 Signer 时，`database.Service`
// 自己在 DownloadBackup 里就会拒绝（见 ErrDownloadUnavailable）。本哨兵是给
// 「显式注入一个报错实现」的场景用的——有些装配会走「能力接口必填、但实现
// 报错」的写法（例如退款的权益回收桩）。
var ErrDownloadSignerNotWired = errors.New(
	"adapter: 备份下载签名能力未装配（对象存储 / 预签名 URL 未接入）")

// UnwiredDownloadSigner 是一个 fail-closed 的 DownloadSigner：
// 每次调用都报错，绝不返回伪造地址。
//
// 为什么需要一个类型而不是「传 nil」：传 nil 时错误发生在
// `database.Service.DownloadBackup` 里，detail 是领域文案；注入本类型后，
// 错误原因来自装配层，日志里能直接看出「是没配对象存储」，而不是
// 「签名失败」。
type UnwiredDownloadSigner struct{}

// 编译期断言。
var _ database.DownloadSigner = UnwiredDownloadSigner{}

// Sign 总是返回 ErrDownloadSignerNotWired。
func (UnwiredDownloadSigner) Sign(context.Context, string, string) (string, time.Time, error) {
	return "", time.Time{}, ErrDownloadSignerNotWired
}
