package adapter

// 系统设置仓储（platform_settings）的 SQL 用例。
//
// # 断言对象
//
// 用 sqlmock 钉死三件事（与 sqlmock_test.go 的口径一致）：
//
//  1. **语句文本**：必须命中 sqlc 生成的常量 SQL（列清单 + WHERE 条件）；
//  2. **参数顺序**：`group_key, item_key, item_value` 的顺序错位会让设置
//     写到别的分组；
//  3. **扫描目标**：`item_key` / `item_value` 读进错误的字段时，列表会
//     显示「A 键的值出现在 B 键上」——这类错不会报错，只能靠测试发现。
//
// # 为什么不测真实 MySQL
//
// 本适配器不含业务判断（过滤、默认值合并都在域层），它的失效模式就是
// 「接缝错位」。真实 SQL 语义（唯一键 upsert、TEXT 截断）由迁移期的人工
// 验收覆盖；这里只在 CI 里保证接缝正确。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/platform/settings"
)

// newSettingsRepoForTest 构造被测仓储。
func newSettingsRepoForTest(t *testing.T, db *sql.DB) *SettingsRepo {
	t.Helper()
	r, err := NewSettingsRepo(db)
	if err != nil {
		t.Fatalf("NewSettingsRepo: %v", err)
	}
	return r
}

// platformSettingColumns 是 `ListPlatformSettingsByGroup` 的列集。
func platformSettingColumns() []string {
	return []string{"id", "group_key", "item_key", "item_value", "updated_at"}
}

// ─────────────────────────────────────────────────────────────
// 构造与零值
// ─────────────────────────────────────────────────────────────

// TestNewSettingsRepoRejectsNilDB nil DB 必须拒绝（fail-closed）。
func TestNewSettingsRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSettingsRepo(nil); err == nil {
		t.Fatal("nil DB 应构造失败")
	}
	if _, err := NewSettingsAuditRepo(nil); err == nil {
		t.Fatal("nil DB 应构造失败（审计仓储）")
	}
}

// TestSettingsRepoZeroValueFails 零值适配器必须报「未初始化」，不能 panic。
func TestSettingsRepoZeroValueFails(t *testing.T) {
	var r SettingsRepo
	if _, err := r.ListByGroup(context.Background(), "system"); err == nil ||
		!strings.Contains(err.Error(), "未初始化") {
		t.Fatalf("零值 ListByGroup 应报未初始化，实际 %v", err)
	}
	if err := r.UpsertGroup(context.Background(), "system", map[string]string{"a": "b"}); err == nil ||
		!strings.Contains(err.Error(), "未初始化") {
		t.Fatalf("零值 UpsertGroup 应报未初始化，实际 %v", err)
	}
	if err := r.UpsertOne(context.Background(), "system", "a", "b"); err == nil ||
		!strings.Contains(err.Error(), "未初始化") {
		t.Fatalf("零值 UpsertOne 应报未初始化，实际 %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// ListByGroup
// ─────────────────────────────────────────────────────────────

// TestSettingsListByGroupScansRows 列表：列顺序、扫描目标与「存在」标记。
func TestSettingsListByGroupScansRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectQuery("SELECT id, group_key, item_key, item_value, updated_at FROM platform_settings WHERE group_key = ? ORDER BY item_key ASC").
		WithArgs("system").
		WillReturnRows(sqlmock.NewRows(platformSettingColumns()).
			AddRow(uint64(1), "system", "site_name", "创欧云", testTime).
			AddRow(uint64(2), "system", "sms_secret_key", "enc:xxx", testTime))

	rows, err := repo.ListByGroup(context.Background(), "system")
	if err != nil {
		t.Fatalf("ListByGroup: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("应返回 2 行，实际 %d", len(rows))
	}
	if rows[0].Key != "site_name" || rows[0].Value != "创欧云" || !rows[0].Exists {
		t.Errorf("首行映射错误: %+v", rows[0])
	}
	if rows[1].Key != "sms_secret_key" || rows[1].Value != "enc:xxx" || !rows[1].Exists {
		t.Errorf("次行映射错误: %+v", rows[1])
	}
	mustMet(t, mock)
}

// TestSettingsListByGroupNullValue NULL 值应映射成空串但保留「存在」。
func TestSettingsListByGroupNullValue(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WithArgs("system").
		WillReturnRows(sqlmock.NewRows(platformSettingColumns()).
			AddRow(uint64(1), "system", "empty_key", nil, testTime))

	rows, err := repo.ListByGroup(context.Background(), "system")
	if err != nil {
		t.Fatalf("ListByGroup: %v", err)
	}
	if len(rows) != 1 || rows[0].Value != "" {
		t.Fatalf("NULL 应映射成空串，实际 %+v", rows)
	}
	if !rows[0].Exists {
		t.Error("来自库的行必须标记为存在（未知分组判定依赖行数）")
	}
	mustMet(t, mock)
}

// TestSettingsListByGroupEmptyIsNotError 无行 → 空切片 + nil（不是错误）。
func TestSettingsListByGroupEmptyIsNotError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WithArgs("nobody").
		WillReturnRows(sqlmock.NewRows(platformSettingColumns()))

	rows, err := repo.ListByGroup(context.Background(), "nobody")
	if err != nil {
		t.Fatalf("无行不应报错: %v", err)
	}
	if rows == nil {
		t.Fatal("应返回空切片而不是 nil（nil 会在 JSON 里变成 null）")
	}
	if len(rows) != 0 {
		t.Errorf("应为空，实际 %d 行", len(rows))
	}
	mustMet(t, mock)
}

// TestSettingsListByGroupErrorPropagates DB 故障必须上抛（不得返回空列表）。
func TestSettingsListByGroupErrorPropagates(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectQuery("FROM platform_settings WHERE group_key = ?").
		WithArgs("system").
		WillReturnError(errors.New("boom"))

	if _, err := repo.ListByGroup(context.Background(), "system"); err == nil {
		t.Fatal("DB 故障应上抛（静默返回空列表会把「库挂了」显示成「没有配置」）")
	}
	mustMet(t, mock)
}

// TestSettingsListByGroupRejectsEmptyGroup 空分组不进 SQL。
func TestSettingsListByGroupRejectsEmptyGroup(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)
	if _, err := repo.ListByGroup(context.Background(), ""); err == nil {
		t.Fatal("空分组应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// UpsertGroup
// ─────────────────────────────────────────────────────────────

// TestSettingsUpsertGroupInTx 批量写入：一次事务，每个键一条 upsert。
func TestSettingsUpsertGroupInTx(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	// 适配器按键名排序后写入（require_email < require_phone），
	// 因此 SQL 序列是确定的——这也是本用例能精确断言参数顺序的前提。
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO platform_settings (group_key, item_key, item_value) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE item_value = VALUES(item_value)").
		WithArgs("account_policy", "require_email", "1").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("ON DUPLICATE KEY UPDATE item_value = VALUES(item_value)").
		WithArgs("account_policy", "require_phone", "0").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	err := repo.UpsertGroup(context.Background(), "account_policy", map[string]string{
		"require_phone": "0",
		"require_email": "1",
	})
	if err != nil {
		t.Fatalf("UpsertGroup: %v", err)
	}
	mustMet(t, mock)
}

// TestSettingsUpsertGroupSingleKey 单键也能正确落库（顺序确定，精确断言参数）。
func TestSettingsUpsertGroupSingleKey(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO platform_settings (group_key, item_key, item_value)").
		WithArgs("system", "site_name", "创欧云").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if err := repo.UpsertGroup(context.Background(), "system",
		map[string]string{"site_name": "创欧云"}); err != nil {
		t.Fatalf("UpsertGroup: %v", err)
	}
	mustMet(t, mock)
}

// TestSettingsUpsertGroupRollsBackOnError 中途失败必须回滚（不能留半组）。
func TestSettingsUpsertGroupRollsBackOnError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO platform_settings").
		WithArgs("automation", "only_key", "v").
		WillReturnError(errors.New("duplicate"))
	mock.ExpectRollback()

	err := repo.UpsertGroup(context.Background(), "automation", map[string]string{"only_key": "v"})
	if err == nil {
		t.Fatal("写入失败应上抛")
	}
	mustMet(t, mock)
}

// TestSettingsUpsertGroupEmptyNoTx 空集合不开启事务。
func TestSettingsUpsertGroupEmptyNoTx(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	if err := repo.UpsertGroup(context.Background(), "system", nil); err != nil {
		t.Fatalf("空集合不应报错: %v", err)
	}
	// 没有 ExpectBegin/Exec/Commit：任何多余 SQL 都会让 mustMet 失败
	mustMet(t, mock)
}

// TestSettingsUpsertGroupRejectsEmptyGroup 空分组不进 SQL。
func TestSettingsUpsertGroupRejectsEmptyGroup(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)
	if err := repo.UpsertGroup(context.Background(), "", map[string]string{"a": "b"}); err == nil {
		t.Fatal("空分组应报错")
	}
}

// ─────────────────────────────────────────────────────────────
// UpsertOne
// ─────────────────────────────────────────────────────────────

// TestSettingsUpsertOneWritesCiphertext 单键写入（密文原样落库、参数顺序正确）。
func TestSettingsUpsertOneWritesCiphertext(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectExec("INSERT INTO platform_settings (group_key, item_key, item_value)").
		WithArgs("system", "sms_secret_key", "enc:cipher").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpsertOne(context.Background(), "system", "sms_secret_key", "enc:cipher"); err != nil {
		t.Fatalf("UpsertOne: %v", err)
	}
	mustMet(t, mock)
}

// TestSettingsUpsertOneRejectsEmptyValue 空值必须拒绝（会覆盖真实凭据）。
func TestSettingsUpsertOneRejectsEmptyValue(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)
	if err := repo.UpsertOne(context.Background(), "system", "sms_secret_key", ""); err == nil {
		t.Fatal("空密文应被拒绝（否则会把已配置的凭据清空）")
	}
}

// TestSettingsUpsertOneRejectsEmptyKey 空键必须拒绝。
func TestSettingsUpsertOneRejectsEmptyKey(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)
	if err := repo.UpsertOne(context.Background(), "system", "", "v"); err == nil {
		t.Fatal("空键应被拒绝")
	}
}

// TestSettingsUpsertOneErrorPropagates 写入故障必须上抛。
func TestSettingsUpsertOneErrorPropagates(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSettingsRepoForTest(t, db)

	mock.ExpectExec("INSERT INTO platform_settings").
		WithArgs("system", "sms_secret_key", "enc:v").
		WillReturnError(errors.New("boom"))

	if err := repo.UpsertOne(context.Background(), "system", "sms_secret_key", "enc:v"); err == nil {
		t.Fatal("写入故障应上抛")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 加密
// ─────────────────────────────────────────────────────────────

// TestSettingsSecretCipherAddsLaravelPrefix 密文带 `enc:` 前缀且可被解回。
//
// 用同一把 APP_KEY 构造 LaravelCryptCipher（解密侧）验证互操作：
// 旧后台读 Go 写的值必须能解开，这里用同库的解密函数模拟。
func TestSettingsSecretCipherAddsLaravelPrefix(t *testing.T) {
	// 32 字节 base64（AES-256 要求）
	const appKey = "base64:MTIzNDU2Nzg5MDEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI="

	c, err := NewSettingsSecretCipher(appKey)
	if err != nil {
		t.Fatalf("NewSettingsSecretCipher: %v", err)
	}
	sealed, err := c.Encrypt("my-secret")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if !strings.HasPrefix(sealed, settingsEncryptedPrefix) {
		t.Fatalf("密文必须带 %q 前缀（旧库口径），实际 %q", settingsEncryptedPrefix, sealed)
	}
	if strings.Contains(sealed, "my-secret") {
		t.Fatal("密文里不得出现明文")
	}

	// 解密侧（与 apauth 逐字节对称的实现）
	dec, derr := NewLaravelCryptCipher(appKey)
	if derr != nil {
		t.Fatalf("NewLaravelCryptCipher: %v", derr)
	}
	plain, derr := dec.Decrypt(strings.TrimPrefix(sealed, settingsEncryptedPrefix))
	if derr != nil {
		t.Fatalf("解密失败（加密与解密口径不一致）: %v", derr)
	}
	if plain != "my-secret" {
		t.Errorf("解回明文不一致: %q", plain)
	}
}

// TestSettingsSecretCipherRejectsBadKey 非法 APP_KEY 必须拒绝（fail-closed）。
func TestSettingsSecretCipherRejectsBadKey(t *testing.T) {
	for _, key := range []string{"", "not-base64!!", "base64:c2hvcnQ="} {
		if _, err := NewSettingsSecretCipher(key); err == nil {
			t.Errorf("APP_KEY=%q 应被拒绝", key)
		}
	}
}

// TestSettingsSecretCipherZeroValueFails 零值加密器报「未初始化」。
func TestSettingsSecretCipherZeroValueFails(t *testing.T) {
	var c SettingsSecretCipher
	if _, err := c.Encrypt("x"); err == nil {
		t.Fatal("零值加密器应报错")
	}
}

// 编译期断言：适配器满足域层契约。
var (
	_ settings.Repository   = (*SettingsRepo)(nil)
	_ settings.SecretCipher = (*SettingsSecretCipher)(nil)
	_ settings.AuditWriter  = (*SettingsAuditRepo)(nil)
)

// ─────────────────────────────────────────────────────────────
// 审计
// ─────────────────────────────────────────────────────────────

// TestSettingsAuditWritesKeyNamesOnly 审计只落键名、不落值。
func TestSettingsAuditWritesKeyNamesOnly(t *testing.T) {
	db, mock := newMockDB(t)
	a, err := NewSettingsAuditRepo(db)
	if err != nil {
		t.Fatalf("NewSettingsAuditRepo: %v", err)
	}

	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WithArgs(
			"admin", int64(42), "", "settings", "settings.update",
			// description 只含分组与键名
			"设置分组 system；变更键：site_name,sms_secret_key",
			"setting_group", nil,
			// context 是 JSON：{"changed_keys":[...]}
			[]byte(`{"changed_keys":["site_name","sms_secret_key"]}`),
			sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	ev := &settings.ChangeAudit{
		ActorID:     42,
		Group:       "system",
		ChangedKeys: []string{"site_name", "sms_secret_key"},
		Action:      settings.ActionUpdate,
		At:          testTime,
	}
	if err := a.RecordSettingsChange(context.Background(), ev); err != nil {
		t.Fatalf("RecordSettingsChange: %v", err)
	}
	mustMet(t, mock)
}

// TestSettingsAuditRedactsPII 分组名里的手机号必须被脱敏。
func TestSettingsAuditRedactsPII(t *testing.T) {
	db, mock := newMockDB(t)
	a, err := NewSettingsAuditRepo(db)
	if err != nil {
		t.Fatalf("NewSettingsAuditRepo: %v", err)
	}

	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WithArgs(
			"admin", int64(42), "", "settings", "settings.update",
			"设置分组 138****5678；变更键：a",
			"setting_group", nil,
			[]byte(`{"changed_keys":["a"]}`),
			sqlmock.AnyArg(),
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	ev := &settings.ChangeAudit{
		ActorID:     42,
		Group:       "13812345678",
		ChangedKeys: []string{"a"},
		Action:      settings.ActionUpdate,
		At:          testTime,
	}
	if err := a.RecordSettingsChange(context.Background(), ev); err != nil {
		t.Fatalf("RecordSettingsChange: %v", err)
	}
	mustMet(t, mock)
}

// TestSettingsAuditRejectsIncomplete 缺字段的审计事件必须拒绝（不写半条）。
func TestSettingsAuditRejectsIncomplete(t *testing.T) {
	db, _ := newMockDB(t)
	a, err := NewSettingsAuditRepo(db)
	if err != nil {
		t.Fatalf("NewSettingsAuditRepo: %v", err)
	}
	cases := []*settings.ChangeAudit{
		nil,
		{ActorID: 0, Group: "system", Action: "settings.update"},
		{ActorID: 1, Group: "", Action: "settings.update"},
		{ActorID: 1, Group: "system", Action: ""},
	}
	for i, ev := range cases {
		if err := a.RecordSettingsChange(context.Background(), ev); err == nil {
			t.Errorf("case %d 应被拒绝", i)
		}
	}
}

// TestSettingsAuditErrorPropagates DB 故障必须上抛（由域层记日志）。
func TestSettingsAuditErrorPropagates(t *testing.T) {
	db, mock := newMockDB(t)
	a, err := NewSettingsAuditRepo(db)
	if err != nil {
		t.Fatalf("NewSettingsAuditRepo: %v", err)
	}

	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WillReturnError(errors.New("boom"))

	ev := &settings.ChangeAudit{
		ActorID:     1,
		Group:       "system",
		ChangedKeys: []string{"a"},
		Action:      settings.ActionUpdate,
	}
	if err := a.RecordSettingsChange(context.Background(), ev); err == nil {
		t.Fatal("DB 故障应上抛")
	}
	mustMet(t, mock)
}

// TestSettingsAuditZeroValueFails 零值审计仓储报「未初始化」。
func TestSettingsAuditZeroValueFails(t *testing.T) {
	var a SettingsAuditRepo
	ev := &settings.ChangeAudit{ActorID: 1, Group: "system", Action: "settings.update"}
	if err := a.RecordSettingsChange(context.Background(), ev); err == nil {
		t.Fatal("零值审计仓储应报错")
	}
}
