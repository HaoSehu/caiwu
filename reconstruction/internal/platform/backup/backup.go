// Package backup 提供备份的校验与恢复演练。
//
// 设计依据：
//   - docs/CAPABILITY-MATRIX.md 的 C-OPS-004b（★★）：「全量备份的 sha256 校验与恢复演练」
//   - 《重构任务文档》第五节：「备份必须包含：导出 → sha256 校验 → 写入审计记录」
//   - 门禁第 9 条：「restore 到临时库并比对成功，不只看文件生成」
//
// **本包的核心不是「做备份」**（那是 mysqldump 的事），而是回答三个问题：
//  1. 这份备份文件是否完整（sha256）
//  2. 它是否**真的能恢复**（restore 到临时库并比对行数/校验和）
//  3. 这次演练的结果有没有留痕（审计）
//
// 旧系统的教训（`DatabaseBackupTaskService.php:121`）：只记 `markCompleted(taskId, filename, sizeBytes)`，
// 从未验证过能否恢复。**「文件存在」不等于「备份可用」**。
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

// Artifact 是一次备份产物。
type Artifact struct {
	// Path 是备份文件路径（或对象存储 key）
	Path string
	// SizeBytes 是文件字节数
	SizeBytes int64
	// SHA256 是十六进制摘要
	SHA256 string
	// CreatedAt 是备份生成时刻
	CreatedAt time.Time
}

// Verifier 计算文件的 sha256。
//
// 抽成接口是为了让测试不必依赖真实文件系统；
// 生产实现用 os.Open + io.Copy。
type Verifier interface {
	// Sum 返回文件内容的 sha256（hex）。
	Sum(ctx context.Context, path string) (string, error)
}

// Restorer 负责把备份恢复到临时库并返回比对结果。
//
// 实现方必须：
//   - 恢复到**临时库**（绝不能碰生产库）
//   - 恢复完成后做行数与校验和比对
//   - 清理临时库
type Restorer interface {
	// RestoreToTemp 恢复到临时库并比对。返回的报告必须包含逐表行数比对结果。
	RestoreToTemp(ctx context.Context, a Artifact) (Report, error)
}

// TableCheck 是单表的比对结果。
type TableCheck struct {
	Table    string
	Expected int64
	Actual   int64
	// ChecksumOK 为 true 表示该表的金额/内容校验和一致
	ChecksumOK bool
}

// Match 报告该表是否完全一致。
func (c *TableCheck) Match() bool {
	return c.Expected == c.Actual && c.ChecksumOK
}

// Report 是一次恢复演练的结果。
type Report struct {
	Artifact Artifact
	Tables   []TableCheck
	// RestoredAt 是演练完成时刻
	RestoredAt time.Time
	// TempDBName 是本次使用的临时库名（便于事后清理核对）
	TempDBName string
}

// OK 报告整次演练是否全部通过。任一张表不一致即视为备份不可用。
func (r *Report) OK() bool {
	if len(r.Tables) == 0 {
		// 没有任何表被比对，等于没做演练——按失败处理
		return false
	}
	for _, t := range r.Tables {
		if !t.Match() {
			return false
		}
	}
	return true
}

// Mismatches 返回不一致的表，供告警与审计使用。
func (r *Report) Mismatches() []TableCheck {
	var out []TableCheck
	for _, t := range r.Tables {
		if !t.Match() {
			out = append(out, t)
		}
	}
	return out
}

// Auditor 记录演练结果。
//
// 与 platform/audit 的接口形状一致（只 Append），但不 import 它：
// backup 属平台层，audit 也属平台层，二者不应互相依赖；
// 由 cmd/ 装配时用一个适配器把两者接起来。
type Auditor interface {
	RecordDrill(ctx context.Context, r *Report) error
}

// Manager 编排「校验 → 恢复演练 → 留痕」。
type Manager struct {
	verifier Verifier
	restorer Restorer
	auditor  Auditor
	clock    func() time.Time
}

// New 构造 Manager。
//
// 三个依赖都**不得为 nil**：
//   - 没有 verifier → 无法校验完整性
//   - 没有 restorer → 无法验证可恢复性（这正是旧系统的缺口）
//   - 没有 auditor → 演练结果无法留痕（门禁第 9 条要求可追溯）
func New(v Verifier, r Restorer, a Auditor, clock func() time.Time) (*Manager, error) {
	if v == nil {
		return nil, errors.New("backup: Verifier 不能为 nil")
	}
	if r == nil {
		return nil, errors.New("backup: Restorer 不能为 nil（否则无法验证可恢复性，退化成旧系统的缺陷）")
	}
	if a == nil {
		return nil, errors.New("backup: Auditor 不能为 nil（演练必须留痕）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &Manager{verifier: v, restorer: r, auditor: a, clock: clock}, nil
}

// Verify 校验备份文件完整性。
//
// 比对规则：重新计算的 sha256 必须与 Artifact 记录的一致。
// 记录值为空视为**未校验过**，直接失败（不能默认通过）。
func (m *Manager) Verify(ctx context.Context, a Artifact) error {
	if a.SHA256 == "" {
		return errors.New("backup: Artifact 未记录 sha256，无法校验（不得默认通过）")
	}
	got, err := m.verifier.Sum(ctx, a.Path)
	if err != nil {
		return fmt.Errorf("backup: 计算 sha256 失败: %w", err)
	}
	if got != a.SHA256 {
		return fmt.Errorf("backup: sha256 不匹配（记录 %s，实际 %s）", a.SHA256, got)
	}
	return nil
}

// Drill 执行一次完整演练：校验 → 恢复比对 → 留痕。
//
// **任何一步失败都必须留痕**：演练失败本身就是最有价值的信息
// （说明「当前备份不可用，必须立即改用其它恢复手段」）。
func (m *Manager) Drill(ctx context.Context, a Artifact) (Report, error) {
	// 1. 校验完整性
	if err := m.Verify(ctx, a); err != nil {
		rep := Report{Artifact: a, RestoredAt: m.clock()}
		// 留痕失败不掩盖主错误
		if aerr := m.auditor.RecordDrill(ctx, &rep); aerr != nil {
			return rep, errors.Join(err, fmt.Errorf("backup: 记录演练失败: %w", aerr))
		}
		return rep, err
	}

	// 2. 恢复到临时库并比对
	rep, err := m.restorer.RestoreToTemp(ctx, a)
	if err != nil {
		rep = Report{Artifact: a, RestoredAt: m.clock()}
		if aerr := m.auditor.RecordDrill(ctx, &rep); aerr != nil {
			return rep, errors.Join(err, fmt.Errorf("backup: 记录演练失败: %w", aerr))
		}
		return rep, fmt.Errorf("backup: 恢复演练失败: %w", err)
	}
	if rep.RestoredAt.IsZero() {
		rep.RestoredAt = m.clock()
	}

	// 3. 留痕（无论成功失败）
	if aerr := m.auditor.RecordDrill(ctx, &rep); aerr != nil {
		return rep, fmt.Errorf("backup: 记录演练结果失败: %w", aerr)
	}

	// 4. 不一致即视为备份不可用
	if !rep.OK() {
		return rep, fmt.Errorf("backup: 演练未通过，%d 张表不一致（备份不可用）", len(rep.Mismatches()))
	}
	return rep, nil
}

// SumReader 是 Verifier 的通用实现：从 io.Reader 计算 sha256。
//
// 生产实现可以 os.Open 后传入；测试可用 bytes.Reader。
func SumReader(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
