package billing

// 优惠券领域逻辑的单元测试。
//
// 重点覆盖「最容易错且不会报错」的四类：
//
//  1. **派生状态与 SQL 谓词的口径一致**：`DeriveCouponStatus` /
//     `DeriveUserCouponStatus` 与 `db/queries/billing/coupons.sql` 的
//     `mode` 分支必须逐条对应，否则「筛选 active 却看到 expired 的券」。
//  2. **契约值 ↔ 库值的翻译**：percent ↔ percentage、万分比不除以 100。
//  3. **领取资格判定的每一条**：旧系统是逐条 throw，漏一条就是多发优惠。
//  4. **高价值券的 fail-closed**：没有审计通道时拒绝创建/更新。

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// couponTestNow 是全部时间断言的基准时刻。
var couponTestNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

func tp(t time.Time) *time.Time { return &t }
func ip(v int32) *int32         { return &v }

// ─────────────────────────────────────────────────────────────
// 派生状态
// ─────────────────────────────────────────────────────────────

// TestDeriveCouponStatus 覆盖四态派生的每条分支。
func TestDeriveCouponStatus(t *testing.T) {
	cases := []struct {
		name      string
		dbStatus  int8
		startsAt  *time.Time
		expiresAt *time.Time
		want      CouponStatus
	}{
		{"停用优先于过期", 0, nil, tp(couponTestNow.Add(-time.Hour)), CouponStatusPaused},
		{"未开始", 1, tp(couponTestNow.Add(time.Hour)), nil, CouponStatusDraft},
		{"已过期", 1, nil, tp(couponTestNow.Add(-time.Hour)), CouponStatusExpired},
		{"生效中（无时间窗）", 1, nil, nil, CouponStatusActive},
		{"生效中（窗口内）", 1, tp(couponTestNow.Add(-time.Hour)), tp(couponTestNow.Add(time.Hour)), CouponStatusActive},
		{"恰好开始", 1, tp(couponTestNow), nil, CouponStatusActive},
		{"恰好结束", 1, nil, tp(couponTestNow), CouponStatusActive},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeriveCouponStatus(tc.dbStatus, tc.startsAt, tc.expiresAt, couponTestNow); got != tc.want {
				t.Fatalf("DeriveCouponStatus = %q，期望 %q", got, tc.want)
			}
		})
	}
}

// TestDeriveUserCouponStatus 「已使用」优先于模板失效。
func TestDeriveUserCouponStatus(t *testing.T) {
	cases := []struct {
		name         string
		userStatus   int8
		couponStatus int8
		startsAt     *time.Time
		expiresAt    *time.Time
		want         UserCouponStatus
	}{
		{"已核销的券即使模板停用仍是已使用", 2, 0, nil, nil, UserCouponUsed},
		{"已回收", 3, 1, nil, nil, UserCouponExpired},
		{"持有 + 模板停用", 1, 0, nil, nil, UserCouponExpired},
		{"持有 + 未开始", 1, 1, tp(couponTestNow.Add(time.Hour)), nil, UserCouponExpired},
		{"持有 + 已过期", 1, 1, nil, tp(couponTestNow.Add(-time.Hour)), UserCouponExpired},
		{"持有 + 可用", 1, 1, nil, nil, UserCouponAvailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveUserCouponStatus(tc.userStatus, tc.couponStatus, tc.startsAt, tc.expiresAt, couponTestNow)
			if got != tc.want {
				t.Fatalf("DeriveUserCouponStatus = %q，期望 %q", got, tc.want)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────
// 草稿校验
// ─────────────────────────────────────────────────────────────

// validDraft 返回一份合法草稿（各用例在其上改一处）。
func validDraft() CouponDraft {
	return CouponDraft{
		Name:         "新客立减",
		Scope:        CouponScopeAll,
		DiscountType: "fixed",
		ValueCents:   1000,
	}
}

// TestCouponDraftValidate 逐条钉死业务不变量。
func TestCouponDraftValidate(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(*CouponDraft)
		wantField string
	}{
		{"合法面额券", func(*CouponDraft) {}, ""},
		{"合法折扣券", func(d *CouponDraft) {
			d.DiscountType = "percentage"
			d.ValueCents = 0
			d.ValuePercentBp = ip(9000)
		}, ""},
		{"名称为空", func(d *CouponDraft) { d.Name = "  " }, "name"},
		{"名称超长", func(d *CouponDraft) { d.Name = strings.Repeat("券", 65) }, "name"},
		{"scope 非法", func(d *CouponDraft) { d.Scope = "everything" }, "scope"},
		{"分组 scope 不可落库", func(d *CouponDraft) { d.Scope = CouponScopeProductGroup }, "scope"},
		{"product scope 缺 ID", func(d *CouponDraft) { d.Scope = CouponScopeProduct }, "scope_ids"},
		{"非 product scope 带 ID", func(d *CouponDraft) { d.Scope = CouponScopeAll; d.ScopeIDs = []uint64{1} }, "scope_ids"},
		{"面额券 0 元", func(d *CouponDraft) { d.ValueCents = 0 }, "value"},
		{"面额券带折扣率", func(d *CouponDraft) { d.ValuePercentBp = ip(9000) }, "value"},
		{"折扣券缺折扣率", func(d *CouponDraft) { d.DiscountType = "percentage" }, "value"},
		{"折扣率超 10000", func(d *CouponDraft) {
			d.DiscountType = "percentage"
			d.ValueCents = 0
			d.ValuePercentBp = ip(10001)
		}, "value"},
		{"折扣券带面额", func(d *CouponDraft) {
			d.DiscountType = "percentage"
			d.ValuePercentBp = ip(9000)
		}, "value"},
		{"不接受 override", func(d *CouponDraft) { d.DiscountType = "override" }, "discount_type"},
		{"门槛为负", func(d *CouponDraft) { d.MinAmountCents = -1 }, "min_amount_cents"},
		{"封顶为负", func(d *CouponDraft) { v := int64(-1); d.MaxDiscountAmountCents = &v }, "max_discount_cents"},
		{"总量 0", func(d *CouponDraft) { d.TotalQuantity = ip(0) }, "total_quantity"},
		{"时间窗倒置", func(d *CouponDraft) {
			d.StartsAt = tp(couponTestNow)
			d.ExpiresAt = tp(couponTestNow.Add(-time.Hour))
		}, "valid_to"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := validDraft()
			tc.mutate(&d)
			err := d.Validate()
			if tc.wantField == "" {
				if err != nil {
					t.Fatalf("期望通过，实际 %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望 %s 报错，实际通过", tc.wantField)
			}
			e := errs.As(err)
			if e == nil {
				t.Fatalf("期望 422 业务错误，实际 %T: %v", err, err)
			}
			if got := errs.Status(e.Code); got != 422 {
				t.Fatalf("期望 422，实际 %d（%s）", got, e.Code)
			}
			if len(e.Fields) == 0 || e.Fields[0].Field != tc.wantField {
				t.Fatalf("期望字段 %q，实际 %+v", tc.wantField, e.Fields)
			}
		})
	}
}

// TestCouponHighValueThreshold 高价值判定只看面额型券。
func TestCouponHighValueThreshold(t *testing.T) {
	cases := []struct {
		name string
		tpl  CouponTemplate
		want bool
	}{
		{"恰好在阈值上", CouponTemplate{DiscountType: "fixed", DiscountValueCents: couponHighValueThresholdCents}, false},
		{"超过一分", CouponTemplate{DiscountType: "fixed", DiscountValueCents: couponHighValueThresholdCents + 1}, true},
		{"override 同口径", CouponTemplate{DiscountType: "override", DiscountValueCents: couponHighValueThresholdCents + 1}, true},
		{"percentage 不按折扣率判", CouponTemplate{DiscountType: "percentage", DiscountPercentBp: ip(1000)}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tpl.HighValue(); got != tc.want {
				t.Fatalf("HighValue = %v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestPercentToBp 契约万分比 → 列值，**不做 /100**。
func TestPercentToBp(t *testing.T) {
	if _, err := percentToBp(0); err == nil {
		t.Fatal("0 应被拒绝")
	}
	if _, err := percentToBp(10001); err == nil {
		t.Fatal("10001 应被拒绝")
	}
	got, err := percentToBp(9000)
	if err != nil {
		t.Fatalf("9000 应通过，实际 %v", err)
	}
	if got != 9000 {
		t.Fatalf("9000 应原样落库，实际 %d（是否误做了 /100？）", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 领取资格（逐条）
// ─────────────────────────────────────────────────────────────

// fakeClaims 是领取链路的最小假实现。
type fakeClaims struct {
	tpl        *CouponTemplate
	claimed    int64
	claimedByU int64
	placed     bool
	holds      bool
	insertErr  error

	inserted int
	locked   int
}

func (f *fakeClaims) LockByID(_ context.Context, _ uint64) (*CouponTemplate, error) {
	f.locked++
	if f.tpl == nil {
		return nil, ErrCouponNotFound
	}
	return f.tpl, nil
}
func (f *fakeClaims) CountClaimed(_ context.Context, _ uint64) (int64, error) { return f.claimed, nil }
func (f *fakeClaims) CountClaimedByUser(_ context.Context, _, _ uint64) (int64, error) {
	return f.claimedByU, nil
}
func (f *fakeClaims) InsertUserCoupon(_ context.Context, _, _ uint64, _ time.Time) (uint64, error) {
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	f.inserted++
	return 99, nil
}
func (f *fakeClaims) UserHasPaidInvoice(_ context.Context, _ uint64) (bool, error) {
	return f.placed, nil
}
func (f *fakeClaims) UserHoldsAnyProduct(_ context.Context, _ uint64, _ []uint64) (bool, error) {
	return f.holds, nil
}

// fakeOwned 是持券读侧的假实现。
type fakeOwned struct {
	created *UserCoupon
}

func (f *fakeOwned) ListOwned(context.Context, uint64, OwnedCouponFilter, int32, int32) ([]UserCoupon, int64, error) {
	return nil, 0, nil
}
func (f *fakeOwned) GetOwned(_ context.Context, id, userID uint64) (*UserCoupon, error) {
	if f.created == nil || f.created.ID != id || f.created.UserID != userID {
		return nil, ErrUserCouponNotFound
	}
	return f.created, nil
}
func (f *fakeOwned) ListPublicClaimable(context.Context, uint64, time.Time, int32) ([]CouponTemplate, error) {
	return nil, nil
}

// fakeRepo 是券模板读写的假实现。
type fakeRepo struct {
	tpl        *CouponTemplate
	insertErr  error
	inserted   int
	updated    int
	statusSet  int8
	expiresSet *time.Time
}

func (f *fakeRepo) Get(context.Context, uint64) (*CouponTemplate, error) {
	if f.tpl == nil {
		return nil, ErrCouponNotFound
	}
	return f.tpl, nil
}
func (f *fakeRepo) List(context.Context, CouponFilter, int32, int32) ([]CouponTemplate, int64, error) {
	return nil, 0, nil
}
func (f *fakeRepo) InsertCoupon(_ context.Context, _ CouponDraft, _ string, _, _ string) (uint64, error) {
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	f.inserted++
	return 7, nil
}
func (f *fakeRepo) Update(context.Context, uint64, CouponDraft, string, string) error {
	f.updated++
	return nil
}
func (f *fakeRepo) UpdateStatus(_ context.Context, _ uint64, status int8, expiresAt *time.Time, _, _ string) error {
	f.statusSet = status
	f.expiresSet = expiresAt
	return nil
}
func (f *fakeRepo) CodeExists(context.Context, string) (bool, error) { return false, nil }

// fakeTx 直接执行回调（不建真事务）。
type fakeTx struct{ calls int }

func (f *fakeTx) RunInTx(ctx context.Context, fn func(context.Context) error) error {
	f.calls++
	return fn(ctx)
}

// couponAuditor 记录审计调用（包内已有 fakeAuditor，名字必须区分）。
type couponAuditor struct {
	calls []string
	err   error
}

func (f *couponAuditor) Record(_ context.Context, action, _ string, _ uint64, _ string) error {
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, action)
	return nil
}

// newCouponSvc 构造一个全假依赖的服务。
func newCouponSvc(t *testing.T, repo *fakeRepo, claims *fakeClaims, owned *fakeOwned, auditor Auditor) (*CouponService, *fakeTx) {
	t.Helper()
	tx := &fakeTx{}
	svc, err := NewCouponService(CouponServiceDeps{
		Repo:    repo,
		Claims:  claims,
		Owned:   owned,
		Tx:      tx,
		Auditor: auditor,
		Clock:   func() time.Time { return couponTestNow },
	})
	if err != nil {
		t.Fatalf("NewCouponService: %v", err)
	}
	return svc, tx
}

// claimableTemplate 返回一张当前可领的券。
func claimableTemplate() *CouponTemplate {
	return &CouponTemplate{
		ID:                 42,
		DistributionType:   "public",
		DiscountType:       "fixed",
		DiscountValueCents: 500,
		DBStatus:           1,
	}
}

// TestClaimRejectsEachCondition 逐条验证领取资格（漏一条就是多发优惠）。
func TestClaimRejectsEachCondition(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*CouponTemplate, *fakeClaims)
		wantKind error
		wantText string
	}{
		{"非公开", func(tpl *CouponTemplate, _ *fakeClaims) { tpl.DistributionType = "private" },
			ErrCouponNotClaimable, "不是公开领取类型"},
		{"已停用", func(tpl *CouponTemplate, _ *fakeClaims) { tpl.DBStatus = 0 },
			ErrCouponNotClaimable, "已停用"},
		{"未开始", func(tpl *CouponTemplate, _ *fakeClaims) { tpl.StartsAt = tp(couponTestNow.Add(time.Hour)) },
			ErrCouponNotClaimable, "尚未开始"},
		{"已过期", func(tpl *CouponTemplate, _ *fakeClaims) { tpl.ExpiresAt = tp(couponTestNow.Add(-time.Hour)) },
			ErrCouponNotClaimable, "已过期"},
		{"仅老客但不满足", func(tpl *CouponTemplate, _ *fakeClaims) { tpl.OnlyOldClient = true },
			ErrCouponClaimForbidden, "仅限老客户"},
		{"需持有产品但不满足", func(tpl *CouponTemplate, _ *fakeClaims) { tpl.RequiresProductIDs = []uint64{5} },
			ErrCouponClaimForbidden, "需持有指定产品"},
		{"重复领取", func(_ *CouponTemplate, c *fakeClaims) { c.claimedByU = 1 },
			ErrCouponAlreadyClaimed, "已经领取过"},
		{"已领完", func(tpl *CouponTemplate, c *fakeClaims) {
			tpl.TotalUsageLimit = ip(2)
			c.claimed = 2
		}, ErrCouponNotClaimable, "已被领完"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := &fakeClaims{tpl: claimableTemplate(), placed: false, holds: false}
			tc.mutate(claims.tpl, claims)
			svc, tx := newCouponSvc(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)

			_, err := svc.Claim(context.Background(), 508, 42)
			if err == nil {
				t.Fatal("期望拒绝，实际成功")
			}
			if !errors.Is(err, tc.wantKind) {
				t.Fatalf("期望哨兵 %v，实际 %v", tc.wantKind, err)
			}
			var ce *ClaimError
			if !errors.As(err, &ce) || !strings.Contains(ce.Reason, tc.wantText) {
				t.Fatalf("期望原因含 %q，实际 %v", tc.wantText, err)
			}
			if tx.calls != 1 || claims.locked != 1 {
				t.Fatalf("期望在事务内加锁一次，实际 tx=%d 锁=%d", tx.calls, claims.locked)
			}
			if claims.inserted != 0 {
				t.Fatalf("资格不足时不得写持券，实际写入 %d 次", claims.inserted)
			}
		})
	}
}

// TestClaimSucceedsAndLocked 合法路径：加锁 → 写 → 回读，且都在事务内。
func TestClaimSucceedsAndLocked(t *testing.T) {
	claims := &fakeClaims{tpl: claimableTemplate(), placed: true, holds: true}
	claims.tpl.OnlyOldClient = true
	claims.tpl.RequiresProductIDs = []uint64{5, 6}
	owned := &fakeOwned{created: &UserCoupon{ID: 99, CouponID: 42, UserID: 508, DBStatus: 1, CouponDBStatus: 1}}
	svc, tx := newCouponSvc(t, &fakeRepo{tpl: claims.tpl}, claims, owned, nil)

	uc, err := svc.Claim(context.Background(), 508, 42)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if uc.ID != 99 {
		t.Fatalf("期望回读 ID 99，实际 %d", uc.ID)
	}
	if claims.inserted != 1 || claims.locked != 1 || tx.calls != 1 {
		t.Fatalf("期望 1 次事务/锁/写入，实际 tx=%d 锁=%d 写=%d", tx.calls, claims.locked, claims.inserted)
	}
	if got := uc.Status(couponTestNow); got != UserCouponAvailable {
		t.Fatalf("状态应为 available，实际 %q", got)
	}
}

// TestClaimDuplicateInsertMapsToAlreadyClaimed 并发重复领取由唯一键兜底。
func TestClaimDuplicateInsertMapsToAlreadyClaimed(t *testing.T) {
	claims := &fakeClaims{tpl: claimableTemplate(), insertErr: ErrCouponAlreadyClaimed}
	svc, _ := newCouponSvc(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)

	_, err := svc.Claim(context.Background(), 508, 42)
	if !errors.Is(err, ErrCouponAlreadyClaimed) {
		t.Fatalf("期望 ErrCouponAlreadyClaimed，实际 %v", err)
	}
}

// TestClaimRejectsZeroIDs ID 边界。
func TestClaimRejectsZeroIDs(t *testing.T) {
	claims := &fakeClaims{tpl: claimableTemplate()}
	svc, _ := newCouponSvc(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)
	if _, err := svc.Claim(context.Background(), 0, 42); err == nil {
		t.Fatal("userID=0 应被拒绝")
	}
	if _, err := svc.Claim(context.Background(), 508, 0); err == nil {
		t.Fatal("couponID=0 应被拒绝")
	}
}

// ─────────────────────────────────────────────────────────────
// 高价值券与券码
// ─────────────────────────────────────────────────────────────

// TestCreateHighValueRequiresAuditor 没有审计通道时拒绝创建高价值券。
func TestCreateHighValueRequiresAuditor(t *testing.T) {
	repo := &fakeRepo{tpl: &CouponTemplate{ID: 7, DiscountType: "fixed", DiscountValueCents: 200_000, DBStatus: 1}}
	claims := &fakeClaims{tpl: claimableTemplate()}
	svc, _ := newCouponSvc(t, repo, claims, &fakeOwned{}, nil)

	d := CouponDraft{Name: "大额券", Scope: CouponScopeAll, DiscountType: "fixed", ValueCents: 200_000}
	if _, err := svc.Create(context.Background(), d, CouponAdminContext{Operator: "admin"}); err == nil {
		t.Fatal("审计缺失时应拒绝创建高价值券")
	}
}

// TestCreateHighValueAudits 有审计通道时写一条审计。
func TestCreateHighValueAudits(t *testing.T) {
	repo := &fakeRepo{tpl: &CouponTemplate{ID: 7, DiscountType: "fixed", DiscountValueCents: 200_000, DBStatus: 1}}
	auditor := &couponAuditor{}
	svc, _ := newCouponSvc(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, auditor)

	d := CouponDraft{Name: "大额券", Scope: CouponScopeAll, DiscountType: "fixed", ValueCents: 200_000}
	if _, err := svc.Create(context.Background(), d, CouponAdminContext{Operator: "admin"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if len(auditor.calls) != 1 || auditor.calls[0] != "billing.coupon.high_value" {
		t.Fatalf("期望一条高价值审计，实际 %v", auditor.calls)
	}
}

// TestCreateRetriesOnCodeCollision 券码撞键时重试，而不是直接失败。
func TestCreateRetriesOnCodeCollision(t *testing.T) {
	repo := &collisionRepo{failTimes: 2}
	tx := &fakeTx{}
	svc, err := NewCouponService(CouponServiceDeps{
		Repo:    repo,
		Claims:  &fakeClaims{tpl: claimableTemplate()},
		Owned:   &fakeOwned{},
		Tx:      tx,
		Clock:   func() time.Time { return couponTestNow },
		CodeGen: func() (string, error) { return "CPNTEST0001", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	d := CouponDraft{Name: "券", Scope: CouponScopeAll, DiscountType: "fixed", ValueCents: 100}
	if _, err := svc.Create(context.Background(), d, CouponAdminContext{}); err != nil {
		t.Fatalf("期望重试后成功，实际 %v", err)
	}
	if repo.attempts != 3 {
		t.Fatalf("期望 3 次尝试（2 次冲突 + 1 次成功），实际 %d", repo.attempts)
	}
}

// collisionRepo 前 N 次 Insert 返回券码冲突。
type collisionRepo struct {
	fakeRepo
	failTimes int
	attempts  int
}

func (r *collisionRepo) InsertCoupon(context.Context, CouponDraft, string, string, string) (uint64, error) {
	r.attempts++
	if r.attempts <= r.failTimes {
		return 0, ErrCouponCodeTaken
	}
	return 7, nil
}
func (r *collisionRepo) Get(context.Context, uint64) (*CouponTemplate, error) {
	return &CouponTemplate{ID: 7, DiscountType: "fixed", DiscountValueCents: 100, DBStatus: 1}, nil
}

// TestNewCouponCodeFormat 券码格式：CPN + 10 位、来自无歧义字母表。
func TestNewCouponCodeFormat(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		code, err := newCouponCode()
		if err != nil {
			t.Fatalf("newCouponCode: %v", err)
		}
		if len(code) != 3+couponCodeRandomLen || !strings.HasPrefix(code, "CPN") {
			t.Fatalf("券码格式不符: %q", code)
		}
		for _, ch := range code[3:] {
			if !strings.ContainsRune(couponCodeAlphabet, ch) {
				t.Fatalf("券码 %q 含不在字母表的字符 %q", code, ch)
			}
		}
		seen[code] = true
	}
	// 200 次生成不应出现大量重复（32^10 空间）；重复说明熵源退化。
	if len(seen) < 199 {
		t.Fatalf("券码重复过多：200 次仅 %d 个不同值", len(seen))
	}
}

// ─────────────────────────────────────────────────────────────
// 状态更新
// ─────────────────────────────────────────────────────────────

// TestUpdateStatusExpiredPinsExpiresAt 置 expired 必须把 expires_at 压到当前时刻。
func TestUpdateStatusExpiredPinsExpiresAt(t *testing.T) {
	repo := &fakeRepo{tpl: &CouponTemplate{ID: 7, DBStatus: 1}}
	svc, _ := newCouponSvc(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)

	if _, err := svc.UpdateStatus(context.Background(), 7, CouponStatusExpired, CouponAdminContext{}); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if repo.statusSet != 1 {
		t.Fatalf("expired 应落 status=1（派生靠时间窗），实际 %d", repo.statusSet)
	}
	if repo.expiresSet == nil || !repo.expiresSet.Equal(couponTestNow) {
		t.Fatalf("expires_at 应压到当前时刻，实际 %v", repo.expiresSet)
	}
}

// TestUpdateStatusPausedKeepsExpiry 停用不得改动有效期。
func TestUpdateStatusPausedKeepsExpiry(t *testing.T) {
	repo := &fakeRepo{tpl: &CouponTemplate{ID: 7, DBStatus: 0}}
	svc, _ := newCouponSvc(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)

	if _, err := svc.UpdateStatus(context.Background(), 7, CouponStatusPaused, CouponAdminContext{}); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if repo.statusSet != 0 || repo.expiresSet != nil {
		t.Fatalf("停用应只改 status，实际 status=%d expires=%v", repo.statusSet, repo.expiresSet)
	}
}

// TestUpdateStatusRejectsDraft draft 无列承载 → 422。
func TestUpdateStatusRejectsDraft(t *testing.T) {
	svc, _ := newCouponSvc(t, &fakeRepo{tpl: &CouponTemplate{ID: 7}}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	err := func() error {
		_, e := svc.UpdateStatus(context.Background(), 7, CouponStatusDraft, CouponAdminContext{})
		return e
	}()
	e := errs.As(err)
	if e == nil || errs.Status(e.Code) != 422 {
		t.Fatalf("期望 422，实际 %v", err)
	}
}
