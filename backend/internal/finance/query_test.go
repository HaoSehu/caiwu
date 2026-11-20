package finance

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// fakeQueryRepo 记录收到的查询条件，并返回预置结果。
type fakeQueryRepo struct {
	ServiceLedgerReader
	got     LedgerQuery
	entries []LedgerEntry
	total   int64
	err     error
}

func (f *fakeQueryRepo) Query(_ context.Context, q *LedgerQuery) ([]LedgerEntry, int64, error) {
	f.got = *q
	if f.err != nil {
		return nil, 0, f.err
	}
	return f.entries, f.total, nil
}

func newQuerySvc(t *testing.T) (*LedgerQueryService, *fakeQueryRepo) {
	t.Helper()
	repo := &fakeQueryRepo{}
	s, err := NewLedgerQueryService(repo)
	if err != nil {
		t.Fatalf("NewLedgerQueryService: %v", err)
	}
	return s, repo
}

// TestQueryClientForcesUserID **越权防护**：客户端查询必须以服务端传入的 userID 为准。
func TestQueryClientForcesUserID(t *testing.T) {
	s, repo := newQuerySvc(t)
	q := LedgerQuery{UserID: 999} // 客户端伪造了别人的 ID
	if _, _, err := s.QueryClient(context.Background(), 508, &q); err != nil {
		t.Fatal(err)
	}
	if repo.got.UserID != 508 {
		t.Fatalf("查询的 userID = %d，期望 508（必须以服务端参数为准，不能被客户端覆盖）", repo.got.UserID)
	}
}

// TestQueryClientRejectsZeroUserID 客户端查询必须带 userID。
func TestQueryClientRejectsZeroUserID(t *testing.T) {
	s, _ := newQuerySvc(t)
	if _, _, err := s.QueryClient(context.Background(), 0, &LedgerQuery{}); err == nil {
		t.Fatal("userID 为 0 应报错")
	}
}

// TestQueryAdminAllowsCrossUser 管理端可跨用户查询。
func TestQueryAdminAllowsCrossUser(t *testing.T) {
	s, repo := newQuerySvc(t)
	if _, _, err := s.QueryAdmin(context.Background(), &LedgerQuery{}); err != nil {
		t.Fatal(err)
	}
	if repo.got.UserID != 0 {
		t.Errorf("管理端不限用户时 userID 应为 0，实际 %d", repo.got.UserID)
	}
}

// TestQueryPaginationDefaults 分页参数归一。
func TestQueryPaginationDefaults(t *testing.T) {
	cases := []struct {
		name      string
		in        LedgerQuery
		wantLimit int
		wantOff   int
	}{
		{"默认", LedgerQuery{}, DefaultQueryLimit, 0},
		{"零值", LedgerQuery{Limit: 0}, DefaultQueryLimit, 0},
		{"负值", LedgerQuery{Limit: -5}, DefaultQueryLimit, 0},
		{"超上限", LedgerQuery{Limit: 1000}, MaxQueryLimit, 0},
		{"正常", LedgerQuery{Limit: 50}, 50, 0},
		{"负 offset", LedgerQuery{Limit: 10, Offset: -3}, 10, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, repo := newQuerySvc(t)
			if _, _, err := s.QueryAdmin(context.Background(), &tc.in); err != nil {
				t.Fatal(err)
			}
			if repo.got.Limit != tc.wantLimit {
				t.Errorf("limit = %d，期望 %d", repo.got.Limit, tc.wantLimit)
			}
			if repo.got.Offset != tc.wantOff {
				t.Errorf("offset = %d，期望 %d", repo.got.Offset, tc.wantOff)
			}
		})
	}
}

// TestQueryTimeRangeValidation 时间范围起点不得晚于终点。
func TestQueryTimeRangeValidation(t *testing.T) {
	s, _ := newQuerySvc(t)
	from := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC) // 早于 from

	_, _, err := s.QueryAdmin(context.Background(), &LedgerQuery{From: &from, To: &to})
	if err == nil {
		t.Fatal("起止时间颠倒应报错")
	}
	if !strings.Contains(err.Error(), "起点必须早于终点") {
		t.Errorf("文案: %v", err)
	}
}

// TestQueryEventTypeValidation 未登记的事件类型应拒绝（防止拼错导致查空）。
func TestQueryEventTypeValidation(t *testing.T) {
	s, _ := newQuerySvc(t)
	_, _, err := s.QueryAdmin(context.Background(), &LedgerQuery{EventType: EventType("typo")})
	if err == nil {
		t.Fatal("未登记的事件类型应报错")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINAmountInvalid {
		t.Errorf("错误码不符: %v", err)
	}
}

// TestQueryEmptyResultReturnsEmptySlice 空结果返回空切片而非 nil（JSON 序列化为 []）。
func TestQueryEmptyResultReturnsEmptySlice(t *testing.T) {
	s, repo := newQuerySvc(t)
	repo.entries = nil
	entries, _, err := s.QueryAdmin(context.Background(), &LedgerQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if entries == nil {
		t.Fatal("应返回空切片而非 nil")
	}
	if len(entries) != 0 {
		t.Errorf("应为空，实际 %d 条", len(entries))
	}
}

// TestQueryPropagatesRepoError 仓储错误必须传播。
func TestQueryPropagatesRepoError(t *testing.T) {
	s, repo := newQuerySvc(t)
	boom := errors.New("db down")
	repo.err = boom
	_, _, err := s.QueryAdmin(context.Background(), &LedgerQuery{})
	if !errors.Is(err, boom) {
		t.Fatalf("应传播仓储错误，实际 %v", err)
	}
}

// TestNewLedgerQueryServiceRejectsNil nil 仓储必须报错。
func TestNewLedgerQueryServiceRejectsNil(t *testing.T) {
	if _, err := NewLedgerQueryService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}
