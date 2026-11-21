package adapter

// identity_role.go —— identity.RoleRepository 的 MySQL 实现。
//
// # 事务边界
//
// 域服务的 Create / Update / Delete / Copy 都是「读-判-写」序列，判定依赖
// 库内现状（内置名、是否仍有人使用、改名是否撞 uk_name）。若这些判定落在
// 自动提交的单条语句上，两个并发请求会同时通过判定——因此每个写方法都经
// `runRoleTx` 包住，内部用行锁读（GetRoleForUpdate）串行化：
//
//	Create  ：无行可锁（新行），靠 uk_name 唯一键 + 1062 翻译兜住
//	Update  ：GetRoleForUpdate 锁住目标行 → UpdateRole → 回读
//	Delete  ：GetRoleForUpdate 锁住目标行 → CountRoleUsers 判定 → DeleteRole
//	Copy    ：读源行（不加锁：源不会被本操作改动）→ 走 Create 的路径
//
// **已在事务里时必须加入外层**，不能另开一个：database/sql 不支持嵌套事务，
// 再开会落到另一条连接，行锁与写入从此不在同一事务里，外层回滚也撤不回它。
//
// **不锁 identity_admin_users**：CountRoleUsers 是读快照，与外键 RESTRICT
// 共同保证「删不掉仍被使用的角色」——外键是最终防线，计数只是为了让 409
// 取代 500。并发下若计数为 0 但恰好有人同时绑定，1451 会被翻译成同一个
// ErrRoleInUse，语义一致。
//
// # 错误翻译
//
//   - MySQL 1062（uk_name）→ identity.ErrRoleNameTaken
//   - MySQL 1451（外键 RESTRICT）→ identity.ErrRoleInUse
//   - sql.ErrNoRows → identity.ErrRoleNotFound
//
// 三条都是**正常业务结果**（409 / 404），不是数据损坏；吞掉它们会让运营
// 看到 500，把「角色名重复」误报成服务端故障。
//
// # 时间戳必须回读
//
// created_at / updated_at / staff_count 由 DB 默认值与列 ON UPDATE 生成
// （审计时间的唯一真源），域模型里没有它们。写入后不回读会让响应把时间渲染成
// `0001-01-01T00:00:00Z`、把 staff_count 渲染成 0——调用方会以为这是
// 2000 年前创建、无人绑定的角色。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/identity"
)

// errRoleAdapterNotReady 表示适配器未注入 DB（写路径）。
//
// 与 errIdentityRepoNil 分开：读路径用后者，写路径还要说明「写不进去」，
// 这样装配错误与查询失败在日志里能区分开。
var errRoleAdapterNotReady = errors.New("adapter: 角色仓储未初始化（请用 NewIdentityRoleRepo 构造）")

// IdentityRoleRepo 实现 identity.RoleRepository。
//
// 嵌入 identityBase 以复用 `queries` / `executor` 的事务作用域选择：
// 本仓储的读写都必须能看到 ctx 上携带的事务，否则行锁保护是空的。
type IdentityRoleRepo struct {
	identityBase
}

// NewIdentityRoleRepo 构造。
func NewIdentityRoleRepo(db *sql.DB) (*IdentityRoleRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityRoleRepo{base}, nil
}

var _ identity.RoleRepository = (*IdentityRoleRepo)(nil)

// ready 校验适配器已装配。
func (r *IdentityRoleRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errRoleAdapterNotReady
	}
	return nil
}

// queries 返回当前应当使用的 Queries，并校验事务作用域的一致性。
//
// 不能用 identityBase.queries：它只检查 `s.q`，而 `s.q != nil && s.tx == nil`
// 是**不一致的作用域**（事务句柄丢了但查询还在），此时静默用 s.q 会脱离事务
// 写库——行锁与提交都不在调用方以为的那个事务里。这种形态只可能来自装配错误，
// 必须显式报错。
//
// 未装配时返回 `errIdentityRepoNil`（与 identity 域其它读路径同一个哨兵）：
// 「仓储没构造」在所有适配器上是同一类故障，不该随方法不同而换一个名字。
func (r *IdentityRoleRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errIdentityScopeTxNil
		}
		if s.q == nil {
			return nil, errIdentityScopeQueriesNil
		}
		return s.q, nil
	}
	if r == nil || r.q == nil {
		return nil, errIdentityRepoNil
	}
	return r.q, nil
}

// runRoleTx 在事务内执行 fn；已在事务里时加入外层事务。
//
// 不建 savepoint：当前没有调用方需要内层回滚。
func (r *IdentityRoleRepo) runRoleTx(ctx context.Context, fn func(context.Context) error) error {
	if err := r.ready(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("adapter: runRoleTx 的回调不能为 nil")
	}
	if scopeFrom(ctx) != nil {
		return fn(ctx)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启角色事务失败: %w", err)
	}
	if fnErr := fn(withTxScope(ctx, &txScope{tx: tx, q: dbgen.New(tx)})); fnErr != nil {
		// 回滚失败不能掩盖原始错误：用 errors.Join 同时保留两者。
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("adapter: 回滚角色事务失败: %w", rbErr))
		}
		return fnErr
	}
	if cErr := tx.Commit(); cErr != nil {
		return fmt.Errorf("adapter: 提交角色事务失败: %w", cErr)
	}
	return nil
}

// List 分页列出角色（含 staff_count）。
func (r *IdentityRoleRepo) List(ctx context.Context, q identity.RoleListQuery) ([]identity.Role, int64, error) {
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, 0, err
	}
	rows, err := queries.ListRoles(ctx, dbgen.ListRolesParams{Limit: q.Limit, Offset: q.Offset})
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出角色失败: %w", err)
	}
	total, err := queries.CountRoles(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计角色数失败: %w", err)
	}
	out := make([]identity.Role, 0, len(rows))
	for i := range rows {
		role, perr := roleFromListRow(&rows[i])
		if perr != nil {
			return nil, 0, perr
		}
		out = append(out, *role)
	}
	return out, total, nil
}

// Get 按 ID 读取（含 staff_count）。
func (r *IdentityRoleRepo) Get(ctx context.Context, id uint64) (*identity.Role, error) {
	queries, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := queries.GetRoleByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, identity.ErrRoleNotFound
		}
		return nil, fmt.Errorf("adapter: 查询角色 %d 失败: %w", id, err)
	}
	return roleFromGetRow(&row)
}

// Create 新建角色，并回填 ID、时间戳与 staff_count。
func (r *IdentityRoleRepo) Create(ctx context.Context, role *identity.Role) error {
	if role == nil {
		return errors.New("adapter: Create 的 role 不能为 nil")
	}
	perms, err := encodeRolePermissions(role.Permissions)
	if err != nil {
		return err
	}
	return r.runRoleTx(ctx, func(ctx context.Context) error {
		queries, qerr := r.queries(ctx)
		if qerr != nil {
			return qerr
		}
		res, ierr := queries.InsertRole(ctx, dbgen.InsertRoleParams{
			Name:        role.Name,
			Label:       roleLabel(role.Description),
			Permissions: perms,
		})
		if ierr != nil {
			return translateRoleWriteError(ierr, "新建角色")
		}
		id, lerr := res.LastInsertId()
		if lerr != nil {
			return fmt.Errorf("adapter: 读取新建角色 ID 失败: %w", lerr)
		}
		row, gerr := queries.GetRoleByID(ctx, uint64(id))
		if gerr != nil {
			return fmt.Errorf("adapter: 回读新建角色 %d 失败: %w", id, gerr)
		}
		created, perr := roleFromGetRow(&row)
		if perr != nil {
			return perr
		}
		role.ID = created.ID
		role.CreatedAt = created.CreatedAt
		role.UpdatedAt = created.UpdatedAt
		role.StaffCount = created.StaffCount
		return nil
	})
}

// Update 整行更新（name / label / permissions），在事务内加行锁并回读。
func (r *IdentityRoleRepo) Update(ctx context.Context, role *identity.Role) error {
	if role == nil {
		return errors.New("adapter: Update 的 role 不能为 nil")
	}
	perms, err := encodeRolePermissions(role.Permissions)
	if err != nil {
		return err
	}
	return r.runRoleTx(ctx, func(ctx context.Context) error {
		queries, qerr := r.queries(ctx)
		if qerr != nil {
			return qerr
		}
		// 先锁行：不存在要在写入前判定（UPDATE 的受影响行数为 0 无法区分
		// 「行不存在」与「新旧值相同」，见 roles.sql 的说明）。
		if _, lerr := queries.GetRoleForUpdate(ctx, role.ID); lerr != nil {
			if errors.Is(lerr, sql.ErrNoRows) {
				return identity.ErrRoleNotFound
			}
			return fmt.Errorf("adapter: 锁定角色 %d 失败: %w", role.ID, lerr)
		}
		if _, uerr := queries.UpdateRole(ctx, dbgen.UpdateRoleParams{
			Name:        role.Name,
			Label:       roleLabel(role.Description),
			Permissions: perms,
			ID:          role.ID,
		}); uerr != nil {
			return translateRoleWriteError(uerr, "更新角色")
		}
		// 回读在事务内：拿到 DB 生成的 updated_at，且不与并发写入交错。
		row, gerr := queries.GetRoleByID(ctx, role.ID)
		if gerr != nil {
			return fmt.Errorf("adapter: 回读更新后的角色 %d 失败: %w", role.ID, gerr)
		}
		updated, perr := roleFromGetRow(&row)
		if perr != nil {
			return perr
		}
		role.CreatedAt = updated.CreatedAt
		role.UpdatedAt = updated.UpdatedAt
		role.StaffCount = updated.StaffCount
		return nil
	})
}

// Delete 删除角色；不存在返回 ErrRoleNotFound，仍被使用返回 ErrRoleInUse。
func (r *IdentityRoleRepo) Delete(ctx context.Context, id uint64) error {
	return r.runRoleTx(ctx, func(ctx context.Context) error {
		queries, qerr := r.queries(ctx)
		if qerr != nil {
			return qerr
		}
		if _, lerr := queries.GetRoleForUpdate(ctx, id); lerr != nil {
			if errors.Is(lerr, sql.ErrNoRows) {
				return identity.ErrRoleNotFound
			}
			return fmt.Errorf("adapter: 锁定角色 %d 失败: %w", id, lerr)
		}
		// 行锁之后计数：两个并发的删除请求会串行，后到的那个看到行已消失。
		n, cerr := queries.CountRoleUsers(ctx, dbgen.CountRoleUsersParams{RoleID: id})
		if cerr != nil {
			return fmt.Errorf("adapter: 统计角色 %d 的使用人数失败: %w", id, cerr)
		}
		if n > 0 {
			return identity.ErrRoleInUse
		}
		if _, derr := queries.DeleteRole(ctx, id); derr != nil {
			return translateRoleWriteError(derr, "删除角色")
		}
		return nil
	})
}

// CountUsers 返回绑定到该角色的管理员人数（并集口径）。
func (r *IdentityRoleRepo) CountUsers(ctx context.Context, id uint64) (int64, error) {
	queries, err := r.queries(ctx)
	if err != nil {
		return 0, err
	}
	n, err := queries.CountRoleUsers(ctx, dbgen.CountRoleUsersParams{RoleID: id})
	if err != nil {
		return 0, fmt.Errorf("adapter: 统计角色 %d 的使用人数失败: %w", id, err)
	}
	return n, nil
}

// NameExists 报告角色标识是否已被占用（排除 exceptID 自身）。
func (r *IdentityRoleRepo) NameExists(ctx context.Context, name string, exceptID uint64) (bool, error) {
	queries, err := r.queries(ctx)
	if err != nil {
		return false, err
	}
	id, err := queries.GetRoleByName(ctx, name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("adapter: 查询角色名 %q 失败: %w", name, err)
	}
	// 预检同时服务「Create 会不会撞 uk_name」与「改名后会不会撞」：
	// 后者必须排除自身，把角色改成自己的名字不算冲突。
	return id != exceptID, nil
}

// ── 行 → 域模型 ──

func roleFromListRow(row *dbgen.ListRolesRow) (*identity.Role, error) {
	perms, err := decodeRolePermissions(row.Permissions)
	if err != nil {
		return nil, fmt.Errorf("adapter: 角色 %d 的权限数组无法解析: %w", row.ID, err)
	}
	return &identity.Role{
		ID:          row.ID,
		Name:        row.Name,
		Description: row.Label.String,
		Permissions: perms,
		StaffCount:  row.StaffCount,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}, nil
}

func roleFromGetRow(row *dbgen.GetRoleByIDRow) (*identity.Role, error) {
	perms, err := decodeRolePermissions(row.Permissions)
	if err != nil {
		return nil, fmt.Errorf("adapter: 角色 %d 的权限数组无法解析: %w", row.ID, err)
	}
	return &identity.Role{
		ID:          row.ID,
		Name:        row.Name,
		Description: row.Label.String,
		Permissions: perms,
		StaffCount:  row.StaffCount,
		CreatedAt:   row.CreatedAt,
		UpdatedAt:   row.UpdatedAt,
	}, nil
}

// ── 列的编解码 ──

// roleLabel 把 description 映射到 label 列。
//
// 空串存 NULL 而不是空串：`label` 是「显示名」的可选列，而空串会被前端
// 渲染成一个空标签（视觉上像坏了），NULL 才是「未填写」。
func roleLabel(desc string) sql.NullString {
	if strings.TrimSpace(desc) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: desc, Valid: true}
}

// encodeRolePermissions 把权限码数组编码成 JSON 列。
//
// **空数组存 `[]` 而不是 NULL**：permissions 是 NOT NULL 列，且「没有任何
// 权限」在角色上语义明确，空数组让读路径不必为 NULL 额外分支。
func encodeRolePermissions(codes []string) (json.RawMessage, error) {
	if codes == nil {
		codes = []string{}
	}
	raw, err := json.Marshal(codes)
	if err != nil {
		return nil, fmt.Errorf("adapter: 编码角色权限数组失败: %w", err)
	}
	return json.RawMessage(raw), nil
}

// decodeRolePermissions 解析 JSON 权限码数组。
//
// 非数组 / 元素不是字符串 / 出现空串时**报错**而不是返回空：权限由授权
// 判定使用，静默清空会让一个角色在无提示的情况下失去全部权限；空串权限码
// 更糟——它永远匹配不上任何真实权限，却让 `len(perms)` 看起来非零，
// 排查时会被当成「有权限但没生效」。
func decodeRolePermissions(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	var codes []string
	if err := json.Unmarshal(raw, &codes); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(codes))
	for i, code := range codes {
		if strings.TrimSpace(code) == "" {
			return nil, fmt.Errorf("第 %d 个权限码为空串", i+1)
		}
		out = append(out, code)
	}
	return out, nil
}

// ── MySQL 约束 → 域哨兵 ──

// translateRoleWriteError 把 MySQL 约束冲突翻译成域哨兵。
//
// **不回传驱动原文**：1062 的消息里含冲突的角色名，而角色名是业务数据，
// 不该出现在服务端错误文本里；域哨兵本身已足够定位（哪个操作 + 哪个冲突）。
func translateRoleWriteError(err error, action string) error {
	if isDuplicateKey(err) {
		return identity.ErrRoleNameTaken
	}
	if isForeignKeyRestrict(err) {
		return identity.ErrRoleInUse
	}
	return fmt.Errorf("adapter: %s失败: %w", action, err)
}

// isForeignKeyRestrict 只认 1451（父行仍被引用）。
//
// **不含 1452**（子行引用的父不存在）：删除角色时 1452 意味着「有其他行引用了
// 一个不存在的角色 ID」，那是数据损坏而不是「角色仍在使用」，混进来会把
// 数据损坏报成 409 让运营误以为只是有人绑着。
func isForeignKeyRestrict(err error) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == 1451
}
