package adapter

// 管理端实名解绑适配器的 SQL 执行测试。
//
// 断言对象是**接缝**（适配器 ↔ database/sql），与 sqlmock_test.go 的裁决一致：
// SQL 文本 + 参数顺序 + 受影响行数三者对齐。解绑最容易「静默出错」的地方：
//
//  1. **CAS 条件丢失**：`WHERE id = ?` 少写 `verification_status = ?` 后，
//     「解绑一个刚通过认证的用户」照样成功，状态机形同虚设；
//  2. **清空语句遗漏**：没有 `verification_certify_id = NULL` 时，一条迟到的
//     渠道回调能把已解绑用户写回「已认证」；
//  3. **参数顺序错位**：`verification_message` 与 `updated_at` 互换后类型不报错
//     （都是 string/Time 之外的可转换形式），但写进库里的内容是错的；
//  4. **0 行被吞成 nil error**：服务层会把「解绑没生效」当成成功回 204。
//
// 真实 MySQL 语义（CHECK 约束是否接受 status=0、软删行是否被排除）由
// `-tags integration` 的实库用例覆盖；本文件只钉死语句形状。

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/identity"
)

// unbindSQLFragment 是解绑语句必须包含的片段（空白归一后比对）。
//
// 单独抽出来是为了让测试与实现的 SQL 只有一个真源：实现改了列，
// 这里必须同步，否则用例立刻变红。
const unbindSQLFragment = `UPDATE identity_users SET verification_status = 0,
    verification_message = ?, verification_certify_id = NULL, verified_at = NULL,
    updated_at = ? WHERE id = ? AND verification_status = ? AND deleted_at IS NULL`

// unbindAt 是解绑用例的固定时钟（与 testTime 不同，便于断言「用的是应用层时钟」）。
var unbindAt = time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)

// TestSQLUnbindVerification 成功路径：参数顺序与受影响行数。
func TestSQLUnbindVerification(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityVerificationAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}

	mock.ExpectExec(unbindSQLFragment).
		WithArgs("管理员驳回：身份信息与本人不符", unbindAt, uint64(508), int8(identity.VerificationVerified)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	rows, err := repo.UnbindVerification(context.Background(), 508,
		identity.VerificationVerified, "管理员驳回：身份信息与本人不符", unbindAt)
	if err != nil {
		t.Fatalf("UnbindVerification: %v", err)
	}
	if rows != 1 {
		t.Fatalf("受影响行数 = %d，期望 1", rows)
	}
	mustMet(t, mock)
}

// TestSQLUnbindVerificationZeroRows CAS 0 行必须原样返回（由服务层映射 409）。
//
// 这条最容易写错：把 0 行当成「已经解绑过，视为成功」会让并发下的
// 「另一次解绑赢了」与「回调把状态改了」都伪装成成功。
func TestSQLUnbindVerificationZeroRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityVerificationAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(unbindSQLFragment).
		WithArgs("并发解绑", unbindAt, uint64(508), int8(identity.VerificationVerified)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	rows, err := repo.UnbindVerification(context.Background(), 508,
		identity.VerificationVerified, "并发解绑", unbindAt)
	if err != nil {
		t.Fatalf("CAS 0 行不应返回 error（交给服务层判 409）：%v", err)
	}
	if rows != 0 {
		t.Fatalf("受影响行数 = %d，期望 0", rows)
	}
	mustMet(t, mock)
}

// TestSQLUnbindVerificationDBError 数据库故障必须冒泡，不得返回 0 行。
//
// 「返回 0, nil」会让服务层把 DB 故障映射成 409「并发修改」，
// 运营会去刷新重试，而真正的原因是连接/权限问题。
func TestSQLUnbindVerificationDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityVerificationAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("connection refused")
	mock.ExpectExec(unbindSQLFragment).
		WithArgs("数据库故障", unbindAt, uint64(508), int8(identity.VerificationVerified)).
		WillReturnError(sentinel)

	rows, err := repo.UnbindVerification(context.Background(), 508,
		identity.VerificationVerified, "数据库故障", unbindAt)
	if err == nil {
		t.Fatal("数据库故障必须返回 error")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("错误链应包含原始故障：%v", err)
	}
	if rows != 0 {
		t.Fatalf("故障时应返回 0 行，得到 %d", rows)
	}
	mustMet(t, mock)
}

// TestUnbindVerificationRejectsBadInput 入口校验：0 ID / 非法状态 / 零值时间。
//
// 三个都必须**在发 SQL 之前**失败：非法状态一旦落进 CAS 条件，
// 后果是「永远 0 行」，而调用方看到的是 409 并发冲突——排查方向完全错。
func TestUnbindVerificationRejectsBadInput(t *testing.T) {
	db, mock := newMockDB(t)
	repo, err := NewIdentityVerificationAdminRepo(db)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		userID uint64
		from   identity.VerificationStatus
		at     time.Time
	}{
		{"会员 ID 为 0", 0, identity.VerificationVerified, unbindAt},
		{"当前状态非法", 508, identity.VerificationStatus(9), unbindAt},
		{"完成时间为零值", 508, identity.VerificationVerified, time.Time{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := repo.UnbindVerification(context.Background(), tc.userID, tc.from, "原因", tc.at)
			if err == nil {
				t.Fatalf("%s 必须返回 error", tc.name)
			}
			if rows != 0 {
				t.Fatalf("%s 应返回 0 行，得到 %d", tc.name, rows)
			}
		})
	}
	// 没有任何 ExpectExec：若校验缺失，sqlmock 会因「未预期的语句」报错，
	// 用例同样失败——这正是我们想要的（校验必须在发 SQL 之前）。
	mustMet(t, mock)
}

// TestUnbindVerificationNilRepo 未注入 DB 的适配器必须报装配错误，
// 而不是空指针 panic 或静默成功。
func TestUnbindVerificationNilRepo(t *testing.T) {
	var zero *IdentityVerificationAdminRepo
	if _, err := zero.UnbindVerification(context.Background(), 508,
		identity.VerificationVerified, "原因", unbindAt); err == nil {
		t.Fatal("零值适配器必须返回错误")
	}
}

// TestUnbindVerificationSQLClearsChannelState 钉死「清空渠道会话 ID 与认证时间」。
//
// 这两条不是风格问题：不清空 certify_id 时，一条迟到的渠道回调（按
// certify_id 匹配）会把已解绑用户写回「已认证」；不清空 verified_at 时，
// 报表会把已解绑用户继续算进已认证。因此单独一条用例守住这两个片段，
// 避免将来「优化 SQL」时被顺手删掉。
func TestUnbindVerificationSQLClearsChannelState(t *testing.T) {
	norm := func(s string) string { return strings.Join(strings.Fields(s), "") }
	query := norm(identityUnbindVerificationSQL)
	for _, frag := range []string{
		"verification_status=0",
		"verification_certify_id=NULL",
		"verified_at=NULL",
		"deleted_atISNULL",
	} {
		if !strings.Contains(query, norm(frag)) {
			t.Errorf("解绑语句缺少 %q：%s", frag, query)
		}
	}
	// CAS 条件必须在：`verification_status = ?` 是这条语句唯一的乐观锁。
	if !strings.Contains(query, "verification_status=?") {
		t.Errorf("解绑语句缺少 CAS 条件：%s", query)
	}
}

// 编译期断言：sqlmock 的 Result 实现 RowsAffected（防止将来换成别的驱动后
// 测试静默不校验行数）。
var _ sql.Result = sqlmock.NewResult(0, 0)

// TestUnbindVerificationDeclFileMatchesAdapter 声明文件与适配器常量必须同源。
//
// `db/queries/identity/verification.sql` 的 `UnbindUserVerification` 是 sqlc 的
// 唯一真源，`db/gen/verification.sql.go` 已由它生成；而适配器为了不在本批次
// 触碰生成物，手写了同一语句的常量（见 identity_verification_admin.go 文件头）。
//
// 两条路径一旦分叉，协调者跑完 `sqlc generate` 拿到的是**另一条语义**——
// 典型形态是声明文件漏了 `verification_certify_id = NULL`，而适配器有（或相反）。
// 生成物与手写常量都会编译通过、都会「执行成功」，差别只在一条迟到的渠道回调
// 是否能把已解绑用户写回「已认证」。
//
// 本用例直接读声明文件做文本断言：不依赖 sqlc 生成物，因此在协调者重新生成
// 之前就能把分叉钉死。
func TestUnbindVerificationDeclFileMatchesAdapter(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "queries", "identity", "verification.sql"))
	if err != nil {
		t.Fatalf("读取声明文件失败: %v", err)
	}
	decl := strings.Join(strings.Fields(string(raw)), "")

	// 声明文件不得出现 sqlc.slice：MySQL 引擎的 sqlc 会生成 Postgres 数组类型，
	// 导致 `db/gen` 编译失败（本仓库曾因此整体无法 build）。
	if strings.Contains(decl, "sqlc.slice(") {
		t.Fatal("声明文件含 sqlc.slice 用法：MySQL 引擎的 sqlc 会生成 Postgres 数组类型，导致编译失败")
	}
	if !strings.Contains(decl, "--name:UnbindUserVerification:execrows") {
		t.Fatal("声明文件缺少 `-- name: UnbindUserVerification :execrows` 声明")
	}

	// 声明文件必须与适配器常量逐片段一致。比较对象是**空白归一后**的 SQL：
	// 缩进与换行不属于语义，但列名、CAS 条件、清空项、软删条件都属于。
	adapter := strings.Join(strings.Fields(identityUnbindVerificationSQL), "")
	for _, frag := range []string{
		"UPDATEidentity_usersSETverification_status=0",
		"verification_message=?",
		"verification_certify_id=NULL",
		"verified_at=NULL",
		"updated_at=?",
		"WHEREid=?ANDverification_status=?ANDdeleted_atISNULL",
	} {
		if !strings.Contains(adapter, frag) {
			t.Fatalf("适配器常量缺少片段 %q：%s", frag, adapter)
		}
		if !strings.Contains(decl, frag) {
			t.Fatalf("声明文件缺少片段 %q（适配器有、sqlc 真源没有 → 重新生成后行为会变）：%s",
				frag, decl)
		}
	}

	// 声明文件的语句本体（去掉注释与 `-- name:` 行）必须与适配器常量逐字一致。
	body := declarationBody(string(raw), "UnbindUserVerification")
	if got, want := strings.Join(strings.Fields(body), ""), adapter; got != want {
		t.Fatalf("声明文件与适配器常量的语句本体不一致\n声明: %s\n适配器: %s", got, want)
	}
}

// declarationBody 取出声明文件中某条查询的 SQL 本体（去掉 `--` 注释行与分号）。
//
// 只做最朴素的切分：本仓库的声明文件统一是「`-- name:` 行 + 注释 + 一条语句 + 分号」，
// 出现注释块之外的结构（例如多语句）时本函数会返回错误结果——那时应当先改
// 声明文件的组织方式，而不是让断言「尽量兼容」。
func declarationBody(src, name string) string {
	lines := strings.Split(src, "\n")
	var (
		started bool
		out     []string
	)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !started {
			if trimmed == "-- name: "+name+" :execrows" {
				started = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		if trimmed == "" {
			if len(out) > 0 {
				// 语句已结束（后面是下一条查询的注释或文件尾）。
				break
			}
			continue
		}
		out = append(out, strings.TrimSuffix(trimmed, ";"))
	}
	return strings.Join(out, " ")
}
