package adapter

// 系统设置（platform_settings）的仓储实现、敏感值加密与变更审计。
//
// # 对应关系
//
//	SettingsRepo       → settings.Repository   （ListByGroup / UpsertGroup / UpsertOne）
//	SettingsAuditRepo  → settings.AuditWriter  （RecordSettingsChange）
//	SettingsSecretCipher → settings.SecretCipher（Encrypt）
//
// # 为什么 SQL 全部走 sqlc 生成物
//
// 本域需要的四条语句（`ListPlatformSettingsByGroup` / `GetPlatformSetting` /
// `UpsertPlatformSetting` / `DeletePlatformSetting`）早已登记在
// `db/queries/platform/settings.sql` 并已生成（`db/gen/settings.sql.go`）。
// 新增手写 SQL 没有收益，反而会让「唯一键 `uk_group_item` 的 upsert 语义」
// 出现第二份实现——那正是并发下产生两条或丢更新的经典来源。
//
// # 密文格式必须与旧库逐字节兼容
//
// 旧系统 `App\Models\Setting` 对敏感键落库的是：
//
//	`enc:` + Laravel `Crypt::encryptString` 的 base64(json{iv,value,mac,tag})
//
// 迁移期两套实现**共用同一张表**：Go 写进去的值，旧后台仍要能解；旧后台写的
// 值，Go 侧（开放 API / 短信插件）仍要能读。因此这里复用
// `LaravelCryptCipher`（与 `internal/platform/apauth` 的解密逐字节对称），
// 只在外面加 `enc:` 前缀。**不要**另造一套格式——那会让迁移前后的凭据
// 互不可读，表现为「配置看着在、用起来全失败」。
//
// # 审计与业务不共享事务
//
// 审计走连接池（旁路），业务 upsert 走自己的事务。审计失败不回滚业务，
// 由域层记日志（见 internal/platform/settings/service.go 的 recordAudit）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/audit"
	"caiwu/reconstruction/internal/platform/settings"
)

// errSettingsRepoNotReady 是零值适配器（绕过构造函数）被调用时的错误。
//
// 报普通 error 而不是让 nil 指针 panic：panic 在 HTTP 层会被兜底成 500，
// 把「装配漏了」伪装成「服务端 bug」。
var errSettingsRepoNotReady = errors.New(
	"adapter: settings 仓储未初始化（请用 NewSettingsRepo 构造）")

// settingsAuditModule 是设置变更审计写入 `platform_activity_logs.module` 的值。
//
// 与旧库 operation log 的 module 口径一致：运营按 module 过滤审计时，
// 迁移前后的事件要落在同一处。
const settingsAuditModule = "settings"

// ─────────────────────────────────────────────────────────────
// 仓储
// ─────────────────────────────────────────────────────────────

// SettingsRepo 把 sqlc 生成物适配成 `settings.Repository`。
type SettingsRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSettingsRepo 构造设置仓储；nil DB 直接拒绝（fail-closed）。
func NewSettingsRepo(db *sql.DB) (*SettingsRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SettingsRepo）")
	}
	return &SettingsRepo{db: db, q: dbgen.New(db)}, nil
}

// 编译期断言：漏方法或签名漂移在编译期暴露。
var _ settings.Repository = (*SettingsRepo)(nil)

// ready 报告适配器是否已构造。
func (r *SettingsRepo) ready() error {
	if r == nil || r.db == nil || r.q == nil {
		return errSettingsRepoNotReady
	}
	return nil
}

// ListByGroup 返回某分组的全部行（按 item_key 升序，由 SQL 保证）。
//
// 无行返回空切片 + nil：域层要用「空」区分「未知分组且无行」（404）
// 与「已知分组暂无值」（回显默认值）。
func (r *SettingsRepo) ListByGroup(ctx context.Context, group string) ([]settings.Row, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if group == "" {
		return nil, errors.New("adapter: ListByGroup 的 group 不能为空")
	}
	rows, err := r.q.ListPlatformSettingsByGroup(ctx, group)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取平台设置分组 %q 失败: %w", group, err)
	}
	out := make([]settings.Row, 0, len(rows))
	for i := range rows {
		out = append(out, settings.Row{
			Key:   rows[i].ItemKey,
			Value: rows[i].ItemValue.String,
			// 来自数据库的行即「存在」，即使 item_value 是 NULL：
			// 「存在但为空」与「不存在」在 configured 判定上等价，
			// 但存在行意味着该分组能被识别（未知分组判定依赖行数）。
			Exists: true,
		})
	}
	return out, nil
}

// UpsertGroup 在同一事务内写入一组键值。
//
// 事务的意义：一组设置之间可能有互相约束（automation 的周期与时间），
// 只写一半会让服务端读到自相矛盾的配置。**不做合并**：调用方已决定写哪些键，
// 这里只负责原子写入。
func (r *SettingsRepo) UpsertGroup(ctx context.Context, group string, values map[string]string) error {
	if err := r.ready(); err != nil {
		return err
	}
	if group == "" {
		return errors.New("adapter: UpsertGroup 的 group 不能为空")
	}
	if len(values) == 0 {
		// 空集合不开启事务：调用方已经过滤掉了全部键（空敏感值/插件键），
		// 开一个空事务只会白占一次连接。
		return nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adapter: 开启设置写事务失败: %w", err)
	}
	q := dbgen.New(tx)
	// 按键名排序后再写：Go 的 map 遍历顺序随机，同一份入参会得到不同的
	// SQL 序列。排序后「同一请求 → 同一执行序列」，排障时的慢查询日志与
	// 死锁报告才有可比性（多行间没有依赖，顺序不影响正确性）。
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		value := values[key]
		if uerr := q.UpsertPlatformSetting(ctx, dbgen.UpsertPlatformSettingParams{
			GroupKey:  group,
			ItemKey:   key,
			ItemValue: sql.NullString{String: value, Valid: true},
		}); uerr != nil {
			if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				return errors.Join(
					fmt.Errorf("adapter: 写入设置 %s/%s 失败: %w", group, key, uerr),
					fmt.Errorf("adapter: 回滚设置写事务失败: %w", rbErr))
			}
			return fmt.Errorf("adapter: 写入设置 %s/%s 失败: %w", group, key, uerr)
		}
	}
	if cerr := tx.Commit(); cerr != nil {
		return fmt.Errorf("adapter: 提交设置写事务失败: %w", cerr)
	}
	return nil
}

// UpsertOne 写入单个键值（敏感项专用，值已是密文）。
func (r *SettingsRepo) UpsertOne(ctx context.Context, group, key, value string) error {
	if err := r.ready(); err != nil {
		return err
	}
	if group == "" || key == "" {
		return errors.New("adapter: UpsertOne 的 group/key 不能为空")
	}
	if value == "" {
		// 空密文会让「已配置」退化成「未配置」，且覆盖掉真实密钥。
		// 域层已拦一次，这里再拦一次：适配器是最后一道防线。
		return errors.New("adapter: UpsertOne 的 value 不能为空（会覆盖真实凭据）")
	}
	if err := r.q.UpsertPlatformSetting(ctx, dbgen.UpsertPlatformSettingParams{
		GroupKey:  group,
		ItemKey:   key,
		ItemValue: sql.NullString{String: value, Valid: true},
	}); err != nil {
		return fmt.Errorf("adapter: 写入设置 %s/%s 失败: %w", group, key, err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 加密
// ─────────────────────────────────────────────────────────────

// settingsEncryptedPrefix 是旧系统 `Setting::ENCRYPTED_PREFIX` 的字面值。
const settingsEncryptedPrefix = "enc:"

// SettingsSecretCipher 实现 `settings.SecretCipher`：Laravel 信封 + `enc:` 前缀。
//
// 只包装不复制加密实现：`LaravelCryptCipher` 的 MAC 口径已与
// `internal/platform/apauth` 做过双向互操作验证，复制一份出来就是给
// 「能加密、解不开」留机会。
type SettingsSecretCipher struct {
	cipher *LaravelCryptCipher
}

// NewSettingsSecretCipher 用 `APP_KEY` 构造。
//
// fail-closed：空串 / 非 base64 / 非 32 字节一律拒绝（由 NewLaravelCryptCipher 判定）。
func NewSettingsSecretCipher(appKey string) (*SettingsSecretCipher, error) {
	c, err := NewLaravelCryptCipher(appKey)
	if err != nil {
		return nil, err
	}
	return &SettingsSecretCipher{cipher: c}, nil
}

var _ settings.SecretCipher = (*SettingsSecretCipher)(nil)

// Encrypt 把明文加密成旧库兼容的密文（`enc:` + Laravel 信封）。
func (c *SettingsSecretCipher) Encrypt(plaintext string) (string, error) {
	if c == nil || c.cipher == nil {
		return "", errors.New("adapter: 设置加密器未初始化")
	}
	sealed, err := c.cipher.Encrypt(plaintext)
	if err != nil {
		return "", fmt.Errorf("adapter: 加密敏感配置失败: %w", err)
	}
	return settingsEncryptedPrefix + sealed, nil
}

// ─────────────────────────────────────────────────────────────
// 审计
// ─────────────────────────────────────────────────────────────

// SettingsAuditRepo 实现 `settings.AuditWriter`（写 platform_activity_logs）。
type SettingsAuditRepo struct {
	db *sql.DB
	q  *dbgen.Queries
}

// NewSettingsAuditRepo 构造；nil DB 直接拒绝。
func NewSettingsAuditRepo(db *sql.DB) (*SettingsAuditRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（SettingsAuditRepo）")
	}
	return &SettingsAuditRepo{db: db, q: dbgen.New(db)}, nil
}

var _ settings.AuditWriter = (*SettingsAuditRepo)(nil)

// RecordSettingsChange 写一条设置变更审计。
//
// 三条约束：
//  1. **description 只含键名，不含值**：设置里混着凭据与业务配置，
//     值一旦落进 append-only 的审计表就再也删不掉；
//  2. **再过一遍 `audit.Redact`**：分组名来自请求，纵深防御（有人拿手机号
//     当分组名也会被脱敏）；
//  3. **失败返回 error**：由域层记日志，不回滚已生效的设置。
func (a *SettingsAuditRepo) RecordSettingsChange(ctx context.Context, ev *settings.ChangeAudit) error {
	if a == nil || a.db == nil || a.q == nil {
		return errors.New("adapter: settings 审计仓储未初始化（请用 NewSettingsAuditRepo 构造）")
	}
	if ev == nil {
		return errors.New("adapter: 设置变更审计事件不能为 nil")
	}
	if ev.ActorID == 0 {
		return errors.New("adapter: 设置变更审计缺少 actor_id")
	}
	// 用常量而不是 math.MaxInt64：gosec 的 G115 只识别字面量比较，
	// 包常量会被当成「未校验」。
	if ev.ActorID > 1<<63-1 {
		// 超过 int64 上限的 ID 强转会截断成**另一个** ID（可能是别人的行），
		// 审计会把操作记到错误的人头上。这种 ID 只可能来自数据损坏。
		return fmt.Errorf("adapter: 设置变更审计的 actor_id %d 超出 int64 范围", ev.ActorID)
	}
	if ev.Group == "" || ev.Action == "" {
		return errors.New("adapter: 设置变更审计缺少 group 或 action")
	}

	var ctxJSON *json.RawMessage
	if len(ev.ChangedKeys) > 0 {
		// 只记键名。审计 context 是自由字段，加字段不需要迁移。
		raw, mErr := json.Marshal(map[string][]string{"changed_keys": ev.ChangedKeys})
		if mErr != nil {
			return fmt.Errorf("adapter: 序列化设置变更上下文失败: %w", mErr)
		}
		msg := json.RawMessage(raw)
		ctxJSON = &msg
	}

	_, err := a.q.InsertPlatformActivityLog(ctx, dbgen.InsertPlatformActivityLogParams{
		ActorType:   audit.ActorAdmin,
		ActorID:     sql.NullInt64{Int64: int64(ev.ActorID), Valid: true},
		ActorName:   "",
		Module:      settingsAuditModule,
		Action:      ev.Action,
		Description: audit.Redact(fmt.Sprintf("设置分组 %s；变更键：%s", ev.Group, strings.Join(ev.ChangedKeys, ","))),
		SubjectType: sql.NullString{String: "setting_group", Valid: true},
		// platform_activity_logs.subject_id 是 BIGINT：分组名不是数字，
		// 因此只记 subject_type 与 context（分组名在 description 里）。
		SubjectID: sql.NullInt64{},
		Context:   ctxJSON,
		CreatedAt: auditTime(ev.At),
	})
	if err != nil {
		return fmt.Errorf("adapter: 写入设置变更审计失败: %w", err)
	}
	return nil
}

// auditTime 兜底零值时刻（审计表的 created_at 是 NOT NULL）。
func auditTime(at time.Time) time.Time {
	if at.IsZero() {
		return time.Now().UTC()
	}
	return at.UTC()
}
