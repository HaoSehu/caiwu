package adapter

// identity 域「认证剩余端点」适配器的 SQL 执行测试。
//
// 断言重心与 sqlmock_test.go / identity_verification_test.go 一致：
// **SQL 文本（列清单 / 占位符）+ 参数顺序 + 扫描目标**三者对齐。
// 这一组查询最容易「静默错乱」的四处：
//
//  1. 通知偏好的 7 个布尔：全 bool，类型全部兼容，Scan 不报错，但「营销提醒」
//     被读进「异地登录」——断言逐位对应。
//  2. 改绑的 CAS 基准：WHERE 少写 password_hash 后并发改密各自成功。
//  3. 注册 1062：不翻译成 ErrAccountTaken 会让服务层把它当 500。
//  4. 验证码校验：顺序（先查后消费）、一次消费、失败累加、达上限失效。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/identity"
	"caiwu/reconstruction/internal/platform/authz"
)

// ── 构造 ────────────────────────────────────────────────────────────────

// testCodeSecrets 返回测试用验证码密钥（确定性，便于断言摘要）。
func testCodeSecrets(t *testing.T) *identity.CodeSecrets {
	t.Helper()
	s, err := identity.NewCodeSecrets("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatalf("NewCodeSecrets: %v", err)
	}
	return s
}

// newAuthExtraRepo 构造带 sqlmock 的适配器，并把时钟固定到 testTime。
func newAuthExtraRepo(t *testing.T) (*IdentityAuthExtraRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := newMockDB(t)
	repo, err := NewIdentityAuthExtraRepo(db, testCodeSecrets(t))
	if err != nil {
		t.Fatalf("NewIdentityAuthExtraRepo: %v", err)
	}
	repo.clock = func() time.Time { return testTime }
	return repo, mock
}

var authExtraUserColumns = strings.Split(
	`id, account, password_hash, password_algo, email, phone, phone_masked,
display_name, customer_type, member_level_id, company, real_name,
id_card_encrypted, verification_status, verification_message, verified_at,
referral_code, referrer_user_id, total_sales_cents, status,
last_login_ip, last_login_at, deleted_at, created_at, updated_at`, ",")

// trimmedAuthExtraUserColumns 去掉列名两侧空白（sqlmock 的列名只做展示）。
func trimmedAuthExtraUserColumns() []string {
	out := make([]string, len(authExtraUserColumns))
	for i, c := range authExtraUserColumns {
		out[i] = strings.TrimSpace(c)
	}
	return out
}

// addAuthExtraUserRow 造一行完整会员。
func addAuthExtraUserRow(rows *sqlmock.Rows, u *identity.User) *sqlmock.Rows {
	return rows.AddRow(
		u.ID, u.Account, u.PasswordHash, string(u.PasswordAlgo),
		nullStringFromPtr(u.Email), nullStringFromPtr(u.Phone),
		nullStringFromPtr(u.PhoneMasked), u.DisplayName, string(u.CustomerType),
		nullUint64FromPtr(u.MemberLevelID), u.Company, u.RealName,
		nullStringFromPtr(u.IDCardEncrypted), int8(u.VerificationStatus),
		u.VerificationMessage, nullTimeFromPtr(u.VerifiedAt),
		nullStringFromPtr(u.ReferralCode), nullUint64FromPtr(u.ReferrerUserID),
		u.TotalSalesCents, int8(u.Status), nullStringFromPtr(u.LastLoginIP),
		nullTimeFromPtr(u.LastLoginAt), nullTimeFromPtr(u.DeletedAt),
		u.CreatedAt, u.UpdatedAt,
	)
}

// ── 构造期 fail-closed ─────────────────────────────────────────────────

// TestNewIdentityAuthExtraRepoFailClosed：nil DB / nil secrets 都拒绝。
func TestNewIdentityAuthExtraRepoFailClosed(t *testing.T) {
	secrets := testCodeSecrets(t)
	if _, err := NewIdentityAuthExtraRepo(nil, secrets); err == nil {
		t.Fatal("nil DB 必须拒绝")
	}
	db, _ := newMockDB(t)
	if _, err := NewIdentityAuthExtraRepo(db, nil); err == nil {
		t.Fatal("nil CodeSecrets 必须拒绝（否则验证码校验退化成比较明文）")
	}
}

// TestIdentityAuthExtraRepoZeroValue：零值调用报装配错误而不是 panic。
func TestIdentityAuthExtraRepoZeroValue(t *testing.T) {
	var r IdentityAuthExtraRepo
	if _, err := r.GetPreferences(context.Background(), 1); err == nil {
		t.Fatal("零值必须报错")
	}
	if _, err := r.GetAlipayAccount(context.Background(), 1); err == nil {
		t.Fatal("零值必须报错")
	}
	if _, err := r.FindUserByPhone(context.Background(), "13800005678"); err == nil {
		t.Fatal("零值必须报错")
	}
	if err := r.InTx(context.Background(), func(context.Context) error { return nil }); err == nil {
		t.Fatal("零值 InTx 必须报错")
	}
}

// ── 通知偏好 ────────────────────────────────────────────────────────────

// TestSQLGetPreferences：列顺序与「事件键 → 列」映射逐位对应。
//
// 造一行「只有 marketing=true」，断言读出来的 map 里只有 ToggleMarketing 为真——
// 任何列顺序漂移都会把 true 挪到别的键上。
func TestSQLGetPreferences(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("SELECT login_email_alert, login_notify, login_location_alert, password_change_alert, phone_change_alert, email_change_alert, marketing_alert FROM identity_users WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{
			"login_email_alert", "login_notify", "login_location_alert",
			"password_change_alert", "phone_change_alert", "email_change_alert",
			"marketing_alert",
		}).AddRow(false, false, false, false, false, false, true))

	got, err := repo.GetPreferences(context.Background(), 508)
	if err != nil {
		t.Fatalf("GetPreferences: %v", err)
	}
	for _, k := range identity.NotificationToggleKeys() {
		want := k == identity.ToggleMarketing
		if got.EventToggles[k] != want {
			t.Fatalf("事件键 %q = %t，期望 %t（列顺序漂移？）", k, got.EventToggles[k], want)
		}
	}
	if len(got.EventToggles) != 7 {
		t.Fatalf("必须返回全部 7 项，实际 %d", len(got.EventToggles))
	}
	// 渠道视图由 login_email_alert 派生（这里为 false）。
	if got.Channels.Email {
		t.Fatal("channels.email 必须跟随 login_email_alert")
	}
	if !got.Channels.InApp || !got.Channels.SMS {
		t.Fatal("站内信与短信渠道恒为开")
	}
	mustMet(t, mock)
}

// TestSQLGetPreferencesNotFound：0 行 → ErrUserNotFound（不是空偏好）。
func TestSQLGetPreferencesNotFound(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("FROM identity_users").
		WithArgs(uint64(777)).
		WillReturnRows(sqlmock.NewRows([]string{"login_email_alert"}))
	_, err := repo.GetPreferences(context.Background(), 777)
	if !errors.Is(err, identity.ErrUserNotFound) {
		t.Fatalf("必须翻译成 ErrUserNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdatePreferences：参数顺序必须与 SET 列顺序一致。
func TestSQLUpdatePreferences(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	toggles := map[string]bool{}
	for i, k := range identity.NotificationToggleKeys() {
		toggles[k] = i%2 == 0 // 交替真假，任何移位都会被抓到
	}
	mock.ExpectExec("UPDATE identity_users SET login_email_alert = ?, login_notify = ?, login_location_alert = ?, password_change_alert = ?, phone_change_alert = ?, email_change_alert = ?, marketing_alert = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL").
		WithArgs(
			toggles[identity.ToggleLoginEmail], toggles[identity.ToggleLogin],
			toggles[identity.ToggleLoginLocation], toggles[identity.TogglePasswordChange],
			toggles[identity.TogglePhoneChange], toggles[identity.ToggleEmailChange],
			toggles[identity.ToggleMarketing], testTime, uint64(508),
		).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdatePreferences(context.Background(), 508, identity.NotificationPreferences{
		EventToggles: toggles,
	}, testTime); err != nil {
		t.Fatalf("UpdatePreferences: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdatePreferencesNotFound：**不**因 0 行误报 404。
//
// :exec 的 0 行在 MySQL 表示「值未变」（用户点保存但没改东西），
// 不是「行不存在」。存在性由调用方的读路径保证，这里只断言写语句无错误。
func TestSQLUpdatePreferencesNotFound(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users").
		WillReturnResult(sqlmock.NewResult(0, 0))
	err := repo.UpdatePreferences(context.Background(), 508,
		identity.NotificationPreferences{EventToggles: map[string]bool{}}, testTime)
	if err != nil {
		t.Fatalf("0 行不得报错（值未变是正常情况）：%v", err)
	}
	mustMet(t, mock)
}

// ── 支付宝账号 ─────────────────────────────────────────────────────────

// TestSQLGetAlipayAccount：三列映射，NULL 账号 → nil。
func TestSQLGetAlipayAccount(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("SELECT alipay_account, alipay_real_name, updated_at FROM identity_users WHERE id = ? AND deleted_at IS NULL").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"alipay_account", "alipay_real_name", "updated_at"}).
			AddRow(nil, "", testTime))

	got, err := repo.GetAlipayAccount(context.Background(), 508)
	if err != nil {
		t.Fatalf("GetAlipayAccount: %v", err)
	}
	if got.Account != nil || got.RealName != "" {
		t.Fatalf("NULL 账号必须映射成 nil：%+v", got)
	}
	if got.UpdatedAt == nil || !got.UpdatedAt.Equal(testTime) {
		t.Fatalf("updated_at 必须映射：%v", got.UpdatedAt)
	}
	if got.Bound() {
		t.Fatal("无账号时 Bound 必须为 false")
	}
	mustMet(t, mock)
}

// TestSQLUpdateAlipayAccount：只写账号列，姓名不在 SET 里。
func TestSQLUpdateAlipayAccount(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users SET alipay_account = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL").
		WithArgs("a@example.com", testTime, uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateAlipayAccount(context.Background(), 508, "a@example.com", testTime); err != nil {
		t.Fatalf("UpdateAlipayAccount: %v", err)
	}
	// 断言：语句里不得出现 alipay_real_name（写回脱敏姓名 = 数据损坏）。
	mustMet(t, mock)
}

// ── 按 PII 定位 ────────────────────────────────────────────────────────

// TestSQLFindUserByPhone：完整列顺序 + 软删过滤 + 带 LIMIT 1。
func TestSQLFindUserByPhone(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	phone := "13800005678"
	masked := "138****5678"
	u := &identity.User{
		ID: 508, Account: "user508", PasswordHash: "$2y$12$abc", PasswordAlgo: identity.PasswordAlgoBcrypt,
		Phone: &phone, PhoneMasked: &masked, CustomerType: identity.CustomerPersonal,
		Status: identity.UserActive, VerificationStatus: identity.VerificationNone,
		CreatedAt: testTime, UpdatedAt: testTime,
	}
	mock.ExpectQuery("FROM identity_users WHERE phone = ? AND deleted_at IS NULL ORDER BY id ASC LIMIT 1").
		WithArgs(phone).
		WillReturnRows(addAuthExtraUserRow(sqlmock.NewRows(trimmedAuthExtraUserColumns()), u))

	got, err := repo.FindUserByPhone(context.Background(), phone)
	if err != nil {
		t.Fatalf("FindUserByPhone: %v", err)
	}
	if got.ID != 508 || got.Phone == nil || *got.Phone != phone {
		t.Fatalf("行映射错误：%+v", got)
	}
	if got.PasswordHash != "$2y$12$abc" {
		t.Fatal("必须回传口令哈希（改绑要校验当前口令）")
	}
	mustMet(t, mock)
}

// TestSQLFindUserByEmailNotFound：0 行 → ErrUserNotFound。
func TestSQLFindUserByEmailNotFound(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("WHERE email = ? AND deleted_at IS NULL").
		WithArgs("nobody@example.com").
		WillReturnRows(sqlmock.NewRows(trimmedAuthExtraUserColumns()))
	_, err := repo.FindUserByEmail(context.Background(), "nobody@example.com")
	if !errors.Is(err, identity.ErrUserNotFound) {
		t.Fatalf("必须翻译成 ErrUserNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLCountUsersByPhone：排除自身参数必须参与 WHERE。
func TestSQLCountUsersByPhone(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("SELECT COUNT(*) FROM identity_users WHERE phone = ? AND deleted_at IS NULL AND id <> ?").
		WithArgs("13800005678", uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(1))

	n, err := repo.CountUsersByPhone(context.Background(), "13800005678", 508)
	if err != nil {
		t.Fatalf("CountUsersByPhone: %v", err)
	}
	if n != 1 {
		t.Fatalf("计数错误：%d", n)
	}
	mustMet(t, mock)
}

// ── 改绑 / 建号 / CAS ──────────────────────────────────────────────────

// TestSQLLockUserRequiresTx：不在事务里调用必须报错（否则行锁立即释放）。
func TestSQLLockUserRequiresTx(t *testing.T) {
	repo, _ := newAuthExtraRepo(t)
	err := repo.LockUser(context.Background(), 508)
	if err == nil || !strings.Contains(err.Error(), "InTx") {
		t.Fatalf("非事务内 LockUser 必须报错，实际 %v", err)
	}
}

// TestSQLUpdatePhoneInTx：事务内改绑 → 锁 → 判重 → 更新，全部走同一 *sql.Tx。
//
// 这不是「三条语句都执行」而已：必须断言它们**在同一事务里**（sqlmock 的
// ExpectBegin / ExpectCommit 钉住边界），否则行锁在每条语句后即释放。
func TestSQLUpdatePhoneInTx(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id FROM identity_users WHERE id = ? AND deleted_at IS NULL FOR UPDATE").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(508)))
	mock.ExpectQuery("SELECT COUNT(*) FROM identity_users WHERE phone = ?").
		WithArgs("13900002222", uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
	mock.ExpectExec("UPDATE identity_users SET phone = ?, phone_masked = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL").
		WithArgs("13900002222", "139****2222", testTime, uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	err := repo.InTx(context.Background(), func(ctx context.Context) error {
		if err := repo.LockUser(ctx, 508); err != nil {
			return err
		}
		if n, cerr := repo.CountUsersByPhone(ctx, "13900002222", 508); cerr != nil || n != 0 {
			return cerr
		}
		return repo.UpdatePhone(ctx, 508, "13900002222", "139****2222", testTime)
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLInTxRollsBackOnError：回调失败必须回滚（且不提交）。
func TestSQLInTxRollsBackOnError(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	boom := errors.New("boom")
	mock.ExpectBegin()
	mock.ExpectRollback()

	err := repo.InTx(context.Background(), func(context.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("必须原样返回回调错误，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLInTxReusesOuterTransaction：嵌套 InTx 不再开事务。
func TestSQLInTxReusesOuterTransaction(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectBegin()
	mock.ExpectCommit()

	calls := 0
	err := repo.InTx(context.Background(), func(ctx context.Context) error {
		return repo.InTx(ctx, func(context.Context) error {
			calls++
			return nil
		})
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	if calls != 1 {
		t.Fatalf("内层回调未执行")
	}
	mustMet(t, mock)
}

// TestSQLInsertUser：参数顺序 + display_name 空串 + status 由 SQL 字面量 1 给定。
func TestSQLInsertUser(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	phone := "13900001111"
	masked := "139****1111"
	referrer := uint64(42)
	mock.ExpectExec("INSERT INTO identity_users ( account, password_hash, password_algo, email, phone, phone_masked, display_name, customer_type, referrer_user_id, referred_at, status, created_at, updated_at ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)").
		WithArgs(
			"13900001111", "$2y$12$new", "bcrypt",
			nil, phone, masked,
			"", "personal",
			referrer, testTime,
			testTime, testTime,
		).
		WillReturnResult(sqlmock.NewResult(910, 1))

	id, err := repo.InsertUser(context.Background(), identity.CreateClientUserInput{
		Account:        "13900001111",
		PasswordHash:   "$2y$12$new",
		PasswordAlgo:   identity.PasswordAlgoBcrypt,
		Phone:          &phone,
		PhoneMasked:    &masked,
		CustomerType:   identity.CustomerPersonal,
		ReferrerUserID: &referrer,
		ReferredAt:     &testTime,
		CreatedAt:      testTime,
	})
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	if id != 910 {
		t.Fatalf("自增 ID 错误：%d", id)
	}
	mustMet(t, mock)
}

// TestSQLInsertUserDuplicateAccount：1062 → ErrAccountTaken（不是 500）。
func TestSQLInsertUserDuplicateAccount(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("INSERT INTO identity_users").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry"})

	_, err := repo.InsertUser(context.Background(), identity.CreateClientUserInput{
		Account: "dup", PasswordHash: "h", PasswordAlgo: identity.PasswordAlgoBcrypt,
		CustomerType: identity.CustomerPersonal, CreatedAt: testTime,
	})
	if !errors.Is(err, identity.ErrAccountTaken) {
		t.Fatalf("1062 必须翻译成 ErrAccountTaken，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLInsertUserOtherError：非 1062 原样上抛（不猜）。
func TestSQLInsertUserOtherError(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("INSERT INTO identity_users").
		WillReturnError(&mysql.MySQLError{Number: 1205, Message: "lock wait timeout"})
	_, err := repo.InsertUser(context.Background(), identity.CreateClientUserInput{
		Account: "x", PasswordHash: "h", PasswordAlgo: identity.PasswordAlgoBcrypt,
		CustomerType: identity.CustomerPersonal, CreatedAt: testTime,
	})
	if errors.Is(err, identity.ErrAccountTaken) {
		t.Fatal("1205 不是唯一键冲突，不得翻译成 account taken")
	}
	mustMet(t, mock)
}

// TestSQLInsertUserDuplicateContactKey：000047 的两个新唯一键要翻译成对应哨兵。
//
// 只看「是 1062」不够：建号路径现在有三个唯一键，必须按键名区分，否则
// 「手机号已被占用」会被报成「账号已被注册」，用户改账号名也解决不了问题。
func TestSQLInsertUserDuplicateContactKey(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
		want    error
	}{
		{"phone", "Duplicate entry '13800005678' for key 'identity_users.uk_phone_unique'", identity.ErrPhoneTaken},
		{"email", "Duplicate entry 'a@b.c' for key 'identity_users.uk_email_unique'", identity.ErrEmailTaken},
		{"account", "Duplicate entry 'dup' for key 'identity_users.uk_account'", identity.ErrAccountTaken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, mock := newAuthExtraRepo(t)
			mock.ExpectExec("INSERT INTO identity_users").
				WillReturnError(&mysql.MySQLError{Number: 1062, Message: tc.message})
			_, err := repo.InsertUser(context.Background(), identity.CreateClientUserInput{
				Account: "dup", PasswordHash: "h", PasswordAlgo: identity.PasswordAlgoBcrypt,
				CustomerType: identity.CustomerPersonal, CreatedAt: testTime,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("键 %s 必须翻译成 %v，实际 %v", tc.name, tc.want, err)
			}
			// 驱动原文含冲突值（手机号/邮箱明文），绝不能出现在错误链里。
			if strings.Contains(err.Error(), "13800005678") ||
				strings.Contains(err.Error(), "a@b.c") {
				t.Fatalf("错误链泄漏了冲突值：%v", err)
			}
			mustMet(t, mock)
		})
	}
}

// TestSQLUpdatePhoneDuplicate：并发改绑同号 → ErrPhoneTaken（不是 500）。
func TestSQLUpdatePhoneDuplicate(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users").
		WillReturnError(&mysql.MySQLError{Number: 1062,
			Message: "Duplicate entry '13800005678' for key 'identity_users.uk_phone_unique'"})

	err := repo.UpdatePhone(context.Background(), 508, "13800005678", "138****5678", testTime)
	if !errors.Is(err, identity.ErrPhoneTaken) {
		t.Fatalf("必须翻译成 ErrPhoneTaken，实际 %v", err)
	}
	if strings.Contains(err.Error(), "13800005678") {
		t.Fatalf("错误链泄漏了手机号：%v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdateEmailDuplicate：并发改绑同邮箱 → ErrEmailTaken。
func TestSQLUpdateEmailDuplicate(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users").
		WillReturnError(&mysql.MySQLError{Number: 1062,
			Message: "Duplicate entry 'x@y.z' for key 'identity_users.uk_email_unique'"})

	err := repo.UpdateEmail(context.Background(), 508, "x@y.z", testTime)
	if !errors.Is(err, identity.ErrEmailTaken) {
		t.Fatalf("必须翻译成 ErrEmailTaken，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLReferrerByCode：命中返回 ID，未命中返回哨兵。
func TestSQLReferrerByCode(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("SELECT id FROM identity_users WHERE referral_code = ? AND deleted_at IS NULL").
		WithArgs("INVITE1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(42)))
	id, err := repo.ReferrerByCode(context.Background(), "INVITE1")
	if err != nil || id != 42 {
		t.Fatalf("ReferrerByCode = %d, %v", id, err)
	}
	mustMet(t, mock)
}

// TestSQLReferrerByCodeMissing：未命中 → ErrInviteCodeNotFound。
func TestSQLReferrerByCodeMissing(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectQuery("WHERE referral_code = ?").
		WithArgs("NOPE").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, err := repo.ReferrerByCode(context.Background(), "NOPE")
	if !errors.Is(err, identity.ErrInviteCodeNotFound) {
		t.Fatalf("必须翻译成 ErrInviteCodeNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLUpdatePasswordCAS：WHERE 必须同时带旧哈希与软删过滤（CAS 的基础）。
func TestSQLUpdatePasswordCAS(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users SET password_hash = ?, password_algo = ?, updated_at = ? WHERE id = ? AND password_hash = ? AND deleted_at IS NULL").
		WithArgs("$2y$12$new", "bcrypt", testTime, uint64(508), "$2y$12$old").
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.UpdatePasswordCAS(context.Background(), 508, "$2y$12$old", "$2y$12$new",
		identity.PasswordAlgoBcrypt, testTime)
	if err != nil || n != 1 {
		t.Fatalf("UpdatePasswordCAS = %d, %v", n, err)
	}
	mustMet(t, mock)
}

// TestSQLUpdateEmail：只改 email 一列。
func TestSQLUpdateEmail(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users SET email = ?, updated_at = ? WHERE id = ? AND deleted_at IS NULL").
		WithArgs("next@example.com", testTime, uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.UpdateEmail(context.Background(), 508, "next@example.com", testTime); err != nil {
		t.Fatalf("UpdateEmail: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLTouchLogin：只写两个展示性列。
func TestSQLTouchLogin(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	mock.ExpectExec("UPDATE identity_users SET last_login_ip = ?, last_login_at = ? WHERE id = ? AND deleted_at IS NULL").
		WithArgs("203.0.113.9", testTime, uint64(508)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.TouchLogin(context.Background(), 508, "203.0.113.9", testTime); err != nil {
		t.Fatalf("TouchLogin: %v", err)
	}
	mustMet(t, mock)
}

// ── 验证码校验 ─────────────────────────────────────────────────────────

// challengeRow 是挑战表的三列（与 SELECT 顺序一致）。
var challengeColumns = []string{"id", "challenge_id", "code_hash"}

// TestSQLVerifyCodeSuccess：摘要命中 → 消费（status='active' 条件更新）→ nil。
func TestSQLVerifyCodeSuccess(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	secrets := testCodeSecrets(t)
	challengeID := strings.Repeat("a", 32)
	code := "123456"
	targetHash := identity.CodeDigest(secrets, identity.PurposeLogin, identity.ChannelSMS, "13800005678")
	codeHash := identity.CodeDigest(secrets, challengeID, code)

	mock.ExpectQuery("FROM identity_verification_challenges WHERE purpose = ? AND method = ? AND target_hash = ? AND status = 'active' AND expires_at > ? AND attempts < ? ORDER BY id DESC LIMIT 5").
		WithArgs(identity.PurposeLogin, identity.ChannelSMS, targetHash, testTime, 5).
		WillReturnRows(sqlmock.NewRows(challengeColumns).AddRow(uint64(7), challengeID, codeHash))
	mock.ExpectExec("UPDATE identity_verification_challenges SET status = 'consumed', attempts = attempts + 1 WHERE id = ? AND status = 'active' AND expires_at > ?").
		WithArgs(uint64(7), testTime).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.Verify(context.Background(), identity.PurposeLogin, identity.ChannelSMS,
		"13800005678", code, testTime); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLVerifyCodeWrongBumpsAttempts：码不对 → 累加失败次数 → 同形错误。
func TestSQLVerifyCodeWrongBumpsAttempts(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	secrets := testCodeSecrets(t)
	challengeID := strings.Repeat("b", 32)
	codeHash := identity.CodeDigest(secrets, challengeID, "123456")
	targetHash := identity.CodeDigest(secrets, identity.PurposeLogin, identity.ChannelSMS, "13800005678")

	mock.ExpectQuery("FROM identity_verification_challenges").
		WithArgs(identity.PurposeLogin, identity.ChannelSMS, targetHash, testTime, 5).
		WillReturnRows(sqlmock.NewRows(challengeColumns).AddRow(uint64(7), challengeID, codeHash))
	mock.ExpectExec("UPDATE identity_verification_challenges SET attempts = attempts + 1, status = IF(attempts + 1 >= ?, 'expired', status) WHERE id = ? AND status = 'active'").
		WithArgs(5, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := repo.Verify(context.Background(), identity.PurposeLogin, identity.ChannelSMS,
		"13800005678", "999999", testTime)
	if !errors.Is(err, identity.ErrVerificationCodeInvalid) {
		t.Fatalf("码不对必须 ErrVerificationCodeInvalid，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLVerifyCodeNoCandidate：没有任何挑战 → 同形错误，且**不**写库。
//
// 「不存在」与「码不对」必须是同一个 sentinel。
func TestSQLVerifyCodeNoCandidate(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	targetHash := identity.CodeDigest(testCodeSecrets(t), identity.PurposeLogin,
		identity.ChannelSMS, "13800005678")
	mock.ExpectQuery("FROM identity_verification_challenges").
		WithArgs(identity.PurposeLogin, identity.ChannelSMS, targetHash, testTime, 5).
		WillReturnRows(sqlmock.NewRows(challengeColumns))

	err := repo.Verify(context.Background(), identity.PurposeLogin, identity.ChannelSMS,
		"13800005678", "123456", testTime)
	if !errors.Is(err, identity.ErrVerificationCodeInvalid) {
		t.Fatalf("不存在必须 ErrVerificationCodeInvalid，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLVerifyCodeConsumeRace：消费时 0 行（被并发消费）→ 同形错误。
func TestSQLVerifyCodeConsumeRace(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	secrets := testCodeSecrets(t)
	challengeID := strings.Repeat("c", 32)
	code := "123456"
	targetHash := identity.CodeDigest(secrets, identity.PurposeResetPassword,
		identity.ChannelEmail, "a@example.com")
	codeHash := identity.CodeDigest(secrets, challengeID, code)

	mock.ExpectQuery("FROM identity_verification_challenges").
		WithArgs(identity.PurposeResetPassword, identity.ChannelEmail, targetHash, testTime, 5).
		WillReturnRows(sqlmock.NewRows(challengeColumns).AddRow(uint64(9), challengeID, codeHash))
	mock.ExpectExec("SET status = 'consumed'").
		WithArgs(uint64(9), testTime).
		WillReturnResult(sqlmock.NewResult(0, 0))

	err := repo.Verify(context.Background(), identity.PurposeResetPassword, identity.ChannelEmail,
		"a@example.com", code, testTime)
	if !errors.Is(err, identity.ErrVerificationCodeInvalid) {
		t.Fatalf("并发消费必须同形失败，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLVerifyCodeQueryErrorIsNotDisguised：存储故障不得伪装成「码错」。
func TestSQLVerifyCodeQueryErrorIsNotDisguised(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	boom := errors.New("db down")
	mock.ExpectQuery("FROM identity_verification_challenges").WillReturnError(boom)

	err := repo.Verify(context.Background(), identity.PurposeLogin, identity.ChannelSMS,
		"13800005678", "123456", testTime)
	if errors.Is(err, identity.ErrVerificationCodeInvalid) {
		t.Fatal("存储故障不得伪装成验证码错误")
	}
	if !errors.Is(err, boom) {
		t.Fatalf("原始故障必须可追溯：%v", err)
	}
	mustMet(t, mock)
}

// TestSQLVerifyCodeIsOneShot：命中一次后不再可用（服务层语义由 status 保证）。
//
// 这是对 SQL 文本的**反向**断言：消费语句必须带 `status = 'active'`，
// 去掉它会让同一验证码可无限复用。
func TestSQLVerifyCodeIsOneShot(t *testing.T) {
	repo, mock := newAuthExtraRepo(t)
	secrets := testCodeSecrets(t)
	challengeID := strings.Repeat("d", 32)
	code := "123456"
	codeHash := identity.CodeDigest(secrets, challengeID, code)

	mock.ExpectQuery("FROM identity_verification_challenges").
		WillReturnRows(sqlmock.NewRows(challengeColumns).AddRow(uint64(11), challengeID, codeHash))
	mock.ExpectExec("SET status = 'consumed', attempts = attempts + 1 WHERE id = ? AND status = 'active' AND expires_at > ?").
		WithArgs(uint64(11), testTime).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.Verify(context.Background(), identity.PurposeLogin, identity.ChannelSMS,
		"13800005678", code, testTime); err != nil {
		t.Fatalf("首次校验必须成功：%v", err)
	}
	mustMet(t, mock)
}

// ── 刷新令牌撤销适配器 ─────────────────────────────────────────────────

// TestRefreshRevocationAdapter：Type 固定 client，jti/subject/iat 逐字段透传。
func TestRefreshRevocationAdapter(t *testing.T) {
	rev := authz.NewMemoryRevoker(func() time.Time { return testTime })
	a, err := NewRefreshRevocationAdapter(rev)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	issuedAt := testTime.Add(-time.Minute)

	// 未吊销。
	got, err := a.RevokedRefresh(ctx, "jti-1", "508", issuedAt)
	if err != nil || got {
		t.Fatalf("未吊销时 = %v, %v", got, err)
	}
	// 吊销这把 jti。
	if _, err := a.RevokeRefresh(ctx, "jti-1", "508", testTime.Add(time.Hour)); err != nil {
		t.Fatalf("RevokeRefresh: %v", err)
	}
	got, err = a.RevokedRefresh(ctx, "jti-1", "508", issuedAt)
	if err != nil || !got {
		t.Fatalf("吊销后必须返回 true：%v, %v", got, err)
	}
	// 主体水位对刷新令牌同样生效（改密/禁用后的旧 refresh 立即失效）。
	if err := rev.RevokeSubject(ctx, authz.TypClient, "508", testTime.Unix()+1,
		testTime.Add(time.Hour)); err != nil {
		t.Fatalf("RevokeSubject: %v", err)
	}
	got, err = a.RevokedRefresh(ctx, "jti-2", "508", issuedAt)
	if err != nil || !got {
		t.Fatal("主体水位必须覆盖刷新令牌")
	}
	// 其它主体不受影响。
	got, err = a.RevokedRefresh(ctx, "jti-2", "509", issuedAt)
	if err != nil || got {
		t.Fatalf("其它主体不得被误吊销：%v, %v", got, err)
	}
}

// TestNewRefreshRevocationAdapterRequiresRevoker：nil 拒绝（fail-closed）。
func TestNewRefreshRevocationAdapterRequiresRevoker(t *testing.T) {
	if _, err := NewRefreshRevocationAdapter(nil); err == nil {
		t.Fatal("nil revoker 必须拒绝")
	}
}

// TestRefreshRevocationAdapterZeroValue：零值报错而不是 panic。
func TestRefreshRevocationAdapterZeroValue(t *testing.T) {
	var a RefreshRevocationAdapter
	if _, err := a.RevokedRefresh(context.Background(), "j", "508", testTime); err == nil {
		t.Fatal("零值 RevokedRefresh 必须报错")
	}
	if _, err := a.RevokeRefresh(context.Background(), "j", "508", testTime); err == nil {
		t.Fatal("零值 RevokeRefresh 必须报错")
	}
}

// ── 辅助断言 ───────────────────────────────────────────────────────────

// 编译期断言：适配器必须同时满足四个契约（防止将来被拆掉某个方法）。
var (
	_ identity.NotificationPreferenceStore = (*IdentityAuthExtraRepo)(nil)
	_ identity.AlipayAccountStore          = (*IdentityAuthExtraRepo)(nil)
	_ identity.ClientAccountStore          = (*IdentityAuthExtraRepo)(nil)
	_ identity.VerificationCodeVerifier    = (*IdentityAuthExtraRepo)(nil)
)

// nullStringFromPtr 在测试库里已有（identity_verification_test.go）；这里只在
// 它不存在时重复定义会冲突，因此直接用既有版本。若不编译说明签名变了。
var _ = sql.NullString{}
