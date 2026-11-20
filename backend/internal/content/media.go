package content

// 媒体库服务：登记（上传完成后写库）与读取。
//
// # 范围与边界
//
// 本文件**不处理文件字节**：上传流、缩略图生成、病毒扫描属于存储适配器
// （`cmd/` 注入的 `MediaStore`），本域只负责「文件已落地后，把它的元数据
// 登记成一条可被文章引用的记录」。这样拆分的理由：
//   - 元数据有唯一的真源（`content_media_files`），上传链路的幂等问题
//     不会渗进业务模型；
//   - 存储驱动的差异（本地 / S3 兼容）只影响 `disk` / `object_key`，
//     不改变「一条媒体记录」的形状。
//
// 存储迁移（C-CNT-003：本地 ↔ 远程，带进度）不在本批。迁移会改写
// `disk` / `path` / `object_key` 并留下中间态，必须在独立的服务里
// 用状态机管理，不能塞进这里的登记路径。
//
// # 为什么登记要做「路径与 URL 一致性」校验
//
// 数据库中 path 与 url 是两列独立字符串。上传层若把它们拼错（例如
// path=/uploads/content/a.jpg 而 url=/uploads/avatar/a.jpg），记录本身
// 合法、页面也能显示，但删除该媒体时按 path 找文件会找不到，而按 url
// 回查又会指向另一张图。因此登记时要求：URL 的路径部分必须包含 path
// 的最后一段文件名，否则拒绝——这是两列之间唯一可自动验证的一致性。

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// MediaRepository 是媒体登记的持久化契约。
//
// 适配器必须实现的语义：
//   - `Insert` 回填 ID；`content_media_files` 没有业务唯一键（同一文件
//     可以重复上传成不同记录），因此不需要冲突翻译。
//   - `GetByID` 无行时返回 `ErrMediaFileNotFound`，不要返回 `(nil, nil)`。
//   - `List` 排序 `created_at DESC, id DESC`（最新上传在前；同一毫秒内
//     按 ID 兜底，否则分页会漏行或重行）。
//   - `FindByDigest` 按内容指纹查重；无命中返回 `(nil, nil)`（不是错误）。
//     本域不存 digest 列，适配器可由 path/size/mime 组合派生，或查询
//     存储层自身的对象元数据。
type MediaRepository interface {
	// Insert 新建媒体记录并回填 ID。
	Insert(ctx context.Context, file *MediaFile) error
	// GetByID 按主键读取；无行返回 ErrMediaFileNotFound。
	GetByID(ctx context.Context, id uint64) (*MediaFile, error)
	// List 按分组分页列出；group 为空表示不过滤分组。
	List(ctx context.Context, group MediaGroup, limit, offset int32) ([]MediaFile, error)
	// Count 统计分组内记录数（过滤条件必须与 List 完全一致）。
	Count(ctx context.Context, group MediaGroup) (int64, error)
	// FindByDigest 按内容指纹查重；无命中返回 (nil, nil)。
	FindByDigest(ctx context.Context, digest string) (*MediaFile, error)
}

// MediaPage 是媒体列表的分页结果。
type MediaPage struct {
	Items      []MediaFile
	Page       int32
	PageSize   int32
	Total      int64
	TotalPages int32
}

// MediaService 是媒体库用例层。
type MediaService struct {
	repo MediaRepository
}

// NewMediaService 构造服务。
//
// **fail-closed**：repo 为 nil 直接拒绝构造。
func NewMediaService(repo MediaRepository) (*MediaService, error) {
	if repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaRepository 不能为 nil（服务装配缺失）")
	}
	return &MediaService{repo: repo}, nil
}

// Register 登记一条媒体记录。
//
// 幂等性说明：`content_media_files` 没有业务唯一键，重复登记会产生多条
// 指向同一文件的记录（旧库 AUTO_INCREMENT=73 即现状）。本方法**不去重**：
// 两次上传是两个独立动作，各自的引用与删除互不影响；若上层需要「同内容
// 只保留一份」，用 Digest 预检查后再决定是否登记（见 FindByDigest）。
//
// 输入用指针的理由同 ArticleService.Create：128 字节结构体按值传递会触发
// gocritic 的 hugeParam，且 Normalized 是原地归一。
func (s *MediaService) Register(ctx context.Context, in *MediaInput) (*MediaFile, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaService 未初始化（必须用 NewMediaService 构造）")
	}
	if in == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "媒体登记输入不能为 nil")
	}
	// Validate 内部先归一（原地生效），理由同 ArticleService.Create。
	if err := in.Validate(); err != nil {
		return nil, err
	}
	if err := validatePathURLAgreement(in.Path, in.URL); err != nil {
		return nil, err
	}

	file := &MediaFile{
		Filename:   in.Filename,
		Path:       in.Path,
		URL:        in.URL,
		MimeType:   in.MimeType,
		SizeBytes:  in.SizeBytes,
		Width:      in.Width,
		Height:     in.Height,
		Group:      in.Group,
		Disk:       in.Disk,
		ObjectKey:  in.ObjectKey,
		UploadedBy: in.UploadedBy,
	}
	if err := s.repo.Insert(ctx, file); err != nil {
		return nil, fmt.Errorf("content: 登记媒体文件失败: %w", err)
	}
	if file.ID == 0 {
		return nil, errs.New(errs.CodePLTInternal,
			"content: 媒体登记后未回填 ID（仓储适配器实现缺陷）")
	}
	return file, nil
}

// Get 读取媒体详情。
func (s *MediaService) Get(ctx context.Context, id uint64) (*MediaFile, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaService 未初始化（必须用 NewMediaService 构造）")
	}
	if id == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "媒体文件 ID 不能为 0")
	}
	file, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMediaFileNotFound) {
			return nil, mediaFileNotFoundError(id)
		}
		return nil, fmt.Errorf("content: 读取媒体文件 %d 失败: %w", id, err)
	}
	if file == nil {
		return nil, mediaFileNotFoundError(id)
	}
	if file.ID != id {
		return nil, errs.Newf(errs.CodePLTInternal,
			"媒体读取错位：请求 id=%d，返回 id=%d（仓储适配器实现缺陷）", id, file.ID)
	}
	return file, nil
}

// List 分页列出媒体记录（管理端媒体库）。
//
// group 为空表示不过滤；非空时先校验分组标识形状，避免把 `?group=`
// 的空值当成「全部」而掩盖客户端的参数拼装错误。
func (s *MediaService) List(ctx context.Context, group MediaGroup, page, pageSize int32) (*MediaPage, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaService 未初始化（必须用 NewMediaService 构造）")
	}
	group = MediaGroup(strings.ToLower(strings.TrimSpace(string(group))))
	if group != "" {
		if err := validateMediaGroup(group); err != nil {
			return nil, err
		}
	}
	page, pageSize = normalizePaging(page, pageSize)

	total, err := s.repo.Count(ctx, group)
	if err != nil {
		return nil, fmt.Errorf("content: 统计媒体文件失败: %w", err)
	}
	if total < 0 {
		return nil, errs.Newf(errs.CodePLTInternal, "媒体文件计数为负：%d，数据或仓储适配器异常", total)
	}
	if total == 0 {
		return emptyMediaPage(page, pageSize, 0), nil
	}
	offset, ok := pagingOffset(page, pageSize)
	if !ok || int64(offset) >= total {
		return emptyMediaPage(page, pageSize, total), nil
	}
	items, err := s.repo.List(ctx, group, pageSize, offset)
	if err != nil {
		return nil, fmt.Errorf("content: 查询媒体文件失败: %w", err)
	}
	out := make([]MediaFile, 0, len(items))
	for i := range items {
		if group != "" && items[i].Group != group {
			// 适配器漏写 WHERE：宁可少一条也不能让「头像分组」里混进内容配图。
			continue
		}
		out = append(out, items[i])
	}
	return &MediaPage{
		Items:      out,
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: totalPages(total, pageSize),
	}, nil
}

// Digest 返回媒体的内容指纹（供上传前的查重与日志关联）。
//
// 指纹只由存储定位信息派生，**不读取文件字节**：本域拿不到内容流。
// 输入相同 → 指纹相同；因此它只能用于「同一个对象重复登记」的检测，
// 不能用来判断「两段不同的字节是不是同一张图」（那需要上传层的哈希）。
//
// 用 sha256 而不是把字段直接拼成字符串：拼接后的长度可能几 KB，
// 进日志或索引都不合适；哈希把长度固定下来且不泄漏路径细节。
func (f *MediaFile) Digest() string {
	if f == nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(f.digestBytes())
}

// HexDigest 返回十六进制形式的指纹（便于人工比对与 grep）。
func (f *MediaFile) HexDigest() string {
	if f == nil {
		return ""
	}
	return hex.EncodeToString(f.digestBytes())
}

// digestBytes 计算 128 位指纹原始字节，两个公开形式共用。
//
// 截断到 128 位：碰撞概率仍可忽略，而指纹更短、便于日志与 URL 参数。
// 分隔符用 \x00：路径与 URL 里不会出现 NUL（登记校验已拒绝控制字符），
// 因此 `a\x00b` 与字段边界偏移不会撞成同一个输入。
func (f *MediaFile) digestBytes() []byte {
	h := sha256.New()
	for _, part := range []string{string(f.Disk), f.Path, f.URL, f.Filename} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return h.Sum(nil)[:16]
}

// FindByDigest 按指纹查重，无命中返回 (nil, nil)。
func (s *MediaService) FindByDigest(ctx context.Context, digest string) (*MediaFile, error) {
	if s == nil || s.repo == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaService 未初始化（必须用 NewMediaService 构造）")
	}
	digest = strings.TrimSpace(digest)
	if digest == "" {
		return nil, errs.New(errs.CodePLTValidationFailed, "内容指纹 digest 不能为空")
	}
	if len(digest) > 128 {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"内容指纹过长：%d 字符（上限 128）", len(digest))
	}
	file, err := s.repo.FindByDigest(ctx, digest)
	if err != nil {
		return nil, fmt.Errorf("content: 按指纹查询媒体失败: %w", err)
	}
	if file != nil && file.ID == 0 {
		return nil, errs.New(errs.CodePLTInternal,
			"content: 指纹查询返回了未初始化 ID 的媒体记录（仓储适配器实现缺陷）")
	}
	return file, nil
}

// emptyMediaPage 构造空页（Items 非 nil）。
func emptyMediaPage(page, pageSize int32, total int64) *MediaPage {
	return &MediaPage{
		Items:      []MediaFile{},
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: totalPages(total, pageSize),
	}
}

// validatePathURLAgreement 校验 path 与 url 指向同一个文件。
//
// 规则：URL 的路径部分必须以 path 的最后一个路径段结尾。只比较文件名
// 而不比较整个路径，是因为 CDN/网关常把 URL 前缀改写成别的域名与目录
// （`/uploads/...` → `https://cdn.example.com/media/...`），但文件名
// 在两侧必须一致。
//
// 这条校验抓的是「上传层把 path 与 url 写到不同文件」这一类错位：
// 记录合法、页面能显示，但删除时按 path 找文件会遇到另一个对象。
func validatePathURLAgreement(path, rawURL string) error {
	base := path
	if idx := strings.LastIndexByte(base, '/'); idx >= 0 {
		base = base[idx+1:]
	}
	if base == "" {
		// validateMediaPath 已拒绝空路径，这里只是防御：没有文件名就无从比对。
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体路径 %q 没有可识别的文件名，无法与 URL 校验一致性", path)
	}
	// URL 解码后再比对：中文/空格文件名在 URL 里是百分号编码的，
	// 直接拿编码串比对必然失败，会把合法登记全拒掉。
	decodedURL, err := url.PathUnescape(rawURL)
	if err != nil {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体 URL 的百分号编码非法：%q", rawURL)
	}
	// 必须以 `/`+文件名结尾，而不是裸后缀：裸后缀会把 `xcat.png`
	// 当成与 `cat.png` 一致，从而放过真正的错位。
	if !strings.HasSuffix(decodedURL, "/"+base) {
		return errs.Newf(errs.CodePLTValidationFailed,
			"媒体 URL 与存储路径不一致：path 的文件名 %q 未出现在 URL %q 的末尾路径段（两列可能写到了不同文件）",
			base, rawURL)
	}
	return nil
}

// RegisteredBefore 报告记录是否早于给定时刻，供归档/清理任务筛选。
//
// 单独成方法而不是让调用方比较 CreatedAt：时间字段的零值语义在迁移里
// 是「旧库 NULL」而非 Unix 纪元，用 IsZero 判断比 `Before(time.Time{})`
// 更不容易写反。
func (f *MediaFile) RegisteredBefore(cutoff time.Time) bool {
	if f == nil || f.CreatedAt.IsZero() {
		return false
	}
	return f.CreatedAt.Before(cutoff)
}
