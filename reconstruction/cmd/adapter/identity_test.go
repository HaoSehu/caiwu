package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
)

// identityFakeScanner 是 identityScanner 的测试替身。
//
// 用「按位置赋值」而不是做完整 SQL 解析：本文件要保证的正是「扫描顺序与列清单
// 一致」——位置对不上时 SettableTo 检查会立刻失败。
type identityFakeScanner struct {
	vals []any
	err  error
}

func (f *identityFakeScanner) Scan(dest ...any) error {
	if f.err != nil {
		return f.err
	}
	if len(dest) != len(f.vals) {
		return fmt.Errorf("扫描目标数 %d 与列数 %d 不一致", len(dest), len(f.vals))
	}
	for i := range dest {
		dv := reflect.ValueOf(dest[i])
		if dv.Kind() != reflect.Pointer || dv.IsNil() {
			return fmt.Errorf("第 %d 个扫描目标不是非空指针", i)
		}
		src := reflect.ValueOf(f.vals[i])
		// src 必须能赋给 *dest；类型不符时说明列与字段错位/类型漂移。
		if !src.Type().AssignableTo(dv.Elem().Type()) {
			return fmt.Errorf("第 %d 列类型 %s 不能赋给 %s", i, src.Type(), dv.Elem().Type())
		}
		dv.Elem().Set(src)
	}
	return nil
}

// TestNewIdentityReposRejectNilDB nil DB 必须在构造期拒绝。
func TestNewIdentityReposRejectNilDB(t *testing.T) {
	if _, err := NewIdentityUserRepo(nil); err == nil {
		t.Fatal("NewIdentityUserRepo(nil) 应报错")
	}
	if _, err := NewIdentityAdminRepo(nil); err == nil {
		t.Fatal("NewIdentityAdminRepo(nil) 应报错")
	}
	if _, err := NewIdentityLevelRepo(nil); err == nil {
		t.Fatal("NewIdentityLevelRepo(nil) 应报错")
	}
}

// TestIdentityZeroValueReposFailClosed 零值适配器必须返回装配错误而不是 panic。
//
// panic 在 HTTP handler 里会变成 500，把「cmd 忘了构造」伪装成服务端 bug。
func TestIdentityZeroValueReposFailClosed(t *testing.T) {
	ctx := t.Context()

	user := &IdentityUserRepo{}
	if _, err := user.FindByAccount(ctx, "u"); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("FindByAccount err = %v, want errIdentityRepoNil", err)
	}
	if _, err := user.Get(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("Get err = %v, want errIdentityRepoNil", err)
	}
	if err := user.RecordLogin(ctx, 1, "1.2.3.4", time.Now()); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("RecordLogin err = %v, want errIdentityRepoNil", err)
	}
	if _, err := user.TransitionVerification(ctx, 1, identity.VerificationPending,
		identity.VerificationVerified, ""); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("TransitionVerification err = %v, want errIdentityRepoNil", err)
	}

	admin := &IdentityAdminRepo{}
	if _, err := admin.Get(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("admin.Get err = %v, want errIdentityRepoNil", err)
	}
	if _, err := admin.RoleByID(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("RoleByID err = %v, want errIdentityRepoNil", err)
	}
	if _, err := admin.UpdateStatus(ctx, 1, identity.AdminEnabled); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("admin.UpdateStatus err = %v, want errIdentityRepoNil", err)
	}
	if err := admin.AppendLoginLog(ctx, nil); err == nil {
		t.Fatal("nil 审计行应报错")
	}

	level := &IdentityLevelRepo{}
	if _, err := level.ListDiscountsByLevel(ctx, 1); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("ListDiscountsByLevel err = %v, want errIdentityRepoNil", err)
	}

	ops := &IdentityAdminOpsRepo{}
	if _, _, err := ops.ListUserServices(ctx, 1, identity.UserServiceQuery{Limit: 20}); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("ListUserServices err = %v, want errIdentityRepoNil", err)
	}
	if _, _, err := ops.ListVerifications(ctx, identity.VerificationListQuery{Limit: 20}); !errors.Is(err, errIdentityRepoNil) {
		t.Fatalf("ListVerifications err = %v, want errIdentityRepoNil", err)
	}
}

// TestIdentityAdminOpsRejectNilDB 新适配器同样必须在构造期拒绝 nil DB。
func TestIdentityAdminOpsRejectNilDB(t *testing.T) {
	if _, err := NewIdentityAdminOpsRepo(nil); err == nil {
		t.Fatal("NewIdentityAdminOpsRepo(nil) 应报错")
	}
}

// TestIdentityServiceStatusFilter 状态过滤白名单与库内值必须一一对应。
//
// 断言 `unknown` 不被接受：静默不过滤会让「筛选没生效」看起来像查询到了数据。
func TestIdentityServiceStatusFilter(t *testing.T) {
	cases := map[string]int8{
		"provisioning": 0, "active": 1, "suspended": 2, "terminated": 3, "failed": 4,
	}
	for in, want := range cases {
		got, apply, err := identityServiceStatusFilter(in)
		if err != nil || !apply || got != want {
			t.Fatalf("%q → (%d,%v,%v)，期望 (%d,true,nil)", in, got, apply, err, want)
		}
	}
	if _, apply, err := identityServiceStatusFilter(""); err != nil || apply {
		t.Fatalf("空状态应为「不过滤」，得到 apply=%v err=%v", apply, err)
	}
	if _, _, err := identityServiceStatusFilter("unknown"); err == nil {
		t.Fatal("非法状态必须报错，不得静默不过滤")
	}
	// expired 是派生条件（不走库内状态），由 ListUserServices 单独处理。
	if _, _, err := identityServiceStatusFilter("expired"); err == nil {
		t.Fatal("expired 不应被当成库内状态")
	}
}

// TestIdentityServiceStatusLabel 库内值 → 稳定字符串；未知值绝不映射成 active。
func TestIdentityServiceStatusLabel(t *testing.T) {
	cases := map[int8]string{
		0: "provisioning", 1: "active", 2: "suspended", 3: "terminated", 4: "failed",
		9: "unknown",
	}
	for in, want := range cases {
		if got := identityServiceStatusLabel(in); got != want {
			t.Fatalf("%d → %q，期望 %q", in, got, want)
		}
	}
}

// TestIdentityExecutorPrefersTxScope **核心**：事务内手写 SQL 必须走 *sql.Tx。
//
// 若回落到 *sql.DB，CAS/状态写会静默脱离事务——调用方以为自己在事务里，
// 行锁与原子性全部失效。
func TestIdentityExecutorPrefersTxScope(t *testing.T) {
	base := &identityBase{db: nil, q: &dbgen.Queries{}}

	// 作用域存在但 tx 为 nil：必须报错，不能回落 DB。
	badCtx := withTxScope(context.Background(), &txScope{q: &dbgen.Queries{}})
	if _, err := base.executor(badCtx); !errors.Is(err, errIdentityScopeTxNil) {
		t.Fatalf("err = %v, want errIdentityScopeTxNil", err)
	}

	// 作用域里的 Queries 也必须被 queries() 采用。
	if q, err := base.queries(badCtx); err != nil || q == nil {
		t.Fatalf("queries() 应返回作用域内的 Queries：%v", err)
	}
}

// TestIdentityColumnCountsGuardOrdering 列清单的列数必须与扫描目标字段数一致。
//
// 这类漂移不会报错——类型都兼容，只会静默串列（密码哈希被读成账号），
// 所以用计数把「加列忘改扫描」挡在编译期之外。
func TestIdentityColumnCountsGuardOrdering(t *testing.T) {
	if got, want := identityColumnCount(identityUserColumns), 25; got != want {
		t.Fatalf("会员列数 = %d, want %d", got, want)
	}
	if got, want := identityColumnCount(identityAdminColumns), 13; got != want {
		t.Fatalf("管理员列数 = %d, want %d", got, want)
	}
	// 与生成行的字段数交叉核对：生成行多/少一列时这里会失配。
	if got := reflect.TypeOf(dbgen.GetUserByIDRow{}).NumField(); got != 25 {
		t.Fatalf("dbgen.GetUserByIDRow 字段数 = %d, want 25（sqlc 生成物已漂移）", got)
	}
	if got := reflect.TypeOf(dbgen.GetAdminByUsernameRow{}).NumField(); got != 13 {
		t.Fatalf("dbgen.GetAdminByUsernameRow 字段数 = %d, want 13", got)
	}
	// 扫描目标的字段数必须与列数一致。
	if got := reflect.TypeOf(identityUserRow{}).NumField(); got != 25 {
		t.Fatalf("identityUserRow 字段数 = %d, want 25", got)
	}
	if got := reflect.TypeOf(identityAdminRow{}).NumField(); got != 13 {
		t.Fatalf("identityAdminRow 字段数 = %d, want 13", got)
	}
}

// identityColumnCount 统计逗号分隔的列数（忽略空白）。
func identityColumnCount(cols string) int {
	n := 0
	for _, part := range strings.Split(cols, ",") {
		if strings.TrimSpace(part) != "" {
			n++
		}
	}
	return n
}

// TestIdentitySQLKeepsSecurityClauses 手写 SQL 的安全子句不得被「优化」掉。
func TestIdentitySQLKeepsSecurityClauses(t *testing.T) {
	// 登录查询必须带回 password_hash（惰性 rehash 与改密 CAS 都依赖它）。
	if !strings.Contains(identityFindUserByAccountSQL, "password_hash") {
		t.Fatal("FindByAccount 必须选择 password_hash（否则登录无法校验）")
	}
	if !strings.Contains(identityFindUserByAccountSQL, "deleted_at IS NULL") {
		t.Fatal("FindByAccount 必须过滤软删行")
	}

	// 实名推进必须是 CAS：WHERE 里要有当前状态条件。
	if !strings.Contains(identityTransitionVerificationSQL, "AND verification_status = ?") {
		t.Fatal("TransitionVerification 必须以当前状态为条件（否则并发回调互相覆盖）")
	}
	if !strings.Contains(identityTransitionVerificationSQL, "deleted_at IS NULL") {
		t.Fatal("TransitionVerification 必须过滤软删行")
	}

	// 最近登录写路径不得触碰 status/口令。
	for _, sqlText := range []string{identityRecordUserLoginSQL, identityRecordAdminLoginSQL} {
		if strings.Contains(sqlText, "status") || strings.Contains(sqlText, "password") {
			t.Fatal("最近登录写路径不应修改状态或口令")
		}
	}
}

// TestIdentityScanUserRow **核心**：扫描顺序必须落到正确字段，NULL 保持 nil。
func TestIdentityScanUserRow(t *testing.T) {
	created := time.Date(2026, 11, 17, 8, 30, 0, 250_000_000, time.UTC)
	sc := &identityFakeScanner{vals: []any{
		uint64(42),       // id
		"alice",          // account
		"$2y$10$hash",    // password_hash
		"bcrypt",         // password_algo
		sql.NullString{}, // email 为空
		sql.NullString{String: "13800000000", Valid: true}, // phone
		sql.NullString{String: "138****0000", Valid: true}, // phone_masked
		"Alice",                                  // display_name
		"enterprise",                             // customer_type
		sql.NullInt64{Int64: 3, Valid: true},     // member_level_id
		"ACME",                                   // company
		"张三",                                     // real_name
		sql.NullString{},                         // id_card_encrypted 为空
		int8(identity.VerificationVerified),      // verification_status
		"ok",                                     // verification_message
		sql.NullTime{Time: created, Valid: true}, // verified_at
		sql.NullString{String: "REF1", Valid: true}, // referral_code
		sql.NullInt64{},           // referrer_user_id 为空
		int64(12345),              // total_sales_cents（分，原样）
		int8(identity.UserActive), // status
		sql.NullString{String: "10.0.0.1", Valid: true}, // last_login_ip
		sql.NullTime{}, // last_login_at 为空
		sql.NullTime{}, // deleted_at 为空
		created,        // created_at
		created,        // updated_at
	}}

	row, err := scanIdentityUser(sc)
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	u := identityUserToDomain(row)

	if u.ID != 42 || u.Account != "alice" {
		t.Fatalf("ID/Account 搬运错误: %+v", u)
	}
	if u.PasswordHash != "$2y$10$hash" {
		t.Fatal("password_hash 必须原样搬运（登录要用）")
	}
	if u.PasswordAlgo != identity.PasswordAlgoBcrypt {
		t.Fatalf("PasswordAlgo = %q", u.PasswordAlgo)
	}
	if u.Email != nil {
		t.Fatal("NULL email 必须是 nil，不能是空串指针")
	}
	if u.MemberLevelID == nil || *u.MemberLevelID != 3 {
		t.Fatalf("MemberLevelID = %v, want 3", u.MemberLevelID)
	}
	if u.ReferrerUserID != nil {
		t.Fatal("NULL referrer_user_id 必须是 nil（0 是非法假引用）")
	}
	if u.TotalSalesCents != 12345 {
		t.Fatalf("金额必须原样搬运（分）：%d", u.TotalSalesCents)
	}
	if u.VerificationStatus != identity.VerificationVerified || u.Status != identity.UserActive {
		t.Fatal("枚举搬运错误")
	}
	if u.LastLoginAt != nil || u.DeletedAt != nil {
		t.Fatal("NULL 时间必须保持 nil，不得伪造成零值时间")
	}
	if u.VerifiedAt == nil || !u.VerifiedAt.Equal(created) {
		t.Fatalf("VerifiedAt = %v, want %v（不做时区换算）", u.VerifiedAt, created)
	}
	if !u.CreatedAt.Equal(created) || !u.UpdatedAt.Equal(created) {
		t.Fatal("时间列必须原样搬运")
	}
}

// TestIdentityScanUserRowPropagatesError 扫描错误必须原样上抛（不得吞成空模型）。
func TestIdentityScanUserRowPropagatesError(t *testing.T) {
	sentinel := errors.New("db 故障")
	_, err := scanIdentityUser(&identityFakeScanner{err: sentinel})
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want sentinel", err)
	}
}

// TestIdentityScanAdminRow 管理员行扫描：nickname NULL → 空串、MFA 由启用时间推导。
func TestIdentityScanAdminRow(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sc := &identityFakeScanner{vals: []any{
		uint64(7),                   // id
		"root",                      // username
		"$2a$hash",                  // password_hash
		uint64(2),                   // role_id
		sql.NullString{},            // nickname 为空
		sql.NullString{},            // email 为空（下面断言 nil，确保 NULL 不被伪造成空串指针）
		int8(identity.AdminEnabled), // status
		sql.NullString{},            // mfa_secret_encrypted 为空（必须被丢弃，不进域模型）
		sql.NullTime{},              // mfa_enabled_at 为空
		sql.NullTime{},              // last_login_at 为空
		sql.NullString{},            // last_login_ip 为空
		created,                     // created_at
		created,                     // updated_at
	}}

	row, err := scanIdentityAdmin(sc)
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	a := identityAdminToDomain(row)

	if a.ID != 7 || a.Username != "root" || a.RoleID != 2 {
		t.Fatalf("基本字段搬运错误: %+v", a)
	}
	if a.PasswordHash != "$2a$hash" {
		t.Fatal("password_hash 必须原样搬运")
	}
	if a.Nickname != "" {
		t.Fatalf("NULL nickname 应归一成空串，实际 %q", a.Nickname)
	}
	if a.Email != nil {
		t.Fatal("NULL email 应为 nil")
	}
	if a.MFAEnabled || a.MFAEnabledAt != nil {
		t.Fatal("未启用 MFA 时 MFAEnabled=false 且时间为 nil")
	}
	if a.LastLoginAt != nil || a.LastLoginIP != nil {
		t.Fatal("NULL 最近登录必须保持 nil")
	}
	if a.Status != identity.AdminEnabled {
		t.Fatal("状态搬运错误")
	}
}

// TestIdentityScanAdminRowMFADerived 有 enabled_at 时 MFAEnabled 必须为 true。
func TestIdentityScanAdminRowMFADerived(t *testing.T) {
	enabledAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	a := identityAdminToDomain(&identityAdminRow{
		ID:           1,
		Username:     "a",
		MfaEnabledAt: sql.NullTime{Time: enabledAt, Valid: true},
	})
	if !a.MFAEnabled || a.MFAEnabledAt == nil || !a.MFAEnabledAt.Equal(enabledAt) {
		t.Fatal("mfa_enabled_at 非空时 MFAEnabled 必须为 true 且时间原样搬运")
	}
}

// TestIdentityRoleToDomainParsesPermissions 权限码 JSON 正常解析；NULL 视为空集。
func TestIdentityRoleToDomainParsesPermissions(t *testing.T) {
	role, err := identityRoleToDomain(&identityRoleRow{
		ID:    5,
		Name:  "admin",
		Label: sql.NullString{},
	}, json.RawMessage(`["user.manage","invoice:read"]`))
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if role.ID != 5 || role.Label != "" {
		t.Fatalf("基本字段错误: %+v", role)
	}
	if len(role.Permissions) != 2 || role.Permissions[0] != "user.manage" ||
		role.Permissions[1] != "invoice:read" {
		t.Fatalf("权限码 = %v，顺序必须保持原样", role.Permissions)
	}

	// NULL / 空字节 → 空切片而不是 nil（域服务用 len/range）。
	empty, err := identityRoleToDomain(&identityRoleRow{ID: 6, Name: "viewer"}, nil)
	if err != nil {
		t.Fatalf("空权限解析失败: %v", err)
	}
	if empty.Permissions == nil || len(empty.Permissions) != 0 {
		t.Fatalf("空权限应为空切片而非 nil：%#v", empty.Permissions)
	}
}

// TestIdentityRoleToDomainRejectsBadJSON **fail-closed**：坏 JSON 必须报错，
// 不能当成空数组放行（那会把数据缺陷变成「无权限」或更糟的默认放行）。
func TestIdentityRoleToDomainRejectsBadJSON(t *testing.T) {
	cases := [][]byte{
		[]byte(`not-json`),
		[]byte(`{"a":1}`),   // 对象而非数组
		[]byte(`[1,2]`),     // 非字符串元素
		[]byte(`["ok",""]`), // 含空串权限码
	}
	for _, raw := range cases {
		if _, err := identityRoleToDomain(&identityRoleRow{ID: 9, Name: "r"}, raw); err == nil {
			t.Fatalf("坏权限码 %s 应报错", raw)
		}
	}
	if _, err := identityRoleToDomain(nil, nil); err == nil {
		t.Fatal("nil 角色行应报错")
	}
}

// TestIdentityPrimaryRoleFirst 主角色必须提到最前，且不改变集合内容。
func TestIdentityPrimaryRoleFirst(t *testing.T) {
	roles := []identity.AdminRole{{ID: 1}, {ID: 2}, {ID: 3}}

	moved := identityPrimaryRoleFirst(roles, 3)
	if len(moved) != 3 || moved[0].ID != 3 || moved[1].ID != 1 || moved[2].ID != 2 {
		t.Fatalf("主角色重排结果 = %v，want [3 1 2]", []uint64{moved[0].ID, moved[1].ID, moved[2].ID})
	}

	// 主角色本就最前：不得产生新切片顺序变化。
	same := identityPrimaryRoleFirst(roles, 1)
	if same[0].ID != 1 || same[1].ID != 2 || same[2].ID != 3 {
		t.Fatal("主角色已在最前时不应重排")
	}

	// 主角色不在集合里 / 为 0：保持原序。
	absent := identityPrimaryRoleFirst(roles, 99)
	if absent[0].ID != 1 || absent[2].ID != 3 {
		t.Fatal("主角色缺失时应保持原序")
	}
	if zero := identityPrimaryRoleFirst(roles, 0); zero[0].ID != 1 {
		t.Fatal("primaryID=0 时应保持原序")
	}
}

// TestIdentityDiscountToDomainKeepsNulls **金额/比例列原样搬运，NULL 不得变 0**。
func TestIdentityDiscountToDomainKeepsNulls(t *testing.T) {
	ratio := identityDiscountToDomain(&identityDiscountRow{
		ID:                      1,
		MemberLevelID:           2,
		MarketingProductGroupID: 3,
		DiscountType:            int8(identity.DiscountRetainRatio),
		DiscountRatioBp:         sql.NullInt32{Int32: 9000, Valid: true},
		DiscountAmountCents:     sql.NullInt64{}, // 必须保持 nil
	})
	if ratio.Type != identity.DiscountRetainRatio {
		t.Fatal("折扣类型搬运错误")
	}
	if ratio.RatioBp == nil || *ratio.RatioBp != 9000 {
		t.Fatalf("RatioBp = %v, want 9000（万分比原样）", ratio.RatioBp)
	}
	if ratio.AmountCents != nil {
		t.Fatal("保留比例折扣的 amount_cents 为 NULL，不得伪造成 0")
	}

	amount := identityDiscountToDomain(&identityDiscountRow{
		ID:                      4,
		MemberLevelID:           5,
		MarketingProductGroupID: 6,
		DiscountType:            int8(identity.DiscountFixedAmount),
		DiscountAmountCents:     sql.NullInt64{Int64: 1250, Valid: true},
	})
	if amount.RatioBp != nil {
		t.Fatal("固定减免折扣的 ratio_bp 为 NULL，不得伪造成 0")
	}
	if amount.AmountCents == nil || *amount.AmountCents != 1250 {
		t.Fatalf("AmountCents = %v, want 1250（分原样）", amount.AmountCents)
	}
}

// TestIdentityMemberLevelToDomain NULL remark 保持 nil、状态原样。
func TestIdentityMemberLevelToDomain(t *testing.T) {
	l := identityMemberLevelToDomain(&dbgen.IdentityMemberLevel{
		ID:     8,
		Name:   "黄金",
		Status: int8(identity.MemberLevelDisabled),
		Remark: sql.NullString{},
	})
	if l.ID != 8 || l.Name != "黄金" || l.Status != identity.MemberLevelDisabled {
		t.Fatalf("等级搬运错误: %+v", l)
	}
	if l.Remark != nil {
		t.Fatal("NULL remark 必须是 nil")
	}
	if l.Enabled() {
		t.Fatal("停用等级 Enabled() 必须为 false")
	}
}

// TestIdentityGeneratedRowsFieldNamesMatch 生成行与本文件扫描行的**字段名必须一致**。
//
// 这是「字段漂移会立刻暴露」的保障：适配器用逐字段构造（不是类型转换，
// 因为 sqlc 的 LastLoginIp 与本文件的 LastLoginIP 命名不同），
// 若 sqlc 改了列名而本文件没跟上，这里的反射比对会失败。
//
// **用反射而不是直接转换**：直接转换会让字段名不一致时编译失败，
// 但那也意味着我们无法把 LastLoginIp 规范成 LastLoginIP（Go 惯例）。
func TestIdentityGeneratedRowsFieldNamesMatch(t *testing.T) {
	userFields := reflect.TypeOf(dbgen.GetUserByIDRow{})
	localFields := reflect.TypeOf(identityUserRow{})
	// 允许的差异：sqlc 生成的 Ip → 本文件的 IP（Go 惯例大小写）
	alias := map[string]string{"LastLoginIp": "LastLoginIP"}

	for i := 0; i < userFields.NumField(); i++ {
		name := userFields.Field(i).Name
		want := name
		if a, ok := alias[name]; ok {
			want = a
		}
		if _, ok := localFields.FieldByName(want); !ok {
			t.Errorf("sqlc 行有字段 %q，本文件扫描行缺少 %q（字段漂移）", name, want)
		}
	}
	if userFields.NumField() != localFields.NumField() {
		t.Errorf("字段数不一致：sqlc=%d 本文件=%d", userFields.NumField(), localFields.NumField())
	}

	adminFields := reflect.TypeOf(dbgen.GetAdminForUpdateRow{})
	localAdmin := reflect.TypeOf(identityAdminRow{})
	for i := 0; i < adminFields.NumField(); i++ {
		name := adminFields.Field(i).Name
		want := name
		if a, ok := alias[name]; ok {
			want = a
		}
		if _, ok := localAdmin.FieldByName(want); !ok {
			t.Errorf("sqlc 管理员行有字段 %q，本文件缺少 %q", name, want)
		}
	}
}
