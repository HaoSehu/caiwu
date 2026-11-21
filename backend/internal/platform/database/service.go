package database

// 本文件是 database 域的用例层：状态 / 优化 / 备份 / 校验 / 演练 / 下载。
//
// # 依赖形状
//
//	Repository   —— 本域特有的读模型 + 三条「把结果写回 result_json」的语句
//	background.* —— 平台后台任务用例集（创建 → 认领 → 完成/失败）
//	FileVerifier —— sha256 重算（装配层注入 `backup.FileVerifier{}`）
//	DownloadSigner —— 预签名下载地址（当前无实现；nil 表示未接线）
//
// Repository 与 background.Repository 分开是刻意的：前者返回**带 payload**
// 的 TaskRecord（本域靠 op 判定任务类型），后者是平台通用形状（Get/List
// 不选 payload_json）。两者都指向同一张表，但回答的是不同的问题。
//
// # 为什么「写结果」由本包发一条 UPDATE，而不是 background.Complete
//
// background 的 `Complete` 把任务置为 completed 并写 result_json，但**不允许
// 在已完成的 task 上追加键**（`WHERE status = 'running'`）。而校验 / 演练
// 需要写回的是「已完成备份的附加事实」。因此走本域的两条 UPDATE
// （`MarkDatabaseBackupVerified*` / `MarkDatabaseBackupRestoredDrill`），
// 它们同样带 `status = 'completed'` 前置条件——不能在未完成的备份上
// 留下「已验证」的痕迹。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

// Repository 是 database 域的持久化契约，由 `cmd/adapter` 实现。
//
// 所有查询都限定 `kind = 'db_backup'`；「是不是备份」由 op 条件在 SQL 里
// 与 `TaskRecord.Op()` 在代码里双保险。
type Repository interface {
	// ListBackups 返回备份任务（op=backup），按 ID 倒序分页。
	// status 为空表示不限状态；非空必须是 pending/running/completed/failed。
	ListBackups(ctx context.Context, status string, limit, offset int32) ([]TaskRecord, error)
	// CountBackups 返回同一筛选下的总数。WHERE 必须与 ListBackups 逐字一致。
	CountBackups(ctx context.Context, status string) (int64, error)
	// GetTask 按 ID 取数据库维护任务（kind=db_backup，op 不限，含 payload）。
	// 不存在返回 ErrBackupNotFound。
	GetTask(ctx context.Context, id uint64) (*TaskRecord, error)
	// FindActiveTask 返回当前未完成（pending/running）的数据库维护任务。
	// 没有时返回 (nil, nil)——「没有」不是错误。
	FindActiveTask(ctx context.Context) (*TaskRecord, error)
	// FindByDedupe 按去重键取最近一条任务（不限状态）。没有时返回 (nil, nil)。
	FindByDedupe(ctx context.Context, dedupeKey string) (*TaskRecord, error)
	// ListRecentCompleted 按 ID 倒序返回最近完成的备份（含 result_json），
	// 供「最近一次完成 / 校验 / 演练」聚合。
	ListRecentCompleted(ctx context.Context, limit int32) ([]TaskRecord, error)
	// MarkVerified 记录校验通过（同时更新 verified_at 与 last_verify_*）。
	// 返回 false 表示任务不在 completed（例如并发清理）。
	MarkVerified(ctx context.Context, id uint64, verifiedAt time.Time) (bool, error)
	// MarkVerifyFailed 记录校验未通过（不写 verified_at）。
	MarkVerifyFailed(ctx context.Context, id uint64, verifyAt time.Time, reason string) (bool, error)
	// MarkRestoreDrill 把演练结果写回被演练的备份。
	MarkRestoreDrill(ctx context.Context, id uint64, drillAt time.Time, ok bool) (bool, error)
	// Introspect 读取库自身的容量与版本信息（information_schema + schema_migrations）。
	Introspect(ctx context.Context) (*SchemaInfo, error)
	// RetentionDays 读取备份保留天数配置；未配置返回 (nil, nil)。
	RetentionDays(ctx context.Context) (*int64, error)
}

// SchemaInfo 是 `Introspect` 的结果。
type SchemaInfo struct {
	// Version 当前迁移版本（golang-migrate 的 schema_migrations.version）
	Version string
	// Dirty 迁移是否停在「执行到一半」的状态
	Dirty bool
	// Engine 数据库服务版本串（如 "8.0.36"）
	Engine string
	// SizeBytes 全部表的数据 + 索引字节数之和
	SizeBytes uint64
	// Tables 逐表容量（表名升序）
	Tables []TableMetric
}

// FileVerifier 是备份文件的摘要重算能力（装配层注入 `backup.FileVerifier{}`）。
//
// 形状与 `platform/backup.Verifier` 完全一致，但不 import 它：
// backup 包同时带着 Restorer（需要 AdminDSN / mysql 客户端），本域的校验
// 端点只需要「读文件算 sha256」这一件事，依赖面越小越难被替换成假实现。
type FileVerifier interface {
	Sum(ctx context.Context, path string) (string, error)
}

// DownloadSigner 是「把备份文件换成一个短时效下载地址」的能力。
//
// 当前**没有实现**（对象存储未接入），装配层传 nil；此时下载端点返回 500
// 并写明「通道未接线」，而不是编造一个地址——编造地址等于把「备份能不能取回」
// 变成一句谎话，且这类地址一旦被写进日志还会成为可利用的入口。
type DownloadSigner interface {
	Sign(ctx context.Context, path, filename string) (url string, expiresAt time.Time, err error)
}

// Service 是 database 域的用例集。
type Service struct {
	repo     Repository
	tasks    *background.Service
	verifier FileVerifier
	signer   DownloadSigner
	clock    func() time.Time
}

// ServiceDeps 是 Service 的依赖集合。
//
// 与 http.go 的 Deps 分开命名：HTTP 层的 Deps 只需要「服务 + claims 读取器」，
// 而用例层的 Deps 需要仓储、任务用例集与两个能力接口。合成一个结构体会让
// 「只想测用例层」的调用方被迫传 ClaimsFrom。
type ServiceDeps struct {
	Repository Repository
	// Tasks 是平台后台任务用例集（创建 / 认领 / 失败）。
	Tasks *background.Service
	// Verifier 是 sha256 重算能力。
	Verifier FileVerifier
	// Signer 可为 nil（未接线）：只有下载端点会因此拒绝服务。
	Signer DownloadSigner
	// Clock 可为 nil（回落 time.Now）。
	Clock func() time.Time
}

// NewService 构造用例集。
//
// **fail-closed**：Repository / Tasks / Verifier 任一为 nil 即拒绝构造。
// 三者缺任何一个都会让某个端点静默给出错误结论——
// 没有 Repository 就查不到备份；没有 Tasks 就无法受理异步任务；
// 没有 Verifier 就只能「默认校验通过」，而契约明确禁止默认通过。
func NewService(deps ServiceDeps) (*Service, error) {
	switch {
	case deps.Repository == nil:
		return nil, errs.New(errs.CodePLTInternal, "database: Repository 不能为 nil")
	case deps.Tasks == nil:
		return nil, errs.New(errs.CodePLTInternal, "database: Tasks（后台任务用例集）不能为 nil")
	case deps.Verifier == nil:
		return nil, errs.New(errs.CodePLTInternal,
			"database: Verifier 不能为 nil（缺它只能默认校验通过，而契约禁止默认通过）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{
		repo:     deps.Repository,
		tasks:    deps.Tasks,
		verifier: deps.Verifier,
		signer:   deps.Signer,
		clock:    clock,
	}, nil
}

// Clock 返回服务使用的时钟（测试用）。
func (s *Service) Clock() time.Time { return s.clock() }

// ─────────────────────────────────────────────────────────────
// 状态
// ─────────────────────────────────────────────────────────────

// Status 汇总数据库状态。
//
// 三段数据各有来源，任何一段失败都整个请求失败（不返回半截状态）：
// 「表容量查到了但备份摘要没查到」这种半成品会让运维以为「没有备份」。
func (s *Service) Status(ctx context.Context) (*ServerStatus, error) {
	info, err := s.repo.Introspect(ctx)
	if err != nil {
		return nil, fmt.Errorf("database: 读取数据库状态失败: %w", err)
	}
	if info == nil {
		return nil, errors.New("database: Introspect 返回 nil（仓储违约）")
	}
	tables := make([]TableMetric, len(info.Tables))
	copy(tables, info.Tables)
	sortTables(tables)

	summary, err := s.backupSummary(ctx)
	if err != nil {
		return nil, err
	}
	retention, err := s.repo.RetentionDays(ctx)
	if err != nil {
		return nil, fmt.Errorf("database: 读取备份保留策略失败: %w", err)
	}
	summary.RetentionDays = retention

	version := strings.TrimSpace(info.Version)
	if version == "" {
		// 迁移表不存在（全新库）或尚未执行迁移。空串会让前端显示空白，
		// 而「未知」是有意义的状态——用固定文案而不是编一个版本号。
		version = "unknown"
	} else if info.Dirty {
		// dirty 是「迁移执行到一半」的严重状态，必须在状态端点上可见：
		// 此时 schema 既不是旧版本也不是新版本，任何基于 schema 的假设都不可靠。
		version += " (dirty)"
	}
	engine := strings.TrimSpace(info.Engine)
	if engine != "" {
		engine = "MySQL " + engine
	}

	return &ServerStatus{
		SchemaVersion: version,
		Engine:        engine,
		SizeBytes:     info.SizeBytes,
		Tables:        tables,
		Backups:       summary,
	}, nil
}

// backupSummary 从最近完成的备份里聚合三个「最近一次」。
//
// 为什么在 Go 侧聚合：见 `db/queries/platform/database.sql` 的
// `ListRecentCompletedDatabaseBackups`。顺带一个好处是——「最近一次校验」
// 必须在 Go 侧用同一套 RFC 3339 解析，SQL 里的字符串排序（MAX）对
// `2026-1-1T...` 这类不规范值会给出错误答案。
func (s *Service) backupSummary(ctx context.Context) (BackupSummary, error) {
	rows, err := s.repo.ListRecentCompleted(ctx, statusSummaryLimit)
	if err != nil {
		return BackupSummary{}, fmt.Errorf("database: 读取最近备份失败: %w", err)
	}
	var out BackupSummary
	for i := range rows {
		row := &rows[i]
		if row.FinishedAt != nil {
			if at := row.FinishedAt.UTC(); out.LastCompletedAt == nil || at.After(*out.LastCompletedAt) {
				v := at
				out.LastCompletedAt = &v
			}
		}
		br := parsedBackupResult(row.Result)
		if at, ok := parseRFC3339(br.VerifiedAt); ok {
			if out.LastVerifiedAt == nil || at.After(*out.LastVerifiedAt) {
				v := at
				out.LastVerifiedAt = &v
			}
		}
		if at, ok := parseRFC3339(br.LastRestoreDrillAt); ok {
			if out.LastRestoreDrillAt == nil || at.After(*out.LastRestoreDrillAt) {
				v := at
				out.LastRestoreDrillAt = &v
			}
		}
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 备份列表 / 创建
// ─────────────────────────────────────────────────────────────

// ListBackups 返回一页备份。
func (s *Service) ListBackups(ctx context.Context, status string, limit, offset int32) ([]BackupRecord, int64, error) {
	filter, err := normalizeStatusFilter(status)
	if err != nil {
		return nil, 0, err
	}
	if limit < 1 || limit > 100 {
		return nil, 0, invalidf("page_size 必须在 1..100 之间（收到 %d）", limit).
			WithFields(fieldError("page_size", "必须在 1..100 之间"))
	}
	if offset < 0 {
		return nil, 0, invalidf("page 过大导致偏移溢出（offset=%d）", offset).
			WithFields(fieldError("page", "超出允许范围"))
	}
	rows, err := s.repo.ListBackups(ctx, filter, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("database: 查询备份列表失败: %w", err)
	}
	total, err := s.repo.CountBackups(ctx, filter)
	if err != nil {
		return nil, 0, fmt.Errorf("database: 统计备份失败: %w", err)
	}
	out := make([]BackupRecord, 0, len(rows))
	for i := range rows {
		rec := NewBackupRecord(&rows[i])
		if rec == nil {
			continue
		}
		out = append(out, *rec)
	}
	return out, total, nil
}

// CreateBackupInput 是创建备份的入参。
type CreateBackupInput struct {
	// Compression 压缩方式（gzip/zstd/none，缺省 gzip）
	Compression string
	// Actor 发起方（装配层从 claims 构造，必为 admin 且 ID 非 0）
	Actor background.Actor
}

// CreateBackup 受理一次全量备份（202）。
//
// 三步：单飞检查 → 建任务 → 桩执行器收尾。第三步的语义见 `failNotWired`。
func (s *Service) CreateBackup(ctx context.Context, in CreateBackupInput) (*TaskRecord, error) {
	compression, err := normalizeCompression(in.Compression)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"op":          string(OpBackup),
		"compression": compression,
	}
	return s.submit(ctx, submitInput{
		op:      OpBackup,
		payload: payload,
		// 去重键按 op 区分：若为空，生成列会折叠成 `:db_backup`，让
		// 「优化」与「备份」互相去重——那是同 kind 唯一键的既有行为，
		// 对本域是错误的语义（一次优化会把备份请求吞掉）。
		dedupeKey: "database:backup",
		actor:     in.Actor,
	})
}

// ─────────────────────────────────────────────────────────────
// 优化
// ─────────────────────────────────────────────────────────────

// CreateOptimizationInput 是创建优化任务的入参。
type CreateOptimizationInput struct {
	// Tables 要优化的表（至少 1 张，最多 500 张，去重后执行）
	Tables []string
	// Actor 发起方
	Actor background.Actor
}

// CreateOptimization 受理一次表优化（202）。
//
// 为什么不在这里直接执行 `OPTIMIZE TABLE`：
//   - OPTIMIZE 会重建表，大表上是分钟级操作，同步执行必然撞上 HTTP
//     WriteTimeout（默认 30s），客户端拿到的是网关 504 而不是「已受理」；
//   - 契约的成功码是 **202**，语义就是「已受理、异步执行」。
//
// 桩执行器随后把任务标为失败（原因见 ExecutorNotWiredCause）。
func (s *Service) CreateOptimization(ctx context.Context, in CreateOptimizationInput) (*TaskRecord, error) {
	tables, err := normalizeTables(in.Tables)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{
		"op":             string(OpOptimize),
		"tables":         tables,
		"selection_mode": "manual",
	}
	return s.submit(ctx, submitInput{
		op:        OpOptimize,
		payload:   payload,
		dedupeKey: "database:optimize",
		actor:     in.Actor,
	})
}

// ─────────────────────────────────────────────────────────────
// 恢复演练
// ─────────────────────────────────────────────────────────────

// RestoreDrillInput 是创建恢复演练任务的入参。
type RestoreDrillInput struct {
	// BackupID 被演练的备份（路径参数 {id}）
	BackupID uint64
	// Tables 要比对的表；空表示按 manifest 全部比对
	Tables []string
	// KeepTempDB 仅调试用；生产必须为 false
	KeepTempDB bool
	// IdempotencyKey 必填（契约要求），同键重放返回首次创建的任务
	IdempotencyKey string
	// Actor 发起方
	Actor background.Actor
}

// CreateRestoreDrill 受理一次恢复演练（202）。
//
// 前置条件（任一不满足即 409，与契约一致）：
//   - 备份存在且**已完成**；
//   - 备份通过完整性校验（`verified_at` 非空）——没有校验过的备份「能不能
//     恢复」毫无证据，演练它没有意义（docs：备份文件存在 ≠ 可恢复）。
//
// 同键重放：返回首次创建的任务，不产生第二条。这与
// `idempotency` 包的语义一致（同键同 payload → 返回首次结果）。
func (s *Service) CreateRestoreDrill(ctx context.Context, in *RestoreDrillInput) (*TaskRecord, error) {
	if in == nil {
		return nil, errors.New("database: CreateRestoreDrill 的入参不能为 nil")
	}
	if in.BackupID == 0 {
		return nil, ErrBackupNotFound
	}
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return nil, errs.New(errs.CodePLTIdempotencyKeyInvalid, "恢复演练必须提供 Idempotency-Key").
			WithFields(fieldError("Idempotency-Key", "缺失"))
	}
	dedupeKey := "database:drill:" + key

	// 重放：同键的已有任务直接返回（无论成败）。
	if existing, err := s.repo.FindByDedupe(ctx, dedupeKey); err != nil {
		return nil, fmt.Errorf("database: 查询演练去重记录失败: %w", err)
	} else if existing != nil {
		if existing.Op() != OpRestoreDrill {
			// 同键被别的 op 占用：键冲突，不是重放。409 而不是覆盖。
			return nil, fmt.Errorf("%w: Idempotency-Key 已被另一类任务使用", ErrConflict)
		}
		return existing, nil
	}

	backup, err := s.repo.GetTask(ctx, in.BackupID)
	if err != nil {
		if errors.Is(err, ErrBackupNotFound) {
			return nil, ErrBackupNotFound
		}
		return nil, fmt.Errorf("database: 查询备份 %d 失败: %w", in.BackupID, err)
	}
	if backup.Op() != OpBackup {
		// 同 ID 但是优化任务：对外与「不存在」同形。
		return nil, ErrBackupNotFound
	}
	rec := NewBackupRecord(backup)
	if rec.Status != background.StatusCompleted {
		return nil, fmt.Errorf("%w: 备份 %d 当前状态为 %s，不能演练",
			ErrConflict, in.BackupID, string(rec.Status))
	}
	if rec.VerifiedAt == nil {
		return nil, fmt.Errorf("%w: 备份 %d 尚未通过完整性校验（先调用 verify）",
			ErrConflict, in.BackupID)
	}
	if in.KeepTempDB {
		// 生产必须为 false（契约原文）。放行它等于允许一个把临时库留在库里的开关，
		// 而临时库名带时间戳、无人清理——残留会持续占用磁盘并可能撞名。
		return nil, invalidf("keep_temp_db 只能用于调试环境，生产必须为 false").
			WithFields(fieldError("keep_temp_db", "生产环境不允许为 true"))
	}
	tables := in.Tables
	if len(tables) > 0 {
		normalized, terr := normalizeTables(tables)
		if terr != nil {
			return nil, terr
		}
		tables = normalized
	}
	payload := map[string]any{
		"op":           string(OpRestoreDrill),
		"backup_id":    fmt.Sprintf("%d", in.BackupID),
		"tables":       tables,
		"keep_temp_db": false,
	}
	return s.submit(ctx, submitInput{
		op:        OpRestoreDrill,
		payload:   payload,
		dedupeKey: dedupeKey,
		actor:     in.Actor,
	})
}

// ─────────────────────────────────────────────────────────────
// 校验
// ─────────────────────────────────────────────────────────────

// VerifyBackup 重新计算备份文件的 sha256 并与记录比对。
//
//	不存在 / 不是备份   → ErrBackupNotFound（404）
//	未完成              → ErrConflict（409）
//	完成但记录缺摘要    → 200 + ok=false（「没法下结论」与「不匹配」分开呈现）
//	文件读不到          → 200 + ok=false + 具体原因（不伪造 checksum）
//
// 为什么「缺摘要」是 200 而不是 409：请求本身合法、备份也确实处于 completed，
// 缺的是执行器写下的证据。返回 409 会让客户端以为「改完状态再试」，
// 而事实是「这份备份不可用」——这正是运维要看到的信息。
func (s *Service) VerifyBackup(ctx context.Context, id uint64) (*VerifyResult, error) {
	if id == 0 {
		return nil, ErrBackupNotFound
	}
	rec, err := s.loadBackup(ctx, id)
	if err != nil {
		return nil, err
	}
	now := s.clock().UTC()
	res := &VerifyResult{CheckedAt: now}

	if rec.Status != background.StatusCompleted {
		return nil, fmt.Errorf("%w: 备份 %d 当前状态为 %s，不能校验",
			ErrConflict, id, string(rec.Status))
	}
	br := parsedBackupResult(rec.Result)
	if strings.TrimSpace(br.SHA256) == "" {
		res.Errors = append(res.Errors, "备份记录未包含 sha256，无法校验（不得默认通过）")
	} else {
		expected := strings.ToLower(strings.TrimSpace(br.SHA256))
		res.ExpectedChecksum = &expected
		path := strings.TrimSpace(br.Path)
		if path == "" {
			res.Errors = append(res.Errors, "备份记录未包含文件路径，无法读取备份文件")
		} else {
			got, sumErr := s.verifier.Sum(ctx, path)
			if sumErr != nil {
				// 读不到文件 = 没法下结论。把原因写进 errors 与日志，
				// 但不把本地绝对路径回给客户端（路径属内部信息）。
				slog.ErrorContext(ctx, "database backup verify: 读取备份文件失败",
					slog.Uint64("backup_id", id),
					slog.String("error", sumErr.Error()))
				res.Errors = append(res.Errors, "备份文件不可读（详见服务端日志）")
			} else {
				gotLower := strings.ToLower(strings.TrimSpace(got))
				res.Checksum = &gotLower
				if gotLower != expected {
					res.Errors = append(res.Errors, "sha256 不匹配：记录值与重算值不同，备份不可用")
				}
			}
		}
	}
	res.OK = len(res.Errors) == 0

	if res.OK {
		if ok, merr := s.repo.MarkVerified(ctx, id, now); merr != nil {
			return nil, fmt.Errorf("database: 记录校验结果失败: %w", merr)
		} else if !ok {
			// 回写落空：任务在读取与回写之间被改（例如被清理）。
			// 本次校验结论仍然有效，但「已验证」没留住——如实返回冲突，
			// 而不是返回一个库里查不到的 verified_at。
			return nil, fmt.Errorf("%w: 备份 %d 在记录校验结果前已变更", ErrConflict, id)
		}
		return res, nil
	}

	reason := strings.Join(res.Errors, "；")
	if _, merr := s.repo.MarkVerifyFailed(ctx, id, now, truncateRunes(reason, backupVerifyReasonRunes)); merr != nil {
		// 回写失败不改变本次校验结论（它已经算出来了），只影响「下次看历史」。
		// 记日志并**仍然返回结论**：把一次已经完成的校验整条丢掉，用户只能重试，
		// 而重试很可能因同样的写故障再失败一次。
		slog.ErrorContext(ctx, "database backup verify: 记录失败结论失败",
			slog.Uint64("backup_id", id),
			slog.String("error", merr.Error()))
	}
	return res, nil
}

// loadBackup 读取并确认「这是一次备份任务」。
func (s *Service) loadBackup(ctx context.Context, id uint64) (*TaskRecord, error) {
	rec, err := s.repo.GetTask(ctx, id)
	if err != nil {
		if errors.Is(err, ErrBackupNotFound) {
			return nil, ErrBackupNotFound
		}
		return nil, fmt.Errorf("database: 查询备份 %d 失败: %w", id, err)
	}
	if rec == nil || rec.Op() != OpBackup {
		return nil, ErrBackupNotFound
	}
	return rec, nil
}

// ─────────────────────────────────────────────────────────────
// 下载
// ─────────────────────────────────────────────────────────────

// DownloadBackup 返回一次性签名下载地址。
//
// 三种拒绝：
//
//	不存在 / 不是备份 / 尚未产出文件 → 404（与旧系统「文件尚未生成」同口径，
//	                                    也用掉契约里唯一的错误码）
//	下载通道未接线                   → ErrDownloadUnavailable（500，装配缺口）
//
// 不伪造 URL：地址必须是**可用的**短时效签名链接，编一个 `file://` 或指向
// 本机路径的串只会在运维点下去之后变成第二个故障。
func (s *Service) DownloadBackup(ctx context.Context, id uint64) (*DownloadTicket, error) {
	if id == 0 {
		return nil, ErrBackupNotFound
	}
	rec, err := s.loadBackup(ctx, id)
	if err != nil {
		return nil, err
	}
	if rec.Status != background.StatusCompleted {
		return nil, ErrBackupNotFound
	}
	br := parsedBackupResult(rec.Result)
	path := strings.TrimSpace(br.Path)
	filename := strings.TrimSpace(br.Filename)
	if path == "" || filename == "" {
		return nil, ErrBackupNotFound
	}
	if s.signer == nil {
		return nil, fmt.Errorf("%w（备份 %d 已生成，但对象存储签名能力未装配）",
			ErrDownloadUnavailable, id)
	}
	url, expiresAt, err := s.signer.Sign(ctx, path, filename)
	if err != nil {
		return nil, fmt.Errorf("database: 生成下载地址失败: %w", err)
	}
	if strings.TrimSpace(url) == "" {
		return nil, fmt.Errorf("%w（签名能力返回空地址）", ErrDownloadUnavailable)
	}
	return &DownloadTicket{URL: url, ExpiresAt: expiresAt.UTC()}, nil
}

// ─────────────────────────────────────────────────────────────
// 提交（单飞 + 桩执行器）
// ─────────────────────────────────────────────────────────────

// submitInput 是三类任务共用的提交入参。
type submitInput struct {
	op        Op
	payload   map[string]any
	dedupeKey string
	actor     background.Actor
}

// submit 执行「单飞检查 → 建任务 → 桩执行器收尾」并返回落库后的任务。
func (s *Service) submit(ctx context.Context, in submitInput) (*TaskRecord, error) {
	if !in.op.Valid() {
		// 只可能来自本包内部的编码错误，不是用户输入。
		return nil, fmt.Errorf("database: 未登记的任务 op %q", string(in.op))
	}
	// 单飞：同一时刻只允许一个未完成的数据库维护任务。
	//
	// 注意这是**先查后写**，与并发创建之间存在窗口：两个不同 op 同时提交
	// 可能都通过检查。接受这个窗口的原因：`uk_dedupe_active` 已保证「同 op
	// 并发」只落一条（同 dedupe_key）；跨 op 并发需要一个管理端在同一毫秒内
	// 连点两个不同按钮，而这两个操作本身都是长任务、失败可重试。
	// 若要彻底消除，需要在表上加一把「db 维护」维度的互斥（迁移，属协调者）。
	active, err := s.repo.FindActiveTask(ctx)
	if err != nil {
		return nil, fmt.Errorf("database: 检查未完成的数据库维护任务失败: %w", err)
	}
	if active != nil {
		return nil, fmt.Errorf("%w: 已有未完成的数据库维护任务 %d（op=%s），请等待其结束",
			ErrConflict, active.ID, string(active.Op()))
	}

	task, err := s.tasks.Create(ctx, background.KindDBBackup, in.payload, in.dedupeKey, in.actor)
	if err != nil {
		// 去重键冲突在 Create 内部已被消化（复用既有任务）；这里只剩真实故障。
		return nil, fmt.Errorf("database: 创建 %s 任务失败: %w", in.op, err)
	}
	if task == nil || task.ID == 0 {
		return nil, errors.New("database: 后台任务用例集返回了空任务（违约）")
	}

	// 桩执行器：认领并标记失败，见 failNotWired。
	if _, ferr := s.failNotWired(ctx, task.ID); ferr != nil {
		return nil, ferr
	}

	rec, err := s.repo.GetTask(ctx, task.ID)
	if err != nil {
		return nil, fmt.Errorf("database: 回读新任务 %d 失败: %w", task.ID, err)
	}
	if rec == nil {
		return nil, fmt.Errorf("database: 回读新任务 %d 得到空记录（违约）", task.ID)
	}
	return rec, nil
}

// failNotWired 让桩执行器「认领后立即失败」。
//
// 为什么不是「什么都不做、让它 pending」：见包注释的第 1 条理由——
// pending 会被单飞检查当成「正在执行」，一次点击就把功能永久锁死。
//
// 为什么不是「直接写 failed 而不 Claim」：状态机要求 running 才能 Fail
// （`WHERE status = 'running'`）。绕过 Claim 只能手写 UPDATE，那会绕开
// 平台任务的唯一状态机入口。
//
// 返回 claimed=false 表示任务已被别的执行者抢走（真实 worker 已接入），
// 此时**不改写**它的状态——桩会自然让位给真实执行器。
func (s *Service) failNotWired(ctx context.Context, id uint64) (bool, error) {
	if err := s.tasks.Claim(ctx, id); err != nil {
		switch {
		case errors.Is(err, background.ErrNotPending):
			// 已被真实 worker 认领（或已终态）。保持原样。
			return false, nil
		case errors.Is(err, background.ErrTaskNotFound):
			return false, fmt.Errorf("%w: 任务 %d 在受理后消失", ErrBackupNotFound, id)
		default:
			return false, fmt.Errorf("database: 认领任务 %d 失败: %w", id, err)
		}
	}
	if err := s.tasks.Fail(ctx, id, errors.New(ExecutorNotWiredCause)); err != nil {
		return true, fmt.Errorf("database: 把任务 %d 标记为「执行器未接入」失败: %w", id, err)
	}
	return true, nil
}

// ─────────────────────────────────────────────────────────────
// 错误构造
// ─────────────────────────────────────────────────────────────

// invalidf 构造 422 业务错误。
func invalidf(format string, args ...any) *errs.Error {
	return errs.Newf(errs.CodePLTValidationFailed, format, args...)
}

// fieldError 构造字段级错误。
func fieldError(field, msg string) errs.FieldError {
	return errs.FieldError{Field: field, Message: msg}
}
