package archive

// 归档批次的用例层：列表 / 抽样 / 恢复只读校验。
//
// # 三个用例的共同前提
//
// 三者都以「一个批次」为操作对象，因此都先经 `Repository.Get` 解析标识。
// 解析失败一律 `ErrBatchNotFound`（404）：管理端没有租户维度，
// 「存在但不可读」在本域不存在，不制造第二个错误分支。
//
// # fail-closed 的三条具体落点
//
//  1. **批次未记录校验和**（`sha256` 为空）：恢复校验判失败，不当作通过。
//     旧库同类实现里 `checksum_sha256` 可空，若「空 = 无需校验」，
//     那么一次写坏的导出（哈希没写进去）会被当成健康归档。
//  2. **归档物读不到**：`ErrArtifactUnavailable`（handler 映射为 500，
//     理由见 http.go 文件头「错误映射」），而不是 `ok=false`。
//     「读不到」是没法下结论，「不匹配」是有结论。
//  3. **行数只多不少也算失败**：归档物里多出记录意味着归档物被追加过或被
//     换成了别的批次文件——按 `!=` 判定，不用 `>=` 放宽。
//
// # 为什么不在这里做「批量校验」
//
// 旧库在列表页顺带做了最多 20 项的完整校验（`MAX_LIST_RESTORE_CHECK_ITEMS`）。
// 这里刻意不做：列表一页 100 行，全量哈希会让一个翻页请求读 100 个文件，
// 在冷存储上是分钟级操作。校验是显式动作（单批次端点），不是列表副作用。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ArtifactInfo 是一次归档物扫描的客观读数。
type ArtifactInfo struct {
	// SizeBytes 是文件字节数。
	SizeBytes int64
	// SHA256 是文件内容的 sha256（hex，小写）。
	SHA256 string
	// Rows 是文件里的记录行数（空行不计）。
	Rows int64
}

// ArtifactReader 是冷存储归档物的读取契约，由 cmd/adapter 实现。
//
// 两个方法都必须**流式**处理：归档文件可达数百 MB，一次性读入内存
// 会让一次管理端请求耗尽进程内存。
type ArtifactReader interface {
	// Inspect 一次遍历归档物，返回字节数、sha256 与行数。
	//
	// 为什么把三件事合成一个方法而不是拆成 Size/Sum/Count：
	// 拆开就是三次全文件读，冷存储上代价翻三倍；而三者本来就来自同一次扫描。
	Inspect(ctx context.Context, path string) (ArtifactInfo, error)
	// ReadSample 读取前 limit 行（limit 已由调用方校验过范围）。
	ReadSample(ctx context.Context, path string, limit int) (Sample, error)
}

// Service 是归档批次的只读用例集。
type Service struct {
	repo   Repository
	reader ArtifactReader
	clock  func() time.Time
}

// NewService 构造用例集。
//
// repo 与 reader 都不得为 nil：前者缺了列表就是空页（静默返回「没有归档」），
// 后者缺了抽样与校验就只能 panic 或返回伪造的「全部通过」。两种降级都
// 比启动失败更危险，因此这里 fail-closed。
func NewService(repo Repository, reader ArtifactReader, clock func() time.Time) (*Service, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal, "archive: Repository 不能为 nil")
	}
	if reader == nil {
		return nil, errs.New(errs.CodePLTInternal, "archive: ArtifactReader 不能为 nil")
	}
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: repo, reader: reader, clock: clock}, nil
}

// List 返回一页归档批次。
//
// limit/offset 由 handler 从 httpx.PageRequest 取得（范围已校验）；
// 这里仍做一次防御：limit <= 0 时用默认页大小，而不是把 0 传给 SQL
// ——`LIMIT 0` 会返回空页，前端会以为「没有归档」。
func (s *Service) List(ctx context.Context, q BatchQuery, limit, offset int) (BatchPage, error) {
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	items, err := s.repo.List(ctx, q, limit, offset)
	if err != nil {
		return BatchPage{}, fmt.Errorf("archive: 查询归档批次失败: %w", err)
	}
	total, err := s.repo.Count(ctx, q)
	if err != nil {
		return BatchPage{}, fmt.Errorf("archive: 统计归档批次失败: %w", err)
	}
	return BatchPage{Items: items, Total: total}, nil
}

// Sample 读取一个归档批次的前 limit 行。
//
// 批次不存在 → ErrBatchNotFound；归档物不可读 → ErrArtifactUnavailable。
func (s *Service) Sample(ctx context.Context, batchID string, limit int) (Sample, error) {
	if limit < SampleMinLimit || limit > SampleMaxLimit {
		return Sample{}, errs.Newf(errs.CodePLTValidationFailed,
			"limit 必须在 %d..%d 之间", SampleMinLimit, SampleMaxLimit).
			WithFields(errs.FieldError{Field: "limit", Message: "超出允许范围"})
	}
	b, err := s.batch(ctx, batchID)
	if err != nil {
		return Sample{}, err
	}
	if b.ObjectPath == "" {
		return Sample{}, fmt.Errorf("%w: 批次 %s 未记录归档物路径", ErrArtifactUnavailable, b.ID)
	}
	sample, err := s.reader.ReadSample(ctx, b.ObjectPath, limit)
	if err != nil {
		return Sample{}, fmt.Errorf("%w: 批次 %s: %w", ErrArtifactUnavailable, b.ID, err)
	}
	return sample, nil
}

// CheckRestore 只读校验一个批次的可恢复性（不导入任何数据）。
//
// 三项检查：归档物可读 → sha256 与记录一致 → 行数与记录一致。
// **任一失败都返回 ok=false 且带具体原因**；只有全部通过才 ok=true。
//
// 返回值与 error 是两个维度：
//   - error != nil：没法得出结论（批次不存在 / 归档物读不到）；
//   - error == nil 且 OK == false：有结论，归档不可用于恢复。
//
// 把两者混成一个会让 handler 只有两种选择——要么 404 掩盖「归档损坏」，
// 要么把「路径配错」报成 200 + ok=false 让运维去查 manifest。
func (s *Service) CheckRestore(ctx context.Context, batchID string) (RestoreCheck, error) {
	b, err := s.batch(ctx, batchID)
	if err != nil {
		return RestoreCheck{}, err
	}
	if b.ObjectPath == "" {
		return RestoreCheck{}, fmt.Errorf("%w: 批次 %s 未记录归档物路径", ErrArtifactUnavailable, b.ID)
	}

	info, err := s.reader.Inspect(ctx, b.ObjectPath)
	if err != nil {
		return RestoreCheck{}, fmt.Errorf("%w: 批次 %s: %w", ErrArtifactUnavailable, b.ID, err)
	}

	res := RestoreCheck{
		CheckedAt:        s.clock().UTC(),
		Checksum:         info.SHA256,
		ExpectedChecksum: b.ManifestHash,
	}

	// 1. 校验和。记录为空 = 从未校验过，按失败处理（不得默认通过）。
	switch {
	case b.ManifestHash == "":
		res.Errors = append(res.Errors,
			"批次未记录 sha256，无法确认归档物完整（不得默认通过）")
	case !equalFoldHex(info.SHA256, b.ManifestHash):
		res.Errors = append(res.Errors, fmt.Sprintf(
			"sha256 不匹配：记录 %s，实际 %s", b.ManifestHash, info.SHA256))
	}

	// 2. 行数。用 != 而不是 >=：多出来的行同样意味着归档物不是当初导出的那一个。
	rowsOK := info.Rows == b.RowCount
	if !rowsOK {
		res.Errors = append(res.Errors, fmt.Sprintf(
			"行数不匹配：记录 %d，实际 %d", b.RowCount, info.Rows))
	}

	// 3. 结论。**显式复算两个条件**而不是用 `len(res.Errors) == 0`：
	// 后者在未来新增检查项却忘了同步时，会把「新检查失败」算成通过。
	checksumOK := b.ManifestHash != "" && equalFoldHex(info.SHA256, b.ManifestHash)
	res.OK = checksumOK && rowsOK && len(res.Errors) == 0

	res.Tables = []RestoreTableCheck{{
		Name:         b.Channel,
		ExpectedRows: b.RowCount,
		ActualRows:   info.Rows,
		OK:           res.OK,
	}}

	return res, nil
}

// batch 解析对外标识并返回批次。
func (s *Service) batch(ctx context.Context, batchID string) (BatchRecord, error) {
	b, err := s.repo.Get(ctx, batchID)
	if err != nil {
		if errors.Is(err, ErrBatchNotFound) {
			return BatchRecord{}, err
		}
		return BatchRecord{}, fmt.Errorf("archive: 查询归档批次失败: %w", err)
	}
	if b.ID == "" {
		// 仓储契约要求「查不到」返回 ErrBatchNotFound。返回零值行是违约，
		// 但把违约当成「不存在」比把空 ID 传给下游更安全。
		return BatchRecord{}, ErrBatchNotFound
	}
	return b, nil
}

// equalFoldHex 比较两个十六进制摘要，大小写不敏感。
//
// 库里是 CHAR(64)，历史数据可能存大写；按字节比较会让「其实一致」的
// 摘要被判成不匹配，运维就会去重新导出——代价最高的误报。
func equalFoldHex(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'F' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'F' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
