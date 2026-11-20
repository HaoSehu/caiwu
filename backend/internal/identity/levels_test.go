package identity

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// memLevels 是 LevelRepository 的内存实现。
type memLevels struct {
	levels    []MemberLevel
	discounts map[uint64]*GroupDiscount // key 为 marketing_group_id
	getErr    error
	listErr   error
	discErr   error
}

func (m *memLevels) ListLevels(_ context.Context) ([]MemberLevel, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return append([]MemberLevel(nil), m.levels...), nil
}

func (m *memLevels) GetLevel(_ context.Context, id uint64) (*MemberLevel, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.levels {
		if m.levels[i].ID == id {
			c := m.levels[i]
			return &c, nil
		}
	}
	return nil, ErrMemberLevelNotFound
}

func (m *memLevels) ListDiscountsByLevel(_ context.Context, levelID uint64) ([]GroupDiscount, error) {
	out := make([]GroupDiscount, 0, len(m.discounts))
	for _, d := range m.discounts {
		if d.MemberLevelID == levelID {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (m *memLevels) GetDiscount(_ context.Context, levelID, groupID uint64) (*GroupDiscount, error) {
	if m.discErr != nil {
		return nil, m.discErr
	}
	d, ok := m.discounts[groupID]
	if !ok || d.MemberLevelID != levelID {
		return nil, ErrDiscountNotFound
	}
	c := *d
	return &c, nil
}

func levelUser(levelID uint64) *User {
	u := testUser(1, "u", "h", UserActive)
	u.MemberLevelID = &levelID
	return u
}

func ratioDiscount(levelID, groupID uint64, bp int32) *GroupDiscount {
	return &GroupDiscount{
		ID: 1, MemberLevelID: levelID, MarketingProductGroupID: groupID,
		Type: DiscountRetainRatio, RatioBp: &bp,
	}
}

func amountDiscount(levelID, groupID uint64, cents int64) *GroupDiscount {
	return &GroupDiscount{
		ID: 1, MemberLevelID: levelID, MarketingProductGroupID: groupID,
		Type: DiscountFixedAmount, AmountCents: &cents,
	}
}

// TestGroupDiscountApply 覆盖两种折扣的整数运算与舍入。
func TestGroupDiscountApply(t *testing.T) {
	bp := int32(9000)
	d := ratioDiscount(1, 1, bp)
	cases := []struct {
		name  string
		price int64
		want  int64
	}{
		{"整百", 10000, 9000},
		{"1999 四舍五入", 1999, 1799}, // 1799.1 → 1799
		{"1995 四舍五入", 1995, 1796}, // 1795.5 → 1796（加半再整除）
		{"1 分", 1, 1},             // 0.9 → 1（加 5000 后整除）
		{"0 分", 0, 0},
		{"全价", 12345, 11111}, // 11110.5 → 11111
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.Apply(tc.price)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Apply(%d) = %d，期望 %d", tc.price, got, tc.want)
			}
		})
	}

	zeroBp := ratioDiscount(1, 1, 0)
	if got, err := zeroBp.Apply(10000); err != nil || got != 0 {
		t.Fatalf("0 比例应为 0 元：%d err=%v", got, err)
	}

	fixed := amountDiscount(1, 1, 1500)
	if got, err := fixed.Apply(10000); err != nil || got != 8500 {
		t.Fatalf("固定减免错误：%d err=%v", got, err)
	}
	if got, err := fixed.Apply(1500); err != nil || got != 0 {
		t.Fatalf("减免等于价格时应为 0：%d err=%v", got, err)
	}
	// 减免额超过价格：不得产生负价（负价 = 倒找钱）
	if got, err := fixed.Apply(100); err != nil || got != 0 {
		t.Fatalf("减免超过价格应为 0 而非负数：%d err=%v", got, err)
	}
}

// TestGroupDiscountApplyRejections 覆盖 Apply 的拒绝路径与溢出闸。
func TestGroupDiscountApplyRejections(t *testing.T) {
	d := ratioDiscount(1, 1, 9000)
	if _, err := d.Apply(-1); err == nil {
		t.Fatal("负价格必须拒绝")
	}
	// price * ratio + 5000 溢出 int64
	huge := int64(math.MaxInt64 / 2)
	if _, err := d.Apply(huge); err == nil {
		t.Fatal("溢出必须拒绝而不是返回负数")
	}
	// 恰好不溢出的边界应成功（不是拒绝）
	safe := int64((math.MaxInt64 - 5000) / 9000)
	if _, err := d.Apply(safe); err != nil {
		t.Fatalf("边界内价格应可计算：%v", err)
	}
	var nilD *GroupDiscount
	if _, err := nilD.Apply(100); err == nil {
		t.Fatal("nil 折扣必须拒绝")
	}
	bad := &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1, Type: DiscountRetainRatio}
	if _, err := bad.Apply(100); err == nil {
		t.Fatal("缺少比例的折扣必须拒绝")
	}
}

// TestGroupDiscountValidate 复刻迁移 CHECK 的形状，覆盖全部互斥分支。
func TestGroupDiscountValidate(t *testing.T) {
	bp := int32(9000)
	neg := int32(-1)
	over := int32(10001)
	cents := int64(100)
	negCents := int64(-1)

	cases := []struct {
		name string
		d    *GroupDiscount
	}{
		{"nil", nil},
		{"缺等级", &GroupDiscount{MarketingProductGroupID: 1, Type: DiscountRetainRatio, RatioBp: &bp}},
		{"缺营销组", &GroupDiscount{MemberLevelID: 1, Type: DiscountRetainRatio, RatioBp: &bp}},
		{"类型非法", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1, Type: 9}},
		{"比例缺失", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1, Type: DiscountRetainRatio}},
		{"比例负数", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
			Type: DiscountRetainRatio, RatioBp: &neg}},
		{"比例超 10000", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
			Type: DiscountRetainRatio, RatioBp: &over}},
		{"比例 + 金额并存", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
			Type: DiscountRetainRatio, RatioBp: &bp, AmountCents: &cents}},
		{"金额缺失", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1, Type: DiscountFixedAmount}},
		{"金额负数", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
			Type: DiscountFixedAmount, AmountCents: &negCents}},
		{"金额 + 比例并存", &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 1,
			Type: DiscountFixedAmount, AmountCents: &cents, RatioBp: &bp}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.d.Validate(); err == nil {
				t.Fatal("应拒绝")
			} else if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
				t.Fatalf("应返回 PLT_VALIDATION_FAILED，得到 %v", err)
			}
		})
	}
	// 边界值必须接受
	for _, bpv := range []int32{0, 10000} {
		d := ratioDiscount(1, 1, bpv)
		if err := d.Validate(); err != nil {
			t.Fatalf("比例 %d 应合法：%v", bpv, err)
		}
	}
	if err := amountDiscount(1, 1, 0).Validate(); err != nil {
		t.Fatalf("0 元减免应合法：%v", err)
	}
}

// TestLevelServiceListEnabled 坏行必须整体报错，不能静默跳过。
func TestLevelServiceListEnabled(t *testing.T) {
	repo := &memLevels{levels: []MemberLevel{
		{ID: 1, Name: "青铜", Status: MemberLevelEnabled},
		{ID: 2, Name: "白银", Status: MemberLevelDisabled},
	}}
	s, err := NewLevelService(repo)
	if err != nil {
		t.Fatalf("NewLevelService: %v", err)
	}
	got, err := s.ListEnabled(context.Background())
	if err != nil {
		t.Fatalf("ListEnabled: %v", err)
	}
	if len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("只应返回启用的等级：%+v", got)
	}

	repo.levels = append(repo.levels, MemberLevel{ID: 3, Name: "  ", Status: MemberLevelEnabled})
	if _, err := s.ListEnabled(context.Background()); err == nil {
		t.Fatal("坏行必须整体报错，不得静默跳过")
	}
	repo.levels = repo.levels[:2]
	repo.listErr = errors.New("db down")
	if _, err := s.ListEnabled(context.Background()); err == nil {
		t.Fatal("仓储故障必须报错")
	}
	repo.listErr = nil

	if _, err := NewLevelService(nil); err == nil {
		t.Fatal("nil repo 必须拒绝构造")
	}
	var zero *LevelService
	if _, err := zero.ListEnabled(context.Background()); err == nil {
		t.Fatal("零值服务必须返回内部错误")
	}
}

// TestPriceFor 覆盖定价的三种「无折扣」与全部错误路径。
func TestPriceFor(t *testing.T) {
	repo := &memLevels{
		levels: []MemberLevel{
			{ID: 1, Name: "金卡", Status: MemberLevelEnabled},
			{ID: 2, Name: "停用卡", Status: MemberLevelDisabled},
		},
		discounts: map[uint64]*GroupDiscount{
			100: ratioDiscount(1, 100, 9000),
			200: amountDiscount(1, 200, 500),
		},
	}
	s, err := NewLevelService(repo)
	if err != nil {
		t.Fatalf("NewLevelService: %v", err)
	}
	ctx := context.Background()

	t.Run("未登录原价", func(t *testing.T) {
		got, err := s.PriceFor(ctx, nil, 100, 10000)
		if err != nil || got != 10000 {
			t.Fatalf("未登录应按原价：%d err=%v", got, err)
		}
	})
	t.Run("未分级原价", func(t *testing.T) {
		got, err := s.PriceFor(ctx, testUser(1, "u", "h", UserActive), 100, 10000)
		if err != nil || got != 10000 {
			t.Fatalf("未分级应按原价：%d err=%v", got, err)
		}
	})
	t.Run("等级为 0 视同未分级", func(t *testing.T) {
		zero := uint64(0)
		u := testUser(1, "u", "h", UserActive)
		u.MemberLevelID = &zero
		got, err := s.PriceFor(ctx, u, 100, 10000)
		if err != nil || got != 10000 {
			t.Fatalf("等级 0 应按原价：%d err=%v", got, err)
		}
	})
	t.Run("营销组为 0 不静默打折", func(t *testing.T) {
		got, err := s.PriceFor(ctx, levelUser(1), 0, 10000)
		if err != nil || got != 10000 {
			t.Fatalf("营销组为 0 应按原价：%d err=%v", got, err)
		}
	})
	t.Run("比例折扣", func(t *testing.T) {
		got, err := s.PriceFor(ctx, levelUser(1), 100, 10000)
		if err != nil || got != 9000 {
			t.Fatalf("九折应为 9000：%d err=%v", got, err)
		}
	})
	t.Run("固定减免", func(t *testing.T) {
		got, err := s.PriceFor(ctx, levelUser(1), 200, 10000)
		if err != nil || got != 9500 {
			t.Fatalf("减免 500 应为 9500：%d err=%v", got, err)
		}
	})
	t.Run("该组无折扣按原价", func(t *testing.T) {
		got, err := s.PriceFor(ctx, levelUser(1), 999, 10000)
		if err != nil || got != 10000 {
			t.Fatalf("无折扣应按原价：%d err=%v", got, err)
		}
	})
	t.Run("等级停用按原价", func(t *testing.T) {
		repo.discounts[300] = ratioDiscount(2, 300, 5000)
		got, err := s.PriceFor(ctx, levelUser(2), 300, 10000)
		if err != nil || got != 10000 {
			t.Fatalf("停用等级应按原价：%d err=%v", got, err)
		}
	})
	t.Run("负价格拒绝", func(t *testing.T) {
		if _, err := s.PriceFor(ctx, levelUser(1), 100, -1); err == nil {
			t.Fatal("负价格必须拒绝")
		}
	})
	t.Run("等级不存在报 404", func(t *testing.T) {
		_, err := s.PriceFor(ctx, levelUser(999), 100, 10000)
		if got := errs.As(err); got == nil || got.Code != errs.CodePLTNotFound {
			t.Fatalf("等级不存在应报 PLT_NOT_FOUND（不能静默按原价），得到 %v", err)
		}
	})
	t.Run("等级仓储故障", func(t *testing.T) {
		repo.getErr = errors.New("db down")
		defer func() { repo.getErr = nil }()
		if _, err := s.PriceFor(ctx, levelUser(1), 100, 10000); err == nil {
			t.Fatal("仓储故障必须报错")
		}
	})
	t.Run("折扣仓储故障", func(t *testing.T) {
		repo.discErr = errors.New("db down")
		defer func() { repo.discErr = nil }()
		if _, err := s.PriceFor(ctx, levelUser(1), 100, 10000); err == nil {
			t.Fatal("仓储故障必须报错")
		}
	})
	t.Run("折扣行形状非法", func(t *testing.T) {
		repo.discounts[400] = &GroupDiscount{MemberLevelID: 1, MarketingProductGroupID: 400,
			Type: DiscountRetainRatio}
		defer delete(repo.discounts, 400)
		if _, err := s.PriceFor(ctx, levelUser(1), 400, 10000); err == nil {
			t.Fatal("非法折扣行必须报错")
		}
	})
	t.Run("等级行非法", func(t *testing.T) {
		repo.levels = append(repo.levels, MemberLevel{ID: 3, Name: "", Status: MemberLevelEnabled})
		defer func() { repo.levels = repo.levels[:2] }()
		if _, err := s.PriceFor(ctx, levelUser(3), 100, 10000); err == nil {
			t.Fatal("非法等级行必须报错")
		}
	})
	var zero *LevelService
	if _, err := zero.PriceFor(ctx, nil, 0, 1); err == nil {
		t.Fatal("零值服务必须返回内部错误")
	}
}

// TestMemberLevelValidate 覆盖等级校验。
func TestMemberLevelValidate(t *testing.T) {
	good := &MemberLevel{ID: 1, Name: "金卡", Status: MemberLevelEnabled}
	if err := good.Validate(); err != nil {
		t.Fatalf("合法等级不应报错：%v", err)
	}
	bad := []*MemberLevel{
		nil,
		{ID: 0, Name: "x", Status: MemberLevelEnabled},
		{ID: 1, Name: "  ", Status: MemberLevelEnabled},
		{ID: 1, Name: "x", Status: 9},
	}
	for _, l := range bad {
		if err := l.Validate(); err == nil {
			t.Fatalf("%+v 应拒绝", l)
		}
	}
	var nilLevel *MemberLevel
	if nilLevel.Enabled() {
		t.Fatal("nil 等级不得报告为启用")
	}
	if MemberLevelDisabled.Valid() != true || MemberLevelEnabled.Valid() != true ||
		MemberLevelStatus(2).Valid() {
		t.Fatal("MemberLevelStatus.Valid 错误")
	}
}

// memVerif 是 VerificationRepository 的内存实现。
type memVerif struct {
	user   *User
	getErr error
	// rows 覆盖 CAS 返回行数；未设置时按真实语义计算
	rows    int64
	rowsSet bool
	casErr  error
	// casCalls 记录 CAS 调用，用于断言「状态机拒绝时不得写库」
	casCalls int
}

func (m *memVerif) Get(_ context.Context, id uint64) (*User, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.user == nil || m.user.ID != id {
		return nil, ErrUserNotFound
	}
	c := *m.user
	return &c, nil
}

func (m *memVerif) TransitionVerification(_ context.Context, _ uint64, from, to VerificationStatus,
	message string) (int64, error) {
	m.casCalls++
	if m.casErr != nil {
		return 0, m.casErr
	}
	if m.rowsSet {
		return m.rows, nil
	}
	if m.user.VerificationStatus != from {
		return 0, nil
	}
	m.user.VerificationStatus = to
	m.user.VerificationMessage = message
	return 1, nil
}

func verifUser(status VerificationStatus) *User {
	u := testUser(601, "v", "h", UserActive)
	u.VerificationStatus = status
	return u
}

// TestVerificationStatusMachine 覆盖状态机的每条合法/非法边。
func TestVerificationStatusMachine(t *testing.T) {
	legal := []struct{ from, to VerificationStatus }{
		{VerificationNone, VerificationPending},
		{VerificationPending, VerificationVerified},
		{VerificationPending, VerificationFailed},
		{VerificationFailed, VerificationPending},
	}
	for _, tr := range legal {
		if !tr.from.CanTransitionTo(tr.to) {
			t.Fatalf("%d → %d 应允许", tr.from, tr.to)
		}
	}
	illegal := []struct{ from, to VerificationStatus }{
		// 已认证是终态：迟到的失败回调不得把用户打回去
		{VerificationVerified, VerificationFailed},
		{VerificationVerified, VerificationPending},
		{VerificationVerified, VerificationNone},
		{VerificationVerified, VerificationVerified},
		{VerificationNone, VerificationVerified}, // 不能跳过「认证中」
		{VerificationNone, VerificationFailed},
		{VerificationFailed, VerificationVerified},
		{VerificationPending, VerificationNone},
		{VerificationPending, VerificationPending}, // 同态重复回调
	}
	for _, tr := range illegal {
		if tr.from.CanTransitionTo(tr.to) {
			t.Fatalf("%d → %d 必须拒绝", tr.from, tr.to)
		}
	}
	if (VerificationStatus(9)).CanTransitionTo(VerificationPending) {
		t.Fatal("非法起始态必须拒绝")
	}
}

// TestVerificationTransition 覆盖实名推进的成功与拒绝路径。
func TestVerificationTransition(t *testing.T) {
	repo := &memVerif{user: verifUser(VerificationNone)}
	s, err := NewVerificationService(repo)
	if err != nil {
		t.Fatalf("NewVerificationService: %v", err)
	}
	ctx := context.Background()

	if tErr := s.Transition(ctx, 601, VerificationPending, "已提交"); tErr != nil {
		t.Fatalf("未认证 → 认证中应成功：%v", tErr)
	}
	if tErr := s.Transition(ctx, 601, VerificationVerified, "通过"); tErr != nil {
		t.Fatalf("认证中 → 已认证应成功：%v", tErr)
	}
	// 已认证是终态：迟到回调必须被拒，且不得触碰存储
	before := repo.casCalls
	err = s.Transition(ctx, 601, VerificationFailed, "迟到失败")
	if err == nil {
		t.Fatal("已认证 → 失败必须拒绝")
	}
	if repo.casCalls != before {
		t.Fatal("状态机拒绝后不得调用仓储写")
	}
	if repo.user.VerificationStatus != VerificationVerified {
		t.Fatal("已认证状态不得被迟到回调改写")
	}

	// 失败后重新提交
	repo2 := &memVerif{user: verifUser(VerificationFailed)}
	s2, s2Err := NewVerificationService(repo2)
	if s2Err != nil {
		t.Fatalf("NewVerificationService: %v", s2Err)
	}
	if tErr := s2.Transition(ctx, 601, VerificationPending, "重新提交"); tErr != nil {
		t.Fatalf("失败 → 认证中应成功：%v", tErr)
	}
}

// TestVerificationTransitionRejections 覆盖实名推进的入口拒绝路径。
func TestVerificationTransitionRejections(t *testing.T) {
	repo := &memVerif{user: verifUser(VerificationNone)}
	s, sErr := NewVerificationService(repo)
	if sErr != nil {
		t.Fatalf("NewVerificationService: %v", sErr)
	}
	ctx := context.Background()

	cases := []struct {
		name string
		id   uint64
		to   VerificationStatus
		msg  string
	}{
		{"ID 为 0", 0, VerificationPending, ""},
		{"目标状态非法", 601, 9, ""},
		{"写回未认证", 601, VerificationNone, ""},
		{"说明超长", 601, VerificationPending, strings.Repeat("x", maxVerificationMessage+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Transition(ctx, tc.id, tc.to, tc.msg)
			if got := errs.As(err); got == nil || got.Code != errs.CodePLTValidationFailed {
				t.Fatalf("应返回 PLT_VALIDATION_FAILED，得到 %v", err)
			}
		})
	}

	// 会员不存在
	if err := s.Transition(ctx, 999, VerificationPending, ""); err == nil {
		t.Fatal("会员不存在必须拒绝")
	} else if errs.As(err).Code != errs.CodePLTNotFound {
		t.Fatalf("应返回 PLT_NOT_FOUND，得到 %v", err)
	}
	// 已软删
	now := time.Now()
	repo.user.DeletedAt = &now
	if err := s.Transition(ctx, 601, VerificationPending, ""); err == nil {
		t.Fatal("已软删会员必须拒绝")
	}
	repo.user.DeletedAt = nil
	// 当前状态损坏
	repo.user.VerificationStatus = 8
	if err := s.Transition(ctx, 601, VerificationPending, ""); err == nil {
		t.Fatal("当前状态损坏必须拒绝")
	}
	repo.user.VerificationStatus = VerificationNone
	// 仓储故障
	repo.getErr = errors.New("db down")
	if err := s.Transition(ctx, 601, VerificationPending, ""); err == nil {
		t.Fatal("查询故障必须报错")
	}
	repo.getErr = nil
	// CAS 冲突
	repo.rowsSet, repo.rows = true, 0
	if err := s.Transition(ctx, 601, VerificationPending, ""); err == nil {
		t.Fatal("CAS 冲突必须报错")
	}
	repo.rowsSet = false
	// CAS 写库故障
	repo.casErr = errors.New("write failed")
	if err := s.Transition(ctx, 601, VerificationPending, ""); err == nil {
		t.Fatal("写库故障必须报错")
	}
	repo.casErr = nil

	if _, err := NewVerificationService(nil); err == nil {
		t.Fatal("nil repo 必须拒绝构造")
	}
	var zero *VerificationService
	if err := zero.Transition(ctx, 1, VerificationPending, ""); err == nil {
		t.Fatal("零值服务必须返回内部错误")
	}
}
