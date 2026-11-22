package finance

// 滞留支付查询与新客户日报的测试。
//
// 四类覆盖：成功路径、参数校验、依赖故障、边界。
// **重放执行本身不在本文件测**：它属于 billing 的 MixPaymentService，
// 已在 mix_payment_test.go 覆盖；本域只负责「能否重放」的判定。

import (
	"context"
	"errors"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// stubPendingRepo 是 PendingRestoreRepository 的替身。
type stubPendingRepo struct {
	items    []PendingRestore
	detail   *PendingRestoreDetail
	listErr  error
	getErr   error
	gotLimit int32
	gotOff   int32
}

func (s *stubPendingRepo) ListPending(_ context.Context, limit, offset int32) ([]PendingRestore, int64, error) {
	s.gotLimit, s.gotOff = limit, offset
	if s.listErr != nil {
		return nil, 0, s.listErr
	}
	return s.items, int64(len(s.items)), nil
}

func (s *stubPendingRepo) Get(_ context.Context, _ uint64) (*PendingRestoreDetail, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.detail, nil
}

// TestStuckPaymentListPassesPaging 分页参数原样传给仓储。
func TestStuckPaymentListPassesPaging(t *testing.T) {
	repo := &stubPendingRepo{items: []PendingRestore{{ID: 1, AmountCents: 100}}}
	svc, err := NewStuckPaymentService(repo)
	if err != nil {
		t.Fatal(err)
	}
	items, total, err := svc.List(context.Background(), 20, 40)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.gotLimit != 20 || repo.gotOff != 40 {
		t.Fatalf("分页未透传: limit=%d offset=%d", repo.gotLimit, repo.gotOff)
	}
	if len(items) != 1 || total != 1 {
		t.Fatalf("items/total = %d/%d", len(items), total)
	}
}

// TestStuckPaymentListRejectsBadPaging 非法分页在发 SQL 前拒绝。
func TestStuckPaymentListRejectsBadPaging(t *testing.T) {
	svc, _ := NewStuckPaymentService(&stubPendingRepo{})
	for _, c := range []struct{ limit, off int32 }{
		{0, 0}, {-1, 0}, {MaxQueryLimit + 1, 0}, {20, -1},
	} {
		if _, _, err := svc.List(context.Background(), c.limit, c.off); err == nil {
			t.Fatalf("limit=%d offset=%d 应被拒", c.limit, c.off)
		}
	}
}

// TestStuckPaymentListPropagatesRepoError 仓储故障必须冒泡，不得返回空列表。
func TestStuckPaymentListPropagatesRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc, _ := NewStuckPaymentService(&stubPendingRepo{listErr: boom})
	if _, _, err := svc.List(context.Background(), 20, 0); !errors.Is(err, boom) {
		t.Fatalf("应返回仓储错误，实际 %v", err)
	}
}

// TestStuckPaymentDetailRejectsReplayed 已闭环的记录必须拒绝重放。
func TestStuckPaymentDetailRejectsReplayed(t *testing.T) {
	now := time.Now().UTC()
	svc, _ := NewStuckPaymentService(&stubPendingRepo{
		detail: &PendingRestoreDetail{
			PendingRestore: PendingRestore{ID: 5, AmountCents: 100},
			Ref:            "bal-abc",
			ReplayedAt:     &now,
		},
	})
	if _, err := svc.Detail(context.Background(), 5); err == nil {
		t.Fatal("已闭环记录不得重放")
	}
}

// TestStuckPaymentDetailAllowsPending 未闭环记录返回完整详情（含 ref）。
func TestStuckPaymentDetailAllowsPending(t *testing.T) {
	svc, _ := NewStuckPaymentService(&stubPendingRepo{
		detail: &PendingRestoreDetail{
			PendingRestore: PendingRestore{ID: 5, AmountCents: 250},
			Ref:            "bal-xyz",
		},
	})
	d, err := svc.Detail(context.Background(), 5)
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if d.Ref != "bal-xyz" || d.AmountCents != 250 {
		t.Fatalf("详情字段有误: %+v", d)
	}
}

// TestStuckPaymentDetailRejectsZeroID 零 ID 在发 SQL 前拒绝。
func TestStuckPaymentDetailRejectsZeroID(t *testing.T) {
	svc, _ := NewStuckPaymentService(&stubPendingRepo{})
	if _, err := svc.Detail(context.Background(), 0); err == nil {
		t.Fatal("ID=0 应被拒")
	}
}

// TestStuckPaymentDetailNotFound 不存在映射到域哨兵。
func TestStuckPaymentDetailNotFound(t *testing.T) {
	svc, _ := NewStuckPaymentService(&stubPendingRepo{getErr: ErrPendingRestoreNotFound})
	if _, err := svc.Detail(context.Background(), 9); !errors.Is(err, ErrPendingRestoreNotFound) {
		t.Fatalf("应返回 NotFound 哨兵，实际 %v", err)
	}
}

// TestNewCustomerServiceNilRepoFailsClosed 构造期拒绝 nil 仓储。
func TestNewCustomerServiceNilRepoFailsClosed(t *testing.T) {
	if _, err := NewNewCustomerReportService(nil); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
}

// stubNewCustomerRepo 是日报仓储替身。
type stubNewCustomerRepo struct {
	days           []NewCustomerDay
	err            error
	gotFrom, gotTo time.Time
}

func (s *stubNewCustomerRepo) CountByDay(_ context.Context, from, to time.Time) ([]NewCustomerDay, error) {
	s.gotFrom, s.gotTo = from, to
	if s.err != nil {
		return nil, s.err
	}
	return s.days, nil
}

// TestNewCustomerDailyIsHalfOpenInterval 闭区间入参转成半开区间（to + 1 天）。
func TestNewCustomerDailyIsHalfOpenInterval(t *testing.T) {
	repo := &stubNewCustomerRepo{days: []NewCustomerDay{{Day: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Total: 3}}}
	svc, _ := NewNewCustomerReportService(repo)
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if _, err := svc.Daily(context.Background(), from, to); err != nil {
		t.Fatalf("Daily: %v", err)
	}
	wantTo := to.AddDate(0, 0, 1)
	if !repo.gotTo.Equal(wantTo) {
		t.Fatalf("to 应加一天（半开区间），实际 %v 期望 %v", repo.gotTo, wantTo)
	}
}

// TestNewCustomerDailyRejectsInvertedRange 起始晚于结束必须 422。
func TestNewCustomerDailyRejectsInvertedRange(t *testing.T) {
	svc, _ := NewNewCustomerReportService(&stubNewCustomerRepo{})
	from := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	_, err := svc.Daily(context.Background(), from, to)
	if err == nil {
		t.Fatal("倒置区间应被拒")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码应为校验失败，实际 %v", err)
	}
}

// TestNewCustomerDailyPropagatesError 仓储故障冒泡。
func TestNewCustomerDailyPropagatesError(t *testing.T) {
	boom := errors.New("db down")
	svc, _ := NewNewCustomerReportService(&stubNewCustomerRepo{err: boom})
	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	if _, err := svc.Daily(context.Background(), from, to); !errors.Is(err, boom) {
		t.Fatalf("应返回仓储错误，实际 %v", err)
	}
}
