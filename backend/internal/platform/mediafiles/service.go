package mediafiles

// 本文件是「管理端上传媒体」的用例层（1 个端点）。
//
// # 一个用例：Upload
//
// 顺序（顺序本身是规则）：
//
//  1. 入参校验（管理员 ID、文件名、MIME、体积、分组）→ 422；
//  2. 存储未接入 → **501**，detail 写明缺什么；
//  3. 委托 `Storage.StoreMedia`（写字节 + 登记元数据，一次完成）；
//  4. 校验实现返回值（ID / URL / 文件名非空）→ 违约 500。
//
// 第 1 步在第 2 步之前是刻意的：反过来的话，一个 30 MB 的请求会得到
// 「尚未接入」，客户端会去找运维而不是缩小文件——缺口报告掩盖了客户端
// 能自己修的问题（与 logquery 的「先校验、后 501」同款理由）。
//
// 「存储未接入」由注入的适配器返回 501（`adapter.MediaUploadRepo`），
// 不是构造期拒绝：部署没配对象存储是已知运行状态，而依赖缺失是装配错误。
//
// # 为什么服务层要独立于 HTTP
//
// 文件体积与分组的校验规则（MiB 上限、字符数上限、控制字符）与传输层无关；
// 将来若加「会员端上传工单附件」之类的入口，同一套规则必须复用，
// 而不是在第二个 handler 里再写一遍常量。
//
// # 空文件为什么是 422 而不是 201
//
// 0 字节的「文件」不可能是有效素材：它要么是客户端 bug（表单没选文件），
// 要么是探测流量。登记一条 0 字节记录会让媒体库出现永远打不开的缩略图。

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"caiwu/reconstruction/internal/platform/errs"
)

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Storage 是存储 + 登记能力（**必填**）。
	//
	// 「本部署没有存储」不由 nil 表达，而是由注入一个返回 501 的适配器表达
	// （`adapter.MediaUploadRepo`）。理由：构造器 fail-closed 是硬规则——
	// 依赖缺失属于装配错误，必须在启动阶段暴露；而「部署没配对象存储」是
	// 一个**已知的运行状态**，应当走正常的错误通道（501），不是装配错误。
	Storage Storage
}

// Service 是媒体上传的用例集。
type Service struct {
	storage Storage
}

// NewService 构造用例集；Storage 为 nil 即拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	if deps.Storage == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"mediafiles: Storage 不能为 nil（未接入存储时请注入返回 501 的适配器）")
	}
	return &Service{storage: deps.Storage}, nil
}

// StorageWired 报告存储是否已接入（启动日志与测试用）。
//
// 注意：它只回答「注入了实现」，不回答「实现能真正写字节」——
// 后者只有调用 `StoreMedia` 才知道（例如适配器是 501 桩时，本方法仍返回 true）。
func (s *Service) StorageWired() bool {
	return s != nil && s.storage != nil
}

// Upload 处理一次上传。
func (s *Service) Upload(ctx context.Context, in Upload) (*File, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := validateUpload(in); err != nil {
		return nil, err
	}

	file, err := s.storage.StoreMedia(ctx, in)
	if err != nil {
		// 存储侧的校验失败是 *errs.Error（422），原样上抛；
		// 其余为内部错误，包上下文后由 HTTP 层归一到 500。
		if errs.As(err) != nil {
			return nil, err
		}
		return nil, fmt.Errorf("mediafiles: 存储并登记媒体失败: %w", err)
	}
	if file == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"mediafiles: 存储实现返回空结果（违约：必须返回已登记的记录）")
	}
	// 成功路径也必须自证完整：没有 ID / URL 的媒体无法被文章引用，
	// 也无法在媒体库中打开——登记了等于没登记。
	if file.ID == 0 || strings.TrimSpace(file.URL) == "" || strings.TrimSpace(file.Filename) == "" {
		return nil, errs.New(errs.CodePLTInternal,
			"mediafiles: 存储实现违约：返回的记录缺 ID / URL / 文件名")
	}
	if file.SizeBytes <= 0 {
		// 实现没回传体积时用我们实际收到的字节数：这是已知事实，不是编造。
		file.SizeBytes = in.SizeBytes
	}
	if file.ContentType == "" {
		file.ContentType = in.ContentType
	}
	return file, nil
}

// ready 报告服务是否已被正确构造。
//
// 零值 Service 不可能持有仓储，放行只会换来 nil 解引用 panic：
// 一个请求的 500 可以定位，进程崩溃会把整批在线请求一起带走。
func (s *Service) ready() error {
	if s == nil || s.storage == nil {
		return errs.New(errs.CodePLTInternal,
			"mediafiles: Service 未初始化（必须用 NewService 构造）")
	}
	return nil
}

// validateUpload 校验上传输入（与传输层无关的全部规则）。
func validateUpload(in Upload) error {
	if in.Actor == 0 {
		return fieldError(formFieldFile, "缺少上传人（内部错误：令牌主体未解析）")
	}
	if err := validateFilename(in.Filename); err != nil {
		return err
	}
	if strings.TrimSpace(in.ContentType) == "" {
		return fieldError(formFieldFile, "无法识别文件类型（内容嗅探失败）")
	}
	if in.SizeBytes <= 0 {
		return fieldError(formFieldFile, "文件为空")
	}
	if in.SizeBytes > MaxUploadBytes {
		return fieldError(formFieldFile,
			fmt.Sprintf("文件超过 %d MB 上限", MaxUploadBytes>>20))
	}
	// Data 长度必须与声明的体积一致：不一致说明调用方在构造输入时
	// 算错了（或漏传），登记出的 size_bytes 会与实际对象不符。
	if int64(len(in.Data)) != in.SizeBytes {
		return fieldError(formFieldFile, "文件体积与内容长度不一致（内部错误）")
	}
	return validateGroup(in.Group)
}

// validateFilename 校验文件名。
//
// 规则与 `internal/content` 的 `validateMediaFilename` 同口径（不得含路径
// 分隔符、控制字符、`.`/`..`），但本包不 import 它——重复的规则必须
// 保持在两处同时可见，接线时若两边分叉，测试会先红。
func validateFilename(name string) error {
	v := strings.TrimSpace(name)
	if v == "" {
		return fieldError(formFieldFile, "文件名不能为空")
	}
	if strings.ContainsAny(v, `/\`) {
		return fieldError(formFieldFile, "文件名不得包含路径分隔符")
	}
	if v == "." || v == ".." {
		return fieldError(formFieldFile, "文件名非法")
	}
	if strings.ContainsFunc(v, unicode.IsControl) {
		return fieldError(formFieldFile, "文件名不得包含控制字符")
	}
	if n := utf8.RuneCountInString(v); n > maxFilenameLen {
		return fieldError(formFieldFile,
			fmt.Sprintf("文件名长度 %d 超过上限 %d 个字符", n, maxFilenameLen))
	}
	return nil
}

// validateGroup 校验可选分组。
//
// 空串表示未指定（实现落库时用列默认值 `content`）；非空时不得含空白或
// 控制字符——分组会进查询参数与缓存键，空白会让「brand assets」在
// URL 编码前后变成两个桶。
func validateGroup(group string) error {
	if group == "" {
		return nil
	}
	if strings.ContainsFunc(group, unicode.IsSpace) || strings.ContainsFunc(group, unicode.IsControl) {
		return fieldError(formFieldGroup, "分组不得包含空白或控制字符")
	}
	// 分组会拼进上传目录（`path.Join(group, day)`），必须限制为安全字符集：
	// 否则 `../` 可让文件写出媒体根目录（路径穿越）。只允许字母/数字/-/_，
	// 显式拒绝 `/`、`\`、`.`（因此 `..` 也被挡住）。
	for _, r := range group {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_'
		if !ok {
			return fieldError(formFieldGroup,
				"分组只能包含字母、数字、连字符与下划线")
		}
	}
	if n := utf8.RuneCountInString(group); n > MaxGroupLen {
		return fieldError(formFieldGroup,
			fmt.Sprintf("分组长度 %d 超过上限 %d 个字符", n, MaxGroupLen))
	}
	return nil
}

// fieldError 构造 422 业务错误（带字段定位）。
func fieldError(field, detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail).
		WithFields(errs.FieldError{Field: field, Message: detail})
}
