package catalog

// 发布包写路径的领域层单测（覆盖 release_write.go）。
//
// 重点不在「能不能成功」，而在六条最容易出事的边界：
//
//  1. **快照原样冻结**：提交的字节序列必须原样到达仓储（不重新编码），
//     否则 checksum 失去举证意义；
//  2. **空对象 / 数组 / 标量快照被拒**：`{}` 发布出去等于把商品配置清空；
//  3. **灰度互斥**：percentage 配 whitelist 名单会被静默忽略，必须 422；
//  4. **回滚原因长度**：短原因在事后审计里与空备注等价；
//  5. **CanPublish 只认 approved**：draft/pending_publication/published/
//     rolled_back 一律不得发布；
//  6. **哨兵 → 业务码翻译**：状态冲突是 409 而不是 422 或 500。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ──

// memReleaseWriter 是 ReleaseWriter 的内存替身。
//
// 三个方法都只记录入参并返回预置结果：本文件测的是**域层的判定**，
// 事务与 SQL 由适配器的 sqlmock 用例覆盖。
type memReleaseWriter struct {
	created []ReleaseCreateInput
	publish []ReleasePublishInput
	pubID   uint64
	rollID  uint64
	rollWhy string
	actorID uint64

	createErr error
	pubErr    error
	rollErr   error

	result *ProductReleaseSummary
}

func (m *memReleaseWriter) CreateDraft(_ context.Context, actorID uint64, in ReleaseCreateInput) (*ProductReleaseSummary, error) {
	m.actorID = actorID
	m.created = append(m.created, in)
	if m.createErr != nil {
		return nil, m.createErr
	}
	return m.resultOr(), nil
}

func (m *memReleaseWriter) Publish(_ context.Context, actorID, releaseID uint64, in ReleasePublishInput) (*ProductReleaseSummary, error) {
	m.actorID = actorID
	m.pubID = releaseID
	m.publish = append(m.publish, in)
	if m.pubErr != nil {
		return nil, m.pubErr
	}
	return m.resultOr(), nil
}

func (m *memReleaseWriter) Rollback(_ context.Context, actorID, releaseID uint64, reason string) (*ProductReleaseSummary, error) {
	m.actorID = actorID
	m.rollID = releaseID
	m.rollWhy = reason
	if m.rollErr != nil {
		return nil, m.rollErr
	}
	return m.resultOr(), nil
}

// resultOr 返回预置结果，未设置时给一个最小可用的发布包行。
func (m *memReleaseWriter) resultOr() *ProductReleaseSummary {
	if m.result != nil {
		return m.result
	}
	return testReleaseSummary()
}

// testReleaseSummary 返回一条最小可用的发布包视图。
func testReleaseSummary() *ProductReleaseSummary {
	at := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	return &ProductReleaseSummary{
		ID:          17,
		ProductID:   9,
		Version:     3,
		Status:      ReleaseStatusDraft,
		Snapshot:    json.RawMessage(`{"name":"云服务器 S1"}`),
		PublishedAt: nil,
		CreatedAt:   &at,
		Reason:      "初始版本",
		Checksum:    "abc",
	}
}

// errsAs 从错误链里取出 *errs.Error；取不到直接终止测试。
//
// 与 `requireBizError` 互补：那个断言状态码，这个把错误取出来做字段级断言。
func errsAs(t *testing.T, err error) *errs.Error {
	t.Helper()
	e := errs.As(err)
	if e == nil {
		t.Fatalf("期望 *errs.Error，实际 %T: %v", err, err)
	}
	return e
}

// hasFieldIn 报告业务错误是否带有指定字段的字段级错误。
func hasFieldIn(e *errs.Error, field string) bool {
	for _, fe := range e.Fields {
		if fe.Field == field {
			return true
		}
	}
	return false
}

// newTestReleaseWriteService 构造服务并在失败时终止测试。
func newTestReleaseWriteService(t *testing.T, repo ReleaseWriter) *ReleaseWriteService {
	t.Helper()
	svc, err := NewReleaseWriteService(repo)
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	return svc
}

// ── 构造器 ──

// TestNewReleaseWriteServiceRejectsNil nil 仓储必须拒绝构造（fail-closed）。
func TestNewReleaseWriteServiceRejectsNil(t *testing.T) {
	if _, err := NewReleaseWriteService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// ── 创建 ──

// TestReleaseCreateSnapshotKeptByteForByte 快照必须原样到达仓储。
//
// 域层若把快照解码再重编码，键序与数字格式都会变，checksum 便与
// 「调用方提交的那串字节」对不上——而 checksum 正是审批时比对内容的依据。
func TestReleaseCreateSnapshotKeptByteForByte(t *testing.T) {
	repo := &memReleaseWriter{}
	svc := newTestReleaseWriteService(t, repo)
	// 刻意用非标准空格与键序：重编码一定会改变它。
	raw := json.RawMessage(`{ "z_first":1,   "a_second": {"nested":true} }`)
	if _, err := svc.Create(context.Background(), 42, ReleaseCreateInput{
		ProductID: 9,
		Snapshot:  raw,
		Note:      "  首次发布  ",
	}); err != nil {
		t.Fatalf("合法输入不应报错: %v", err)
	}
	if len(repo.created) != 1 {
		t.Fatalf("应调用一次 CreateDraft，实际 %d", len(repo.created))
	}
	if got := string(repo.created[0].Snapshot); got != string(raw) {
		t.Fatalf("快照被改写：\n期望 %s\n实际 %s", string(raw), got)
	}
	if repo.created[0].Note != "首次发布" {
		t.Errorf("note 应去首尾空白，实际 %q", repo.created[0].Note)
	}
	if repo.actorID != 42 {
		t.Errorf("操作人 ID 未透传，实际 %d", repo.actorID)
	}
}

// TestReleaseCreateRejectsBadSnapshot 快照的三类非法形状必须各自 422。
func TestReleaseCreateRejectsBadSnapshot(t *testing.T) {
	cases := []struct {
		name     string
		snapshot string
		field    string
		why      string
	}{
		{"空对象", `{}`, "snapshot", "{} 发布出去等于把商品配置冻结成空"},
		{"数组", `[1,2,3]`, "snapshot", "数组无法表达配置快照"},
		{"标量", `"x"`, "snapshot", "标量无法表达配置快照"},
		{"null", `null`, "snapshot", "null 无法表达配置快照"},
		{"非法 JSON", `{"a":`, "snapshot", "非法 JSON 不能进 JSON 列"},
		{"缺失", ``, "snapshot", "snapshot 是必填字段"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestReleaseWriteService(t, &memReleaseWriter{})
			_, err := svc.Create(context.Background(), 1, ReleaseCreateInput{
				ProductID: 9,
				Snapshot:  json.RawMessage(tc.snapshot),
			})
			requireBizError(t, err, 422, tc.why)
			e := errsAs(t, err)
			if !hasFieldIn(e, tc.field) {
				t.Errorf("应带 %s 字段错误，实际 %+v", tc.field, e.Fields)
			}
		})
	}
}

// TestReleaseCreateRejectsOversizedSnapshot 超大快照必须在进 JSON 列之前失败。
func TestReleaseCreateRejectsOversizedSnapshot(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{})
	big := make([]byte, releaseSnapshotMaxBytes+16)
	for i := range big {
		big[i] = 'a'
	}
	snapshot := json.RawMessage(`{"k":"` + string(big) + `"}`)
	_, err := svc.Create(context.Background(), 1, ReleaseCreateInput{ProductID: 9, Snapshot: snapshot})
	requireBizError(t, err, 422, "超过体积上限")
}

// TestReleaseCreateRejectsLongNote note 超长按**字符**数判定。
func TestReleaseCreateRejectsLongNote(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{})
	note := strings.Repeat("测", releaseNoteMaxLen+1)
	_, err := svc.Create(context.Background(), 1, ReleaseCreateInput{
		ProductID: 9,
		Snapshot:  json.RawMessage(`{"a":1}`),
		Note:      note,
	})
	requireBizError(t, err, 422, "note 超长（按字符数，不算 UTF-8 字节）")
}

// TestReleaseCreateRejectsZeroProductID 商品 ID 为 0 必须 422。
func TestReleaseCreateRejectsZeroProductID(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{})
	_, err := svc.Create(context.Background(), 1, ReleaseCreateInput{Snapshot: json.RawMessage(`{"a":1}`)})
	requireBizError(t, err, 422, "商品 ID 为 0")
}

// TestReleaseCreateWrapsRepoError 仓储错误必须保留原因（供日志，不外泄）。
func TestReleaseCreateWrapsRepoError(t *testing.T) {
	boom := errors.New("db 连接断开")
	svc := newTestReleaseWriteService(t, &memReleaseWriter{createErr: boom})
	_, err := svc.Create(context.Background(), 1, ReleaseCreateInput{
		ProductID: 9, Snapshot: json.RawMessage(`{"a":1}`),
	})
	requireBizError(t, err, 500, "未识别错误归一成 500")
	if !errors.Is(err, boom) {
		t.Fatalf("应保留底层原因，实际 %v", err)
	}
}

// ── CanPublish ──

// TestCanPublishOnlyApproved 只有 approved 可以发布。
//
// 逐状态钉死：draft 从未审批、pending_approval 未决策、published 已是生效版本、
// rolled_back 已被替代。任何一个被放宽都会让「编辑与发布分权」失效。
func TestCanPublishOnlyApproved(t *testing.T) {
	cases := []struct {
		status ProductReleaseStatus
		want   bool
		why    string
	}{
		{ReleaseStatusDraft, false, "草稿从未进入审批队列"},
		{ReleaseStatusPendingApproval, false, "待审版本尚未决策"},
		{ReleaseStatusApproved, true, "审批通过才可发布"},
		{ReleaseStatusPublished, false, "已是生效版本，重复发布会刷新 published_at"},
		{ReleaseStatusRolledBack, false, "已被替代或下线，重新激活应走回滚"},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := CanPublish(tc.status); got != tc.want {
				t.Errorf("CanPublish(%s) = %v，期望 %v：%s", tc.status, got, tc.want, tc.why)
			}
		})
	}
}

// ── 状态冲突翻译 ──

// TestReleasePublishSentinels 状态冲突必须是 409，不是 422 或 500。
//
// 422 会让客户端以为「改一改参数就能成功」，而实际需要运营先提交审批；
// 500 会把正常的状态竞争报成服务端故障。
func TestReleasePublishSentinels(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{ErrReleaseNotPublishable, "只有已审批的发布包可以发布"},
		{ErrReleaseAlreadyCurrent, "目标版本已是商品当前生效版本"},
		{ErrReleaseVersionConflict, "版本号冲突"},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			svc := newTestReleaseWriteService(t, &memReleaseWriter{pubErr: tc.err})
			_, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{})
			requireBizError(t, err, 409, tc.code)
			if errors.Is(err, tc.err) == false {
				t.Logf("哨兵未被 errors.Is 命中（错误已被翻译成业务码，符合预期）")
			}
		})
	}
}

// TestReleasePublishNotFoundIs404 发布包不存在是 404。
func TestReleasePublishNotFoundIs404(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{pubErr: ErrReleaseRecordNotFound})
	_, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{})
	requireBizError(t, err, 404, "发布包不存在")
}

// TestReleasePublishProductNotFoundIs404 商品不存在也是 404（不是 500）。
func TestReleasePublishProductNotFoundIs404(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{pubErr: ErrReleaseProductNotFound})
	_, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{})
	requireBizError(t, err, 404, "发布包所属商品不存在")
}

// ── 灰度 ──

// TestReleasePublishNormalizesRollout 灰度归一化：all → percentage=100。
func TestReleasePublishNormalizesRollout(t *testing.T) {
	cases := []struct {
		name  string
		in    *ReleaseRollout
		want  ReleaseRollout
		why   string
		field string
	}{
		{
			name: "all 归一为 100",
			in:   &ReleaseRollout{Strategy: RolloutAll, Percentage: 37},
			want: ReleaseRollout{Strategy: RolloutAll, Percentage: 100},
			why:  "all 的百分比无意义，统一写 100 让落库值可读",
		},
		{
			name: "空策略按 all 处理",
			in:   &ReleaseRollout{},
			want: ReleaseRollout{Strategy: RolloutAll, Percentage: 100},
			why:  "契约里 strategy 可选，缺省语义是全量",
		},
		{
			name: "percentage 保留原值",
			in:   &ReleaseRollout{Strategy: RolloutPercentage, Percentage: 5},
			want: ReleaseRollout{Strategy: RolloutPercentage, Percentage: 5},
			why:  "灰度百分比是调用方明确给出的",
		},
		{
			name: "whitelist 归一为 100 并去重",
			in:   &ReleaseRollout{Strategy: RolloutWhitelist, WhitelistUserIDs: []uint64{3, 3, 5}},
			want: ReleaseRollout{Strategy: RolloutWhitelist, Percentage: 100, WhitelistUserIDs: []uint64{3, 5}},
			why:  "重复 ID 不改变命中结果，但会让人数统计失真",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memReleaseWriter{}
			svc := newTestReleaseWriteService(t, repo)
			if _, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{Rollout: tc.in}); err != nil {
				t.Fatalf("%s：不应报错，实际 %v", tc.why, err)
			}
			if len(repo.publish) != 1 {
				t.Fatalf("应调用一次 Publish，实际 %d", len(repo.publish))
			}
			got := repo.publish[0].Rollout
			if got == nil {
				t.Fatalf("%s：归一化后不应为 nil", tc.why)
			}
			if got.Strategy != tc.want.Strategy || got.Percentage != tc.want.Percentage {
				t.Fatalf("%s：策略/百分比归一错误，实际 %+v 期望 %+v", tc.why, *got, tc.want)
			}
			if len(got.WhitelistUserIDs) != len(tc.want.WhitelistUserIDs) {
				t.Fatalf("%s：白名单长度 %d，期望 %d", tc.why, len(got.WhitelistUserIDs), len(tc.want.WhitelistUserIDs))
			}
		})
	}
}

// TestReleasePublishRejectsBadRollout 灰度配置的矛盾组合必须 422。
func TestReleasePublishRejectsBadRollout(t *testing.T) {
	cases := []struct {
		name  string
		in    ReleaseRollout
		field string
		why   string
	}{
		{
			name:  "未知策略",
			in:    ReleaseRollout{Strategy: "segment"},
			field: "rollout.strategy",
			why:   "segment 在契约里没有暴露（分群编码属营销域内部）",
		},
		{
			name:  "百分比越界",
			in:    ReleaseRollout{Strategy: RolloutPercentage, Percentage: 101},
			field: "rollout.percentage",
			why:   "101% 灰度没有意义",
		},
		{
			name:  "percentage 带名单",
			in:    ReleaseRollout{Strategy: RolloutPercentage, Percentage: 5, WhitelistUserIDs: []uint64{1}},
			field: "rollout.whitelist_user_ids",
			why:   "名单会被静默忽略，调用方以为两者同时生效",
		},
		{
			name:  "all 带名单",
			in:    ReleaseRollout{Strategy: RolloutAll, WhitelistUserIDs: []uint64{1}},
			field: "rollout.whitelist_user_ids",
			why:   "全量时白名单无意义，静默忽略会让「只对 1 个用户」的意图落空",
		},
		{
			name:  "whitelist 空名单",
			in:    ReleaseRollout{Strategy: RolloutWhitelist},
			field: "rollout.whitelist_user_ids",
			why:   "空名单会让灰度对任何人都不生效，等于发布了一份无人可见的配置",
		},
		{
			name:  "whitelist 含 0",
			in:    ReleaseRollout{Strategy: RolloutWhitelist, WhitelistUserIDs: []uint64{0}},
			field: "rollout.whitelist_user_ids",
			why:   "0 不是合法用户主键",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := newTestReleaseWriteService(t, &memReleaseWriter{})
			_, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{Rollout: &tc.in})
			requireBizError(t, err, 422, tc.why)
			e := errsAs(t, err)
			if !hasFieldIn(e, tc.field) {
				t.Errorf("应带 %s 字段错误，实际 %+v", tc.field, e.Fields)
			}
		})
	}
}

// TestReleasePublishNilRollout 不传灰度时仓储收到的也是 nil（不配置）。
func TestReleasePublishNilRollout(t *testing.T) {
	repo := &memReleaseWriter{}
	svc := newTestReleaseWriteService(t, repo)
	if _, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{}); err != nil {
		t.Fatal(err)
	}
	if repo.publish[0].Rollout != nil {
		t.Fatalf("未配置灰度时应传 nil，实际 %+v", repo.publish[0].Rollout)
	}
}

// ── 回滚 ──

// TestReleaseRollbackReasonRules 回滚原因的长度上下限。
func TestReleaseRollbackReasonRules(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		ok     bool
	}{
		{"太短", "回滚", false},
		{"刚好 5 个字符", "配置错误啊", true},
		{"去空白后仍然太短", "  好  ", false},
		{"超长", strings.Repeat("测", releaseNoteMaxLen+1), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memReleaseWriter{}
			svc := newTestReleaseWriteService(t, repo)
			_, err := svc.Rollback(context.Background(), 1, 17, tc.reason)
			if tc.ok {
				if err != nil {
					t.Fatalf("应通过，实际 %v", err)
				}
				if repo.rollWhy != strings.TrimSpace(tc.reason) {
					t.Errorf("原因应去首尾空白后透传，实际 %q", repo.rollWhy)
				}
				return
			}
			requireBizError(t, err, 422, tc.name)
		})
	}
}

// TestReleaseRollbackZeroID 发布包 ID 为 0 必须 422。
func TestReleaseRollbackZeroID(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{})
	_, err := svc.Rollback(context.Background(), 1, 0, "配置回退到上一版")
	requireBizError(t, err, 422, "发布包 ID 为 0")
}

// TestReleaseAlreadyCurrentIsConflict 回滚到当前版本必须 409（不是静默成功）。
func TestReleaseAlreadyCurrentIsConflict(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{rollErr: ErrReleaseAlreadyCurrent})
	_, err := svc.Rollback(context.Background(), 1, 17, "配置回退到上一版")
	requireBizError(t, err, 409, "目标已是当前版本")
}

// ── 适配器返回 nil 属实现缺陷 ──

// TestReleaseWriteNilResultIsInternal 仓储返回 (nil, nil) 必须当实现缺陷报 500。
//
// 否则 handler 会在 nil 解引用上 panic，被 Recover 兜成 500 但错误码丢失，
// 且日志里只有堆栈没有「哪个方法没返回行」。
func TestReleaseWriteNilResultIsInternal(t *testing.T) {
	nilRepo := &nilReturningReleaseWriter{}
	svc := newTestReleaseWriteService(t, nilRepo)
	if _, err := svc.Create(context.Background(), 1, ReleaseCreateInput{
		ProductID: 9, Snapshot: json.RawMessage(`{"a":1}`),
	}); err == nil {
		t.Fatal("Create 应报错")
	} else {
		requireBizError(t, err, 500, "Create 返回 nil")
	}
	if _, err := svc.Publish(context.Background(), 1, 17, ReleasePublishInput{}); err == nil {
		t.Fatal("Publish 应报错")
	} else {
		requireBizError(t, err, 500, "Publish 返回 nil")
	}
	if _, err := svc.Rollback(context.Background(), 1, 17, "配置回退到上一版"); err == nil {
		t.Fatal("Rollback 应报错")
	} else {
		requireBizError(t, err, 500, "Rollback 返回 nil")
	}
}

// nilReturningReleaseWriter 三个方法都返回 (nil, nil)。
type nilReturningReleaseWriter struct{}

func (nilReturningReleaseWriter) CreateDraft(context.Context, uint64, ReleaseCreateInput) (*ProductReleaseSummary, error) {
	return nil, nil
}

func (nilReturningReleaseWriter) Publish(context.Context, uint64, uint64, ReleasePublishInput) (*ProductReleaseSummary, error) {
	return nil, nil
}

func (nilReturningReleaseWriter) Rollback(context.Context, uint64, uint64, string) (*ProductReleaseSummary, error) {
	return nil, nil
}

// ── 灰度策略映射 ──

// TestRolloutStrategyDBScopeType 契约策略 → 落库 scope_type 的映射逐个钉死。
//
// 映射错了不会报错：一次「灰度 5%」会被写成 all（全量），而调用方在响应里
// 看到的仍是「成功」。
func TestRolloutStrategyDBScopeType(t *testing.T) {
	cases := []struct {
		strategy RolloutStrategy
		want     string
	}{
		{RolloutAll, "all"},
		{RolloutPercentage, "percent"},
		{RolloutWhitelist, "user"},
		{"segment", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := tc.strategy.DBScopeType(); got != tc.want {
			t.Errorf("%q.DBScopeType() = %q，期望 %q", string(tc.strategy), got, tc.want)
		}
	}
}

// TestRolloutStrategyValid 策略是闭集。
func TestRolloutStrategyValid(t *testing.T) {
	for _, s := range []RolloutStrategy{RolloutAll, RolloutPercentage, RolloutWhitelist} {
		if !s.Valid() {
			t.Errorf("%q 应合法", string(s))
		}
	}
	for _, s := range []RolloutStrategy{"", "segment", "ALL", "all "} {
		if s.Valid() {
			t.Errorf("%q 应非法", string(s))
		}
	}
}

// ── 回滚状态门禁（缺陷修复的回归测试）──

// TestCanRollbackOnlyEverLive 只有「曾经生效过」的版本可以回滚。
//
// 缺陷背景：轮询到 2026-11-21 的回滚实现不校验目标状态，于是
// `POST /admin/product_releases/{id}/rollback` 能把一条 **draft** 快照
// 直接切成线上生效配置——完全绕过「编辑与发布分权」
// （spec 里 adminPublishProductRelease 的 description 原话：
// 「未审批通过的发布包不可发布」）。回滚是另一条上行通道，同样必须关门。
//
// 逐状态钉死：
//   - draft 从未提交审批；
//   - pending_approval 尚未决策；
//   - approved 是「待发布的新版本」，正确路径是 publish（可配灰度）；
//   - published 是当前生效版本（重复切会被 ErrReleaseAlreadyCurrent 拦住）；
//   - rolled_back（offline/superseded）是唯一真正的「历史版本」。
func TestCanRollbackOnlyEverLive(t *testing.T) {
	cases := []struct {
		status ProductReleaseStatus
		want   bool
		why    string
	}{
		{ReleaseStatusDraft, false, "草稿从未进入审批队列，回滚它等于绕过审批上线"},
		{ReleaseStatusPendingApproval, false, "待审版本尚未决策，回滚它等于绕过审批上线"},
		{ReleaseStatusApproved, false, "待发布的新版本应走 publish（可配灰度），不是 rollback"},
		{ReleaseStatusPublished, true, "当前生效版本（重复切由 ErrReleaseAlreadyCurrent 拦）"},
		{ReleaseStatusRolledBack, true, "已下线/被替代的历史版本——回滚的唯一正当目标"},
	}
	for _, tc := range cases {
		t.Run(string(tc.status), func(t *testing.T) {
			if got := CanRollback(tc.status); got != tc.want {
				t.Errorf("CanRollback(%s) = %v，期望 %v：%s", tc.status, got, tc.want, tc.why)
			}
		})
	}
}

// TestReleaseNotRollbackableIsConflict 状态不允许回滚必须是 409（不是 422/500）。
//
// 422 会让客户端以为改改参数就能成功；实际需要运营先把这个版本提交审批并发布，
// 或换一个历史版本。
func TestReleaseNotRollbackableIsConflict(t *testing.T) {
	svc := newTestReleaseWriteService(t, &memReleaseWriter{rollErr: ErrReleaseNotRollbackable})
	_, err := svc.Rollback(context.Background(), 1, 17, "配置回退到上一版")
	requireBizError(t, err, 409, "未生效过的版本不能回滚")
}
