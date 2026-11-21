// identity_service_status_refresh.go —— 批量服务状态刷新的适配器
// （`identity.ServiceStatusRefreshStore`）。
//
// 两个方法各自对应一条真实业务动作：
//
//	AssertServicesOwnedBy  查 catalog_services 的归属（只读白名单列：id / user_id）
//	Enqueue                写 platform_background_tasks（kind = service_status_refresh）
//
// # 为什么复用 platform_background_tasks 而不新建表
//
// 「异步刷新一批服务状态」需要的能力——排队、认领、进度、结果、失败原因、
// 去重——恰好就是后台任务表定义的全部（000043），而且它已经建好。新建一张
// `identity_service_status_refresh_jobs` 需要动 `db/migrations/**`，本批次禁止。
//
// # kind 不登记在 `background.TaskKind` 闭集里
//
// `internal/platform/background/task.go` 的 `TaskKind.Valid()` 是封闭集合
// （plugin_scan / plugin_upgrade / db_backup / log_cleanup / media_migration），
// 而该包不在本批改动边界内（只允许 `internal/identity/**`）。因此本适配器
// **直接写表**，kind 用字面量 `service_status_refresh`。
//
// 表上没有 kind 的 CHECK 约束（只有 status / progress / creator_type /
// finished 一致性四条），所以写入是合法的。代价是 `background.Service`
// 的用例层 API 用不上——但那层也只是 SQL 的薄封装，本文件实现的
// 「去重键 + 复用」语义与它逐行相同（见 Enqueue）。
//
// 登记进 coordinatorTodo：把 `service_status_refresh` 加入
// `background.TaskKind` 并把本适配器改为依赖 `background.Service`。
//
// # 为什么 worker 还不存在
//
// 本文件只负责「登记」。真正执行探测的 worker 属于 provisioning/upstream
// 域（`internal/provisioning/model.go` 明确写着上游状态 → catalog ServiceStatus
// 的翻译是同步服务的职责），而那个服务在本批次尚未实现。
// 结果是：本端点能受理并留下可查的任务，但任务会停在 pending 直到 worker 上线。
//
// 这是**有意**的、也是唯一诚实的做法：
//   - 假装受理成功（返回 200 + 「已刷新」）会让运营以为状态是新的；
//   - 干脆不实现端点（让 spec 的 `x-implemented: false` 保持）会让
//     「刷新」这个能力连排队都做不到。
//
// 运营可以从任务表看到「排队中」，这比一个谎言有用。
// 登记进 coordinatorTodo：上游状态探测 worker。
package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"caiwu/reconstruction/internal/identity"
)

// identityRefreshServicesKind 是后台任务表里的 kind 字面量。
//
// 与 `platform_background_tasks.kind` 的 VARCHAR(64) 兼容，且与
// `background.TaskKind` 的既有取值（全小写下划线）风格一致。
const identityRefreshServicesKind = "service_status_refresh"

// identityAssertServiceOwnedSQL 校验单个服务的归属。
//
// 只选主键：归属校验不需要任何业务列，多取一列就多一份泄露面。
// 读的是 `catalog_services`（服务实例的域内真源），与
// `admin_service_ops.sql` 的 `GetServiceOwnershipForAdmin` 同一口径——
// 这里手写是因为需要**逐 ID 批量**判定，而 sqlc 的那条是单条 :one。
const identityAssertServiceOwnedSQL = `SELECT id
FROM catalog_services
WHERE id = ? AND user_id = ?`

// identityFindActiveRefreshTaskSQL 查同去重键的未完成任务（去重复用）。
//
// 与 `platform_background_tasks` 的生成列 `dedupe_active` 的语义一致：
// 只有 pending/running 且 dedupe_key 非 NULL 时才参与去重。
const identityFindActiveRefreshTaskSQL = `SELECT id
FROM platform_background_tasks
WHERE kind = ? AND dedupe_key = ? AND status IN ('pending','running')
LIMIT 1`

// identityInsertRefreshTaskSQL 插入一条 pending 刷新任务。
//
// 列清单与 `CreateBackgroundTask` 逐字一致：kind / payload_json /
// dedupe_key / created_by_type / created_by_id。不写 status（DEFAULT 'pending'），
// 不写 progress（DEFAULT 0），不写 result/error/finished_at（可空）。
const identityInsertRefreshTaskSQL = `INSERT INTO platform_background_tasks
  (kind, payload_json, dedupe_key, created_by_type, created_by_id)
VALUES (?, ?, ?, ?, ?)`

// IdentityServiceStatusRefreshRepo 实现 `identity.ServiceStatusRefreshStore`。
type IdentityServiceStatusRefreshRepo struct {
	identityBase
}

// NewIdentityServiceStatusRefreshRepo 构造适配器；nil DB 直接拒绝（fail-closed）。
func NewIdentityServiceStatusRefreshRepo(db *sql.DB) (*IdentityServiceStatusRefreshRepo, error) {
	base, err := newIdentityBase(db)
	if err != nil {
		return nil, err
	}
	return &IdentityServiceStatusRefreshRepo{identityBase: base}, nil
}

// 编译期断言：适配器必须真的满足域接口。
var _ identity.ServiceStatusRefreshStore = (*IdentityServiceStatusRefreshRepo)(nil)

// ready 是零值守卫（理由同 IdentityMemberLevelAdminRepo.ready）。
func (r *IdentityServiceStatusRefreshRepo) ready() error {
	if r == nil {
		return errIdentityRepoNil
	}
	return nil
}

// AssertServicesOwnedBy 返回不属于该会员的服务 ID（保持入参顺序）。
//
// # 为什么逐条查而不是一条 IN
//
// 一条 `WHERE id IN (...) AND user_id = ?` 只能回答「哪些属于」，要拿到
// 「哪些**不**属于」还得把差集算回去；而差集一旦在 Go 侧算错（例如对
// 重复 ID 处理不当），rejected 就会与 accepted 对不上。逐条查让「不属于」
// 成为直接返回值，不需要二次推导。
//
// 代价是最多 50 次往返。对管理端手工操作可接受（且 50 是硬上限）；
// 若将来上限放宽，应改为一条 `SELECT id FROM catalog_services
// WHERE user_id = ? AND id IN (...)` 再求差集。
//
// # 数据库故障
//
// 任一条查询出错就整体返回 error（含 sql.ErrNoRows 以外的错误）。
// `sql.ErrNoRows` 表示「该 ID 不属于这个会员或不存在」，这**不是**故障，
// 而是正常的 rejected 情形——把它当 error 会让运营看到 500 而不是
// 「这 3 个 ID 不属于该会员」。
func (r *IdentityServiceStatusRefreshRepo) AssertServicesOwnedBy(ctx context.Context,
	userID uint64, serviceIDs []uint64) ([]uint64, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if userID == 0 {
		return nil, errors.New("adapter: 校验服务归属的会员 ID 不能为 0")
	}
	ex, err := r.executor(ctx)
	if err != nil {
		return nil, err
	}
	notOwned := make([]uint64, 0, 4)
	for _, serviceID := range serviceIDs {
		if serviceID == 0 {
			// 0 永远不可能是合法服务 ID；归入 rejected 而不是报错：
			// 领域层的 normalize 已经拦过 0，这里只是纵深防御。
			notOwned = append(notOwned, serviceID)
			continue
		}
		var gotID uint64
		scanErr := ex.QueryRowContext(ctx, identityAssertServiceOwnedSQL,
			serviceID, userID).Scan(&gotID)
		switch {
		case scanErr == nil:
			// 归属正确，不收进 notOwned。
		case errors.Is(scanErr, sql.ErrNoRows):
			notOwned = append(notOwned, serviceID)
		default:
			return nil, fmt.Errorf("adapter: 校验服务 %d 归属失败: %w", serviceID, scanErr)
		}
	}
	return notOwned, nil
}

// Enqueue 登记一条后台任务；命中未完成的同去重键任务时复用它。
//
// 语义与 `background.Service.Create` 的去重一致：
//   - 先查未完成的同键任务，命中则返回它的 ID + created=false；
//   - 未命中则插入；插入时撞上唯一键（`uk_dedupe_active`，说明两次查/插
//     之间别的请求抢先插入了同键任务）→ 回查一次并复用，
//     回查仍落空则返回错误（不能返回 0：那会让调用方以为任务建好了）。
func (r *IdentityServiceStatusRefreshRepo) Enqueue(ctx context.Context,
	in identity.ServiceStatusRefreshInput) (uint64, bool, error) {
	if err := r.ready(); err != nil {
		return 0, false, err
	}
	if in.UserID == 0 {
		return 0, false, errors.New("adapter: 刷新任务的会员 ID 不能为 0")
	}
	if in.AdminID == 0 {
		return 0, false, errors.New("adapter: 刷新任务的管理员 ID 不能为 0（无法审计是谁发起的）")
	}
	if len(in.ServiceIDs) == 0 {
		return 0, false, errors.New("adapter: 刷新任务的服务 ID 列表不能为空")
	}
	if strings.TrimSpace(in.DedupeKey) == "" {
		return 0, false, errors.New("adapter: 刷新任务缺少去重键")
	}

	ex, err := r.executor(ctx)
	if err != nil {
		return 0, false, err
	}

	if id, found, findErr := r.findActiveTask(ctx, ex, in.DedupeKey); findErr != nil {
		return 0, false, findErr
	} else if found {
		return id, false, nil
	}

	payload, perr := buildRefreshPayload(in)
	if perr != nil {
		return 0, false, perr
	}
	adminID, ok := uint64ToNullInt64(in.AdminID)
	if !ok {
		return 0, false, fmt.Errorf("adapter: 发起管理员 ID %d 超出 BIGINT 上限", in.AdminID)
	}
	res, execErr := ex.ExecContext(ctx, identityInsertRefreshTaskSQL,
		identityRefreshServicesKind, payload, in.DedupeKey, "admin", adminID)
	if execErr != nil {
		if isDuplicateKey(execErr) {
			// 查与插之间别的请求抢先插入了同键任务：回查并复用。
			id, found, findErr := r.findActiveTask(ctx, ex, in.DedupeKey)
			if findErr != nil {
				return 0, false, findErr
			}
			if found {
				return id, false, nil
			}
			// 回查落空：冲突行在两步之间结束了。重试一次插入会重新走
			// 上面的「查 → 插」流程；这里不递归，直接报错让调用方重试
			// （Create 的注释同样只重试两次，不无限循环）。
			return 0, false, fmt.Errorf(
				"adapter: 刷新任务去重键 %q 在插入与回查之间反复变更，请稍后重试: %w",
				in.DedupeKey, execErr)
		}
		return 0, false, fmt.Errorf("adapter: 登记刷新任务失败: %w", execErr)
	}
	id, idErr := res.LastInsertId()
	if idErr != nil {
		return 0, false, fmt.Errorf("adapter: 读取新建刷新任务主键失败: %w", idErr)
	}
	if id <= 0 {
		return 0, false, fmt.Errorf("adapter: 新建刷新任务返回非法主键 %d", id)
	}
	return uint64(id), true, nil // #nosec G115 -- 上一行已判界
}

// findActiveTask 查同去重键的未完成任务。
func (r *IdentityServiceStatusRefreshRepo) findActiveTask(ctx context.Context,
	ex identityExecer, dedupeKey string) (uint64, bool, error) {
	var id uint64
	err := ex.QueryRowContext(ctx, identityFindActiveRefreshTaskSQL,
		identityRefreshServicesKind, dedupeKey).Scan(&id)
	switch {
	case err == nil:
		return id, true, nil
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil
	default:
		return 0, false, fmt.Errorf("adapter: 查询进行中的刷新任务失败: %w", err)
	}
}

// buildRefreshPayload 构造任务 payload。
//
// payload 只放「执行任务所必需」的三样：会员、服务 ID 列表、发起时间。
// 不含管理员 ID（它已在 created_by_id 列）、不含任何 PII——
// 任务表会被运维的队列页面展示，多放一份数据就多一份泄露面。
func buildRefreshPayload(in identity.ServiceStatusRefreshInput) ([]byte, error) {
	type payload struct {
		UserID      uint64   `json:"user_id"`
		ServiceIDs  []uint64 `json:"service_ids"`
		RequestedAt string   `json:"requested_at"`
	}
	raw, err := json.Marshal(payload{
		UserID:      in.UserID,
		ServiceIDs:  in.ServiceIDs,
		RequestedAt: in.At.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return nil, fmt.Errorf("adapter: 序列化刷新任务参数失败: %w", err)
	}
	return raw, nil
}
