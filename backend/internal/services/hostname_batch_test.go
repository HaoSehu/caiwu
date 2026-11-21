package services

// 批量主机名用例单测。
//
// 重点：
//  1. **部分成功**——一条失败不影响其它条（202 的语义）；
//  2. **未变化计为 accepted**——幂等重放应得到同样的回执；
//  3. **重复 service_id 整批拒绝**——否则「后者覆盖前者」会让运营以为两条都生效；
//  4. **审计失败不影响业务结果**——写库已完成，改 500 只会诱发无效重试。

import (
	"context"
	"errors"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// stubAuditor 是 AuditWriter 替身。
type stubAuditor struct {
	calls    int
	changed  []uint64
	accepted int
	rejected int
	err      error
}

func (a *stubAuditor) RecordBatchHostnameChange(
	_ context.Context, _ uint64, _ string, accepted, rejected int, changed []uint64,
) error {
	a.calls++
	a.accepted = accepted
	a.rejected = rejected
	a.changed = append([]uint64(nil), changed...)
	return a.err
}

// newBatchUC 构造批量用例。
// newBatchUC 构造批量用例。
//
// 参数类型是接口而不是 `*stubAuditor`：传 `(*stubAuditor)(nil)` 会得到一个
// **非 nil 的接口值**（typed-nil 陷阱），让「未接线审计」的分支永远走不到，
// 而 nil 解引用会在第一个请求上 panic。
func newBatchUC(t *testing.T, repo *memServices, w *memWriter, a AuditWriter) *HostnameBatchUseCase {
	t.Helper()
	uc, err := NewHostnameBatchUseCase(repo, w, fixedClock(), a)
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	return uc
}

// TestBatchHostnamePartialSuccess 一条失败不影响其它条。
func TestBatchHostnamePartialSuccess(t *testing.T) {
	a := &stubAuditor{}
	w := &memWriter{}
	uc := newBatchUC(t, newMemServices(testService(1), testService(2)), w, a)

	res, err := uc.Batch(context.Background(), &BatchInput{
		ActorID: 9, ActorName: "admin:9",
		Items: []HostnameItem{
			{ServiceID: 1, Hostname: "web-01"},
			{ServiceID: 404, Hostname: "missing"}, // 不存在
			{ServiceID: 2, Hostname: "bad host"},  // 格式非法
		},
	})
	if err != nil {
		t.Fatalf("部分失败不应整批报错: %v", err)
	}
	if res.Accepted != 1 || res.Rejected != 2 {
		t.Fatalf("应 1 成功 2 失败，实际 accepted=%d rejected=%d", res.Accepted, res.Rejected)
	}
	if len(res.Errors) != 2 {
		t.Fatalf("应有 2 条错误，实际 %d", len(res.Errors))
	}
	if res.Errors[0].ServiceID != 404 {
		t.Errorf("错误项应带定位 ID，实际 %d", res.Errors[0].ServiceID)
	}
	if len(w.setCalls) != 1 || w.setCalls[0].hostname != "web-01" {
		t.Errorf("只应写入合法那一条，实际 %+v", w.setCalls)
	}
}

// TestBatchHostnameUnchangedIsAccepted 值未变化按 accepted 计（幂等）。
func TestBatchHostnameUnchangedIsAccepted(t *testing.T) {
	svc := testService(1)
	svc.ProvisionData = []byte(`{"custom_hostname":"web-01"}`)
	w := &memWriter{}
	uc := newBatchUC(t, newMemServices(svc), w, nil)

	res, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{{ServiceID: 1, Hostname: "web-01"}},
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if res.Accepted != 1 || res.Rejected != 0 {
		t.Fatalf("未变化应 accepted，实际 accepted=%d rejected=%d", res.Accepted, res.Rejected)
	}
	if len(w.setCalls) != 0 {
		t.Errorf("未变化不应写库，实际 %+v", w.setCalls)
	}
	if res.Items[0].Changed {
		t.Error("未变化时 Changed 应为 false")
	}
}

// TestBatchHostnameClear 空主机名 = 清空。
func TestBatchHostnameClear(t *testing.T) {
	svc := testService(1)
	svc.ProvisionData = []byte(`{"custom_hostname":"web-01","other":"keep"}`)
	w := &memWriter{}
	uc := newBatchUC(t, newMemServices(svc), w, nil)

	res, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{{ServiceID: 1, Hostname: "   "}},
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if res.Accepted != 1 || res.Items[0].Hostname != "" {
		t.Errorf("清空应成功且 hostname 为空，实际 %+v", res)
	}
	if len(w.clearCalls) != 1 || w.clearCalls[0] != 1 {
		t.Errorf("应调用 ClearCustomHostname，实际 %+v", w.clearCalls)
	}
	if len(w.setCalls) != 0 {
		t.Errorf("清空不应走 Set，实际 %+v", w.setCalls)
	}
}

// TestBatchHostnameRejectsDuplicate 重复 service_id → 422 整批拒绝。
func TestBatchHostnameRejectsDuplicate(t *testing.T) {
	uc := newBatchUC(t, newMemServices(testService(1)), &memWriter{}, nil)
	_, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{
			{ServiceID: 1, Hostname: "a"},
			{ServiceID: 1, Hostname: "b"},
		},
	})
	mustCode(t, err, errs.CodePLTValidationFailed)
	if !strings.Contains(errs.As(err).Detail, "出现了多次") {
		t.Errorf("错误应说明重复，实际 %q", errs.As(err).Detail)
	}
}

// TestBatchHostnameRejectsEmptyItems 空 items → 422。
func TestBatchHostnameRejectsEmptyItems(t *testing.T) {
	uc := newBatchUC(t, newMemServices(), &memWriter{}, nil)
	_, err := uc.Batch(context.Background(), &BatchInput{})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestBatchHostnameRejectsTooMany 超过 200 条 → 422。
func TestBatchHostnameRejectsTooMany(t *testing.T) {
	items := make([]HostnameItem, 0, MaxHostnameBatchItems+1)
	for i := 0; i <= MaxHostnameBatchItems; i++ {
		//nolint:gosec // G115: i 是循环下标（0..200），转 uint64 不会溢出
		items = append(items, HostnameItem{ServiceID: uint64(i + 1), Hostname: "h"})
	}
	uc := newBatchUC(t, newMemServices(), &memWriter{}, nil)
	_, err := uc.Batch(context.Background(), &BatchInput{Items: items})
	mustCode(t, err, errs.CodePLTValidationFailed)
}

// TestBatchHostnameTerminatedRejected 终止态服务逐条 rejected。
func TestBatchHostnameTerminatedRejected(t *testing.T) {
	svc := testService(1)
	svc.Status = StatusTerminated
	uc := newBatchUC(t, newMemServices(svc), &memWriter{}, nil)

	res, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{{ServiceID: 1, Hostname: "web-01"}},
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if res.Rejected != 1 || res.Accepted != 0 {
		t.Fatalf("终止态应 rejected，实际 %+v", res)
	}
}

// TestBatchHostnameReadFailureIs500 批量读失败整批 500。
func TestBatchHostnameReadFailureIs500(t *testing.T) {
	repo := newMemServices()
	repo.manyErr = errors.New("db down")
	uc := newBatchUC(t, repo, &memWriter{}, nil)
	_, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{{ServiceID: 1, Hostname: "web-01"}},
	})
	if err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("应上抛仓储错误，实际 %v", err)
	}
}

// TestBatchHostnameWriteFailurePerItem 单条写失败入 errors[]，不中断整批。
func TestBatchHostnameWriteFailurePerItem(t *testing.T) {
	w := &memWriter{err: errors.New("write failed")}
	uc := newBatchUC(t, newMemServices(testService(1), testService(2)), w, nil)

	res, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{
			{ServiceID: 1, Hostname: "a"},
			{ServiceID: 2, Hostname: "b"},
		},
	})
	if err != nil {
		t.Fatalf("单条写失败不应整批报错: %v", err)
	}
	if res.Rejected != 2 {
		t.Fatalf("两条都应 rejected，实际 %+v", res)
	}
}

// TestBatchHostnameAuditsChangedOnly 只把实际变更的服务写进审计。
func TestBatchHostnameAuditsChangedOnly(t *testing.T) {
	a := &stubAuditor{}
	svc1 := testService(1)
	svc1.ProvisionData = []byte(`{"custom_hostname":"same"}`)
	uc := newBatchUC(t, newMemServices(svc1, testService(2)), &memWriter{}, a)

	_, err := uc.Batch(context.Background(), &BatchInput{
		ActorID: 9, ActorName: "admin:9",
		Items: []HostnameItem{
			{ServiceID: 1, Hostname: "same"}, // 未变化
			{ServiceID: 2, Hostname: "new"},  // 变更
		},
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	if a.calls != 1 {
		t.Fatalf("应写一次审计，实际 %d", a.calls)
	}
	if len(a.changed) != 1 || a.changed[0] != 2 {
		t.Errorf("审计应只含实际变更的服务 2，实际 %+v", a.changed)
	}
	if a.accepted != 2 || a.rejected != 0 {
		t.Errorf("审计计数错误: %+v", a)
	}
}

// TestBatchHostnameAuditFailureDoesNotFailBatch 审计失败不影响业务结果。
func TestBatchHostnameAuditFailureDoesNotFailBatch(t *testing.T) {
	a := &stubAuditor{err: errors.New("audit down")}
	uc := newBatchUC(t, newMemServices(testService(1)), &memWriter{}, a)

	res, err := uc.Batch(context.Background(), &BatchInput{
		ActorID: 9, ActorName: "admin:9",
		Items: []HostnameItem{{ServiceID: 1, Hostname: "web-01"}},
	})
	if err != nil {
		t.Fatalf("审计失败不应让整批失败: %v", err)
	}
	if res.Accepted != 1 {
		t.Errorf("业务应成功，实际 %+v", res)
	}
}

// TestBatchHostnameNoAuditWhenNothingChanged 无实际变更时不写审计。
func TestBatchHostnameNoAuditWhenNothingChanged(t *testing.T) {
	a := &stubAuditor{}
	svc := testService(1)
	svc.ProvisionData = []byte(`{"custom_hostname":"same"}`)
	uc := newBatchUC(t, newMemServices(svc), &memWriter{}, a)

	if _, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{{ServiceID: 1, Hostname: "same"}},
	}); err != nil {
		t.Fatalf("失败: %v", err)
	}
	if a.calls != 0 {
		t.Errorf("无变更不应写审计，实际 %d 次", a.calls)
	}
}

// TestBatchHostnameZeroID 单条 service_id=0 应被 rejected（不是 404）。
func TestBatchHostnameZeroID(t *testing.T) {
	uc := newBatchUC(t, newMemServices(), &memWriter{}, nil)
	res, err := uc.Batch(context.Background(), &BatchInput{
		Items: []HostnameItem{{ServiceID: 0, Hostname: "a"}},
	})
	if err != nil {
		t.Fatalf("失败: %v", err)
	}
	// 0 不在 map 里 → 报「不存在」（404 语义），仍是 rejected
	if res.Rejected != 1 {
		t.Fatalf("service_id=0 应 rejected，实际 %+v", res)
	}
}
