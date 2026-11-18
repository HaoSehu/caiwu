package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/serviceconsole"
)

// ServiceconsoleMenuRepo 把 `dbgen.Queries` 适配成
// `serviceconsole.MenuProfileRepository`。
//
// **只做形状转换与事务边界**：菜单键/动作键的字符集、上限、重复项、空菜单
// 都由 serviceconsole 域判定；JSON 列在这里**原样搬运**，不解析、不归一化。
// 读路径遇到坏 JSON 时报什么错、是否回落默认菜单，是域服务层的决定
// （见 MenuService.Resolve）；适配器若在此处「顺手修一下」，域层的
// 「坏数据必须暴露」契约就失效了。
type ServiceconsoleMenuRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// errServiceconsoleMenuRepoNil 表示适配器未注入 DB。
//
// 用哨兵而不是裸 errors.New：调用方（cmd/api 装配、测试）能 errors.Is 区分
// 「装配错误」与「查询失败」。
var errServiceconsoleMenuRepoNil = errors.New(
	"adapter: ServiceconsoleMenuRepo 未初始化（请用 NewServiceconsoleMenuRepo 构造）")

// errServiceconsoleMenuKeysNil 表示写入载荷的菜单键为 nil。
//
// menu_keys_json 是 NOT NULL 且库上有「必须是 JSON 数组」的 CHECK，
// json.Marshal(nil 切片) 得到字面量 `null`，会被 CHECK 拒绝。域服务在调用
// 前已校验非空；这里显式拒绝是为了让违约的调用方拿到可定位的错误，
// 而不是一个来自数据库的 3819。
var errServiceconsoleMenuKeysNil = errors.New(
	"adapter: MenuKeys 为 nil，不能写入 NOT NULL 的 menu_keys_json")

// NewServiceconsoleMenuRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
//
// 需要 `*sql.DB`（而不是只收 Queries）是因为 Save 必须自己开事务：
// sqlc 的 UpsertMenuProfile 注释明确要求「upsert 后在同一事务里读回落库行」
// （MySQL 没有 RETURNING，事务外二次读取可能读到别人覆盖后的结果）。
func NewServiceconsoleMenuRepo(db *sql.DB) (*ServiceconsoleMenuRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ServiceconsoleMenuRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：本适配器满足 serviceconsole 的仓储契约。
var _ serviceconsole.MenuProfileRepository = (*ServiceconsoleMenuRepo)(nil)

// ListAll 返回全部客户类型模板。
//
// 契约要求无数据时返回**空切片而非 nil**：调用方会直接 range / len，
// nil 与空切片在 JSON 序列化上也不同。
func (r *ServiceconsoleMenuRepo) ListAll(ctx context.Context) ([]serviceconsole.MenuProfileRow, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListMenuProfiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("adapter: 列出菜单模板失败: %w", err)
	}
	out := make([]serviceconsole.MenuProfileRow, 0, len(rows))
	for i := range rows {
		out = append(out, toServiceconsoleMenuRow(&rows[i]))
	}
	return out, nil
}

// GetByCustomerType 按客户类型读一份模板。
//
// 无行返回 `(nil, nil)`——「没有配置」是正常状态（客户端回落默认菜单），
// 不是故障。映射错误会把每个未配置分群的导航请求变成 500。
func (r *ServiceconsoleMenuRepo) GetByCustomerType(
	ctx context.Context, customerType string,
) (*serviceconsole.MenuProfileRow, error) {
	q, err := r.queries(ctx)
	if err != nil {
		return nil, err
	}
	row, err := q.GetMenuProfileByCustomerType(ctx, customerType)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("adapter: 读取客户类型 %q 的菜单模板失败: %w", customerType, err)
	}
	out := toServiceconsoleMenuRow(&row)
	return &out, nil
}

// Save 原子 upsert 一份模板并返回**落库后**的行。
//
// 单条 `INSERT ... ON DUPLICATE KEY UPDATE`（version 自增）保证并发保存
// 不丢更新，且每次保存都产生新版本号（缓存键随之失效）；随后在同一事务内
// 读回该行，拿到库生成的 id/version/updated_at。绝不先 SELECT 再写。
//
// 若 ctx 上已挂着事务作用域（外层 InTx），直接复用该事务，不再嵌套开启
// ——另开一个连接读回的行看不到本事务未提交的 upsert。
func (r *ServiceconsoleMenuRepo) Save(
	ctx context.Context, in serviceconsole.MenuProfileWrite,
) (*serviceconsole.MenuProfileRow, error) {
	menuJSON, err := encodeMenuKeys(in.MenuKeys)
	if err != nil {
		return nil, err
	}
	whitelistJSON, err := encodeActionWhitelist(in.ActionWhitelist)
	if err != nil {
		return nil, err
	}
	params := dbgen.UpsertMenuProfileParams{
		CustomerType: string(in.CustomerType),
		// 直接搬运已序列化的 JSON 字节，不做任何业务判断
		MenuKeysJson:        jsonToPtr(menuJSON),
		ActionWhitelistJson: jsonToPtr(whitelistJSON),
	}

	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errors.New("adapter: 事务作用域里的 Queries 为 nil")
		}
		return upsertAndReadMenuProfile(ctx, s.q, params)
	}

	if r == nil || r.db == nil {
		return nil, errServiceconsoleMenuRepoNil
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("adapter: 开启保存菜单模板事务失败: %w", err)
	}
	row, opErr := upsertAndReadMenuProfile(ctx, dbgen.New(tx), params)
	if opErr != nil {
		// 回滚失败并入错误：回滚失败说明连接可能已损坏，不能吞掉
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return nil, errors.Join(opErr, fmt.Errorf("adapter: 回滚保存菜单模板事务失败: %w", rbErr))
		}
		return nil, opErr
	}
	if cerr := tx.Commit(); cerr != nil {
		return nil, fmt.Errorf("adapter: 提交保存菜单模板事务失败: %w", cerr)
	}
	// 提交成功后仍调用 Rollback（database/sql 推荐做法）：已提交时返回
	// ErrTxDone，无害；未真正结束的连接能被兜住。
	if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
		return nil, fmt.Errorf("adapter: 提交后清理保存菜单模板事务失败: %w", rbErr)
	}
	return row, nil
}

// queries 返回「当前应当使用的 Queries」：有事务作用域就用事务内的。
//
// 本域接口没有 InTx，Save 自己开事务；但复用外层作用域仍然必要——
// 否则在别的事务里调用 Save 时，读回的会是事务外（尚未提交）的旧行。
func (r *ServiceconsoleMenuRepo) queries(ctx context.Context) (*dbgen.Queries, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.q == nil {
			return nil, errors.New("adapter: 事务作用域里的 Queries 为 nil")
		}
		return s.q, nil
	}
	if r == nil || r.q == nil {
		return nil, errServiceconsoleMenuRepoNil
	}
	return r.q, nil
}

// upsertAndReadMenuProfile 在**同一事务的 Queries** 上完成 upsert + 读回。
//
// 读回不是为了「确认存在」而是为了拿到库生成的 id/version/updated_at。
// 若读不到行，说明事务/查询语义被破坏（例如 upsert 走了另一连接），
// 此时**必须报错**：返回 `(nil, nil)` 会让域服务误判为「没配置」。
func upsertAndReadMenuProfile(
	ctx context.Context, q *dbgen.Queries, params dbgen.UpsertMenuProfileParams,
) (*serviceconsole.MenuProfileRow, error) {
	if _, err := q.UpsertMenuProfile(ctx, params); err != nil {
		return nil, fmt.Errorf("adapter: 保存客户类型 %q 的菜单模板失败: %w", params.CustomerType, err)
	}
	row, err := q.GetMenuProfileByCustomerType(ctx, params.CustomerType)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf(
				"adapter: 保存客户类型 %q 的菜单模板后读回落库行失败：同一事务内查不到该行",
				params.CustomerType)
		}
		return nil, fmt.Errorf("adapter: 读取保存后的菜单模板失败: %w", err)
	}
	out := toServiceconsoleMenuRow(&row)
	return &out, nil
}

// toServiceconsoleMenuRow 把 sqlc 行转成域的持久化视图。
//
// **只做字段搬运**：JSON 列保持原样（字节拷贝，脱离驱动缓冲区），
// 解析与校验由 serviceconsole.ParseMenuProfileRow 完成。
func toServiceconsoleMenuRow(row *dbgen.ServiceconsoleCustomerMenuProfile) serviceconsole.MenuProfileRow {
	return serviceconsole.MenuProfileRow{
		ID:           row.ID,
		CustomerType: row.CustomerType,
		MenuKeysJSON: cloneRawJSON(row.MenuKeysJson),
		// SQL NULL 时驱动扫描结果为 nil，原样保留「= 不额外限制」的语义；
		// 绝不能把 nil 归一成 `[]`（那表示「禁止全部动作」）。
		ActionWhitelistJSON: cloneRawJSON(jsonOrEmpty(row.ActionWhitelistJson)),
		Version:             row.Version,
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}
}

// cloneRawJSON 复制 JSON 字节；nil 保持 nil。
func cloneRawJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out
}

// encodeMenuKeys 把菜单键序列化成 JSON 数组。
//
// nil 显式拒绝：json.Marshal(nil) 得到 `null`，会被列约束拒绝。
func encodeMenuKeys(keys []string) (json.RawMessage, error) {
	if keys == nil {
		return nil, errServiceconsoleMenuKeysNil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化菜单键失败: %w", err)
	}
	return json.RawMessage(raw), nil
}

// encodeActionWhitelist 把动作白名单序列化成 JSON 数组。
//
// nil 表示「不额外限制」→ SQL NULL；非 nil 的空切片表示「禁止全部动作」→
// `[]`。两者语义不同，**禁止**把 nil 归一成 `[]`。
func encodeActionWhitelist(keys []string) (json.RawMessage, error) {
	if keys == nil {
		return nil, nil
	}
	raw, err := json.Marshal(keys)
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化动作白名单失败: %w", err)
	}
	return json.RawMessage(raw), nil
}

// ServiceconsoleCustomerType 实现 serviceconsole.CustomerTypeResolver。
//
// **跨域解析**：userID → customer_type 存在 identity_users 表里，
// 而 serviceconsole 域不能 import identity（域隔离）。
// 适配器放在 cmd/ 层可以同时看到两边，正当性见 doc.go 的说明。
type ServiceconsoleCustomerType struct {
	db *sql.DB
}

// NewServiceconsoleCustomerType 构造。
func NewServiceconsoleCustomerType(db *sql.DB) (*ServiceconsoleCustomerType, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &ServiceconsoleCustomerType{db: db}, nil
}

var _ serviceconsole.CustomerTypeResolver = (*ServiceconsoleCustomerType)(nil)

// CustomerTypeOf 查用户的客户分群。
//
// **用户不存在时返回错误**而不是默认分群：默认分群会让不存在的用户
// 拿到一份菜单，掩盖了「这个 userID 是伪造的」这一事实。
func (r *ServiceconsoleCustomerType) CustomerTypeOf(ctx context.Context, userID uint64) (serviceconsole.CustomerType, error) {
	if userID == 0 {
		return "", errors.New("adapter: userID 不能为 0")
	}
	var ct string
	err := r.db.QueryRowContext(ctx,
		"SELECT customer_type FROM identity_users WHERE id = ? AND deleted_at IS NULL",
		userID).Scan(&ct)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("adapter: 用户 %d 不存在或已删除", userID)
		}
		return "", fmt.Errorf("adapter: 查询用户分群失败: %w", err)
	}
	return serviceconsole.CustomerType(ct), nil
}
