package adapter

// 媒体上传桥接适配器的测试。
//
// # 这份测试要钉死的一件事
//
// `StoreMedia` **必须**返回 `mediafiles.NotWiredError()`（`*errs.Error`，
// 501 `PLT_NOT_IMPLEMENTED`），而不是普通 error。
//
// 若返回普通 error，域层会包成「存储并登记失败」再由 `errs.From` 归一成
// 500——把「这个部署没有存储」伪装成服务端故障，客户端会开始无意义重试，
// 运维会按 bug 排查。这条断言就是防止那种回归。
//
// 另外钉死：本适配器**不写任何字节、不碰数据库**（无依赖字段），
// 因此不存在「测试里要清理的副作用」。

import (
	"context"
	"errors"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/mediafiles"
)

// TestNewMediaUploadRepo 构造成功（无可失败的依赖）。
func TestNewMediaUploadRepo(t *testing.T) {
	repo, err := NewMediaUploadRepo()
	if err != nil {
		t.Fatalf("NewMediaUploadRepo: %v", err)
	}
	if repo == nil {
		t.Fatal("构造结果不得为 nil")
	}
}

// TestMediaUploadStoreMediaIsNotImplemented StoreMedia 必须是 501 业务错误。
func TestMediaUploadStoreMediaIsNotImplemented(t *testing.T) {
	repo, err := NewMediaUploadRepo()
	if err != nil {
		t.Fatalf("NewMediaUploadRepo: %v", err)
	}
	file, err := repo.StoreMedia(context.Background(), mediafiles.Upload{
		Actor:       42,
		Filename:    "cover.png",
		ContentType: "image/png",
		SizeBytes:   12,
		Data:        make([]byte, 12),
		Group:       "content",
	})
	if file != nil {
		t.Fatalf("未接入时不得返回任何记录（会变成死链），实际 %+v", file)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("必须返回 *errs.Error，实际 %T（普通 error 会被归一成 500）", err)
	}
	if e.Code != errs.CodePLTNotImplemented {
		t.Fatalf("错误码应为 PLT_NOT_IMPLEMENTED，实际 %q", e.Code)
	}
	if !errors.Is(err, mediafiles.ErrStorageNotWired) {
		t.Error("必须带 ErrStorageNotWired 哨兵（供装配自检与测试断言）")
	}
	if e.Detail == "" {
		t.Error("detail 必须写明缺口（不能只给一个码）")
	}
}

// TestMediaUploadRepoZeroValueStillReturns501 零值适配器同样返回 501（不是 panic）。
//
// 与本仓其它适配器不同：本适配器没有可校验的依赖，零值也是可用状态。
// 写这条用例是为了让「零值 = 未接入」成为一个被断言的事实，而不是
// 依赖「没有人会用零值」这个假设。
func TestMediaUploadRepoZeroValueStillReturns501(t *testing.T) {
	var repo MediaUploadRepo
	if _, err := repo.StoreMedia(context.Background(), mediafiles.Upload{}); err == nil {
		t.Fatal("零值适配器也必须返回错误（501），不得静默成功")
	}
}

// TestMediaUploadRepoImplementsStorage 编译期断言之外，再确认可赋给接口。
func TestMediaUploadRepoImplementsStorage(t *testing.T) {
	repo, _ := NewMediaUploadRepo()
	var s mediafiles.Storage = repo
	if s == nil {
		t.Fatal("适配器必须满足 mediafiles.Storage")
	}
}
