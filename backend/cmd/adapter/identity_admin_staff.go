package adapter

// 管理端员工账号（管理员 + RBAC）的持久化适配器。
//
// # 为什么单独一个文件、单独一个类型
//
// `identity.AdminStaffRepository` 与 `identity.AdminRepository` 是**两个**契约：
// 后者只服务登录（FindByUsername / Get / RolesByAdmin / AppendLoginLog /
// UpdateStatus / RecordLogin），前者服务管理端员工管理。分开实现的理由与
// 域侧注释一致——登录路径不该被迫依赖一批它永不调用的写方法。
//
// 两个类型共用 `identityBase`（事务作用域选择、nil DB 拒绝），因此事务语义
// 与 identity.go 里的三个适配器完全一致：ctx 上挂了 txScope 就走同一事务，
// 否则走 *sql.DB。
//
// # 为什么这里也用生成查询
//
// 员工管理是本批新写的路径，`db/queries/identity/admin_staff.sql` 已经由 sqlc
// 生成（`db/gen/admin_staff.sql.go`）。与 identity.go 里「手写 SQL」的历史
// 包袱不同，这里没有理由再手写：生成物已经把列清单与扫描目标绑在一起，
// 加列时 sqlc 会重新生成而不是让扫描静默串列。
//
// **注意**：`db/gen/**` 由协调者统一 `sqlc generate`，本文件不得手改生成物。
//
// # 脱敏
//
// 列表与详情都走 `GetAdminStaffByID` / `ListAdminStaff`，两者**都不选**
// `password_hash` 与 `mfa_secret_encrypted`：员工页没有展示需求，少读一列
// 就少一处高敏列的泄露面。
//
// # 关联表写入的顺序
//
// ReplaceRoles 是「先删光、再逐条插」。旧库 `AdminRoleBridgeService::
// syncPrimaryRole` 就是同一做法（它先 `delete()` 再插入主角色）。
// 不做「算差集增量更新」的理由：差集需要先读一次现有绑定，多一次往返、
// 多一个并发窗口（两个管理员同时改同一员工的角色时差集会互相覆盖），
// 而角色绑定通常只有 1~3 行，删光重插的代价可以忽略。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
)

// ErrAdminStaffRepoNil 表示适配器未注入 DB。
//
// 用哨兵而不是裸 errors.New：装配错误（cmd/ 忘了构造）必须能和查询失败区分开，
// 否则会以 500 的形式伪装成服务端 bug。
var errAdminStaffRepoNil = errors.New(
	"adapter: identity 员工仓储未初始化（请用 NewIdentityAdminStaffRepo 构造）")

// IdentityAdminStaffRepo 实现 `identity.AdminStaffRepository`。
type IdentityAdminStaffRepo struct {
	identityBase
}

// NewIdentityAdminStaffRepo 构造员工适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityAdminStaffRepo(db *sql.DB) (*IdentityAdminStaffRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityAdminStaffRepo{identityBase: base}, nil
}

// 编译期断言：适配器必须真的满足域契约。
var _ identity.AdminStaffRepository = (*IdentityAdminStaffRepo)(nil)

// ready 报告适配器是否已构造。
func (r *IdentityAdminStaffRepo) ready() error {
	if r == nil || r.db == nil {
		return errAdminStaffRepoNil
	}
	return nil
}

// InTx 在同一事务内执行 fn（写路径）。
//
// 事务句柄经 ctx 传递（txScope）：fn 里任何经由本适配器的方法都会自动走
// 同一事务，因此「改主表 + 换关联表」不会出现只提交一半的行。
func (r *IdentityAdminStaffRepo) InTx(ctx context.Context, fn func(context.Context) error) error {
	if err := r.ready(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("adapter: InTx 的回调不能为 nil")
	}
	// 嵌套调用直接复用外层事务（不建 savepoint）：当前没有调用方需要内层回滚。
	if scopeFrom(ctx) != nil {
		return fn(ctx)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启事务失败: %w", err)
	}
	if fnErr := fn(withTxScope(ctx, &txScope{tx: tx, q: dbgen.New(tx)})); fnErr != nil {
		// 回滚失败不能掩盖原始错误：用 errors.Join 同时保留两者。
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cErr := tx.Commit(); cErr != nil {
		return fmt.Errorf("adapter: 提交事务失败: %w", cErr)
	}
	return nil
}

// List 按条件分页列出员工（含角色并集）。
func (r *IdentityAdminStaffRepo) List(ctx context.Context,
	q identity.AdminStaffListQuery) ([]identity.AdminStaff, int64, error) {
	if err := r.ready(); err != nil {
		return nil, 0, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}
	args, err := adminStaffListArgs(q, true)
	if err != nil {
		return nil, 0, err
	}

	total, err := queries.CountAdminStaff(ctx, dbgen.CountAdminStaffParams{
		Status: args.Status, RoleID: args.RoleID, Keyword: args.Keyword,
	})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计员工失败: %w", err)
	}
	if total == 0 {
		// 空集直接返回：无行时不必再查一次列表（也避免「必须扫一次空表」）。
		return []identity.AdminStaff{}, 0, nil
	}

	rows, err := queries.ListAdminStaff(ctx, args)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询员工列表失败: %w", err)
	}
	out := make([]identity.AdminStaff, 0, len(rows))
	ids := make([]uint64, 0, len(rows))
	for i := range rows {
		out = append(out, identity.AdminStaff{
			ID:          rows[i].ID,
			Username:    rows[i].Username,
			DisplayName: identityNullToString(rows[i].Nickname),
			Email:       identityNullToStringPtr(rows[i].Email),
			Status:      identity.AdminStatus(rows[i].Status),
			MFAEnabled:  rows[i].MfaEnabledAt.Valid,
			LastLoginAt: identityNullToTimePtr(rows[i].LastLoginAt),
			LastLoginIP: identityNullToStringPtr(rows[i].LastLoginIp),
			CreatedAt:   rows[i].CreatedAt,
			UpdatedAt:   rows[i].UpdatedAt,
		})
		ids = append(ids, rows[i].ID)
	}

	rolesByAdmin, err := r.rolesByAdminIDs(ctx, queries, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range out {
		if roles, ok := rolesByAdmin[out[i].ID]; ok {
			out[i].Roles = roles
		} else {
			// 空切片而不是 nil：响应里 roles 必须是 []（契约 required），
			// nil 会序列化成 null 让前端 forEach 直接崩。
			out[i].Roles = []identity.AdminRole{}
		}
	}
	return out, total, nil
}

// adminStaffListArgs 把查询条件翻译成生成查询的参数。
//
// 单独抽出来是为了让 List 与「Count 必须用同一段 WHERE」这件事**共享同一份**
// 参数构造：COUNT 与 SELECT 的参数结构不同（前者没有 Limit/Offset），
// 但三个过滤字段完全一致——按 withPaging 区分。
func adminStaffListArgs(q identity.AdminStaffListQuery,
	withPaging bool) (dbgen.ListAdminStaffParams, error) {
	args := dbgen.ListAdminStaffParams{}
	if q.Status != nil {
		if !q.Status.Valid() {
			return args, fmt.Errorf("adapter: 员工状态过滤取值非法：%d", int8(*q.Status))
		}
		args.Status = sql.NullInt16{Int16: int16(int8(*q.Status)), Valid: true}
	}
	if q.RoleID != nil {
		if *q.RoleID == 0 {
			return args, errors.New("adapter: 角色 ID 过滤不能为 0")
		}
		args.RoleID = sql.NullInt64{Int64: int64(*q.RoleID), Valid: true}
	}
	if kw := strings.TrimSpace(q.Keyword); kw != "" {
		// 用 `!` 作转义符（SQL 里逐条 LIKE 已声明 ESCAPE '!'）：
		// 不转义时搜 `_` 会匹配任意字符、搜 `%` 会匹配全表。
		args.Keyword = sql.NullString{String: "%" + escapeLike(kw) + "%", Valid: true}
	}
	if withPaging {
		if q.Limit <= 0 || q.Offset < 0 {
			return args, fmt.Errorf("adapter: 员工列表分页参数非法（limit=%d offset=%d）",
				q.Limit, q.Offset)
		}
		args.Limit = q.Limit
		args.Offset = q.Offset
	}
	return args, nil
}

// Get 按 ID 读取员工（含角色）；不存在返回 identity.ErrAdminNotFound。
func (r *IdentityAdminStaffRepo) Get(ctx context.Context,
	id uint64) (*identity.AdminStaff, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := queries.GetAdminStaffByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrAdminNotFound
		}
		return nil, fmt.Errorf("adapter: 查询员工失败: %w", err)
	}
	staff := &identity.AdminStaff{
		ID:          row.ID,
		Username:    row.Username,
		DisplayName: identityNullToString(row.Nickname),
		Email:       identityNullToStringPtr(row.Email),
		Status:      identity.AdminStatus(row.Status),
		MFAEnabled:  row.MfaEnabledAt.Valid,
		LastLoginAt: identityNullToTimePtr(row.LastLoginAt),
		LastLoginIP: identityNullToStringPtr(row.LastLoginIp),
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}
	rolesByAdmin, err := r.rolesByAdminIDs(ctx, queries, []uint64{id})
	if err != nil {
		return nil, err
	}
	staff.Roles = rolesByAdmin[id]
	if staff.Roles == nil {
		staff.Roles = []identity.AdminRole{}
	}
	return staff, nil
}

// rolesByAdminIDs 批量读取一批员工的角色并按员工 ID 分组。
//
// 生成查询的 ORDER BY 已经保证「主角色最前、其余按角色 id 升序」，
// 这里只做分组，**不重排**——重排会让排序真源出现两份。
func (r *IdentityAdminStaffRepo) rolesByAdminIDs(ctx context.Context,
	queries *dbgen.Queries, ids []uint64) (map[uint64][]identity.AdminRole, error) {
	out := make(map[uint64][]identity.AdminRole, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := queries.ListAdminRolesForStaff(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询员工角色失败: %w", err)
	}
	for i := range rows {
		role, rerr := identityStaffRoleFromRaw(rows[i].ID, rows[i].Name, rows[i].Label,
			rows[i].CreatedAt, rows[i].UpdatedAt, rows[i].Permissions)
		if rerr != nil {
			return nil, rerr
		}
		out[rows[i].AdminUserID] = append(out[rows[i].AdminUserID], *role)
	}
	return out, nil
}

// identityStaffRoleFromRaw 把一行角色搬成域模型（权限 JSON 解析 fail-closed）。
//
// 解析失败必须**报错**而不是当成空数组：那会把一条坏角色行变成「合法但
// 无权限」，或者更糟——静默放行一个本该有权限的员工。
func identityStaffRoleFromRaw(id uint64, name string, label sql.NullString,
	createdAt, updatedAt time.Time, raw json.RawMessage) (*identity.AdminRole, error) {
	perms := make([]string, 0, 8)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &perms); err != nil {
			return nil, fmt.Errorf("adapter: 角色 %d 的权限码不是 JSON 字符串数组: %w", id, err)
		}
	}
	for _, code := range perms {
		if code == "" {
			return nil, fmt.Errorf("adapter: 角色 %d 的权限码含空串（数据损坏）", id)
		}
	}
	return &identity.AdminRole{
		ID:          id,
		Name:        name,
		Label:       identityNullToString(label),
		Permissions: perms,
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
	}, nil
}

// RolesByIDs 按 ID 批量读角色；缺任何一个返回 identity.ErrRoleNotFound。
func (r *IdentityAdminStaffRepo) RolesByIDs(ctx context.Context,
	roleIDs []uint64) ([]identity.AdminRole, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if len(roleIDs) == 0 {
		return []identity.AdminRole{}, nil
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := queries.ListAdminRolesByIDs(ctx, roleIDs)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询角色失败: %w", err)
	}
	byID := make(map[uint64]identity.AdminRole, len(rows))
	for i := range rows {
		role, rerr := identityStaffRoleFromRaw(rows[i].ID, rows[i].Name, rows[i].Label,
			rows[i].CreatedAt, rows[i].UpdatedAt, rows[i].Permissions)
		if rerr != nil {
			return nil, rerr
		}
		byID[role.ID] = *role
	}
	// **按入参顺序**返回，且缺任何一个都报错（不静默跳过）。
	out := make([]identity.AdminRole, 0, len(roleIDs))
	for _, id := range roleIDs {
		role, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: 角色 %d 不存在", identity.ErrRoleNotFound, id)
		}
		out = append(out, role)
	}
	return out, nil
}

// Insert 新建管理员，返回新 ID。
func (r *IdentityAdminStaffRepo) Insert(ctx context.Context, in identity.AdminStaffCreate,
	roleID uint64, passwordHash string) (uint64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	if roleID == 0 {
		return 0, errors.New("adapter: 新建员工必须带主角色 ID")
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	res, err := queries.InsertAdminStaff(ctx, dbgen.InsertAdminStaffParams{
		Username:     in.Username,
		PasswordHash: passwordHash,
		RoleID:       roleID,
		Nickname:     nullStringFromPtr(in.DisplayName),
		Email:        nullStringFromPtr(in.Email),
	})
	if err != nil {
		// 唯一键冲突（uk_username）翻译成域冲突码：调用方要能回 409，
		// 而不是把「用户名已存在」报成 500。
		if isDuplicateKey(err) {
			return 0, fmt.Errorf("%w: 登录账号已存在", identity.ErrAdminUsernameTaken)
		}
		return 0, fmt.Errorf("adapter: 新建员工失败: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取新建员工的 ID 失败: %w", err)
	}
	if id <= 0 {
		return 0, errors.New("adapter: 新建员工返回了非正 ID（驱动行为异常）")
	}
	return uint64(id), nil
}

// Update 全量覆盖可写列。
func (r *IdentityAdminStaffRepo) Update(ctx context.Context, id uint64, displayName string,
	email *string, roleID uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	if roleID == 0 {
		return errors.New("adapter: 更新员工必须带主角色 ID")
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if upErr := queries.UpdateAdminStaff(ctx, dbgen.UpdateAdminStaffParams{
		Nickname: nullStringFromPtr(&displayName),
		Email:    nullStringFromPtr(email),
		RoleID:   roleID,
		ID:       id,
	}); upErr != nil {
		return fmt.Errorf("adapter: 更新员工失败: %w", upErr)
	}
	return nil
}

// Delete 硬删管理员。
func (r *IdentityAdminStaffRepo) Delete(ctx context.Context, id uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if delErr := queries.DeleteAdminStaff(ctx, id); delErr != nil {
		return fmt.Errorf("adapter: 删除员工失败: %w", delErr)
	}
	return nil
}

// ReplaceRoles 全量替换关联表绑定（删光再插）。
func (r *IdentityAdminStaffRepo) ReplaceRoles(ctx context.Context, id uint64,
	roleIDs []uint64) error {
	if err := r.ready(); err != nil {
		return err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if delErr := queries.DeleteAdminUserRolesByStaff(ctx, id); delErr != nil {
		return fmt.Errorf("adapter: 清空员工角色绑定失败: %w", delErr)
	}
	for _, roleID := range roleIDs {
		if roleID == 0 {
			return errors.New("adapter: 角色 ID 不能为 0")
		}
		if insErr := queries.InsertAdminUserRole(ctx, dbgen.InsertAdminUserRoleParams{
			AdminUserID: id, RoleID: roleID,
		}); insErr != nil {
			return fmt.Errorf("adapter: 写入员工角色绑定失败: %w", insErr)
		}
	}
	return nil
}

// UpdateStatus 修改启用状态，返回受影响行数。
func (r *IdentityAdminStaffRepo) UpdateStatus(ctx context.Context, id uint64,
	status identity.AdminStatus) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	affected, err := queries.UpdateAdminStaffStatus(ctx, dbgen.UpdateAdminStaffStatusParams{
		Status: int8(status), ID: id,
	})
	if err != nil {
		return 0, fmt.Errorf("adapter: 更新员工状态失败: %w", err)
	}
	return affected, nil
}

// UpdatePassword 写入新的口令哈希。
func (r *IdentityAdminStaffRepo) UpdatePassword(ctx context.Context, id uint64,
	passwordHash string) error {
	if err := r.ready(); err != nil {
		return err
	}
	if strings.TrimSpace(passwordHash) == "" {
		return errors.New("adapter: 口令哈希不能为空")
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return err
	}
	if upErr := queries.UpdateAdminStaffPassword(ctx, dbgen.UpdateAdminStaffPasswordParams{
		PasswordHash: passwordHash, ID: id,
	}); upErr != nil {
		return fmt.Errorf("adapter: 更新员工口令失败: %w", upErr)
	}
	return nil
}

// CountOtherActiveSuperAdmins 统计除 id 外仍启用的超管数。
func (r *IdentityAdminStaffRepo) CountOtherActiveSuperAdmins(ctx context.Context,
	id uint64) (int64, error) {
	if err := r.ready(); err != nil {
		return 0, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	n, err := queries.CountOtherActiveSuperAdmins(ctx, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计其他超管失败: %w", err)
	}
	return n, nil
}

// LockOtherActiveSuperAdminIDs 行锁读取除 id 外仍启用的超管 ID（FOR UPDATE）。
//
// **必须在事务内调用**：否则 FOR UPDATE 在语句结束即释放，起不到串行化作用。
func (r *IdentityAdminStaffRepo) LockOtherActiveSuperAdminIDs(ctx context.Context,
	id uint64) ([]uint64, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	ids, err := queries.LockActiveSuperAdminIDs(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("adapter: 行锁读取其他超管失败: %w", err)
	}
	return ids, nil
}
