package mediafiles

// 本文件是「管理端上传媒体」（adminUploadMediaFile）的领域模型。
//
// # 覆盖范围（api/openapi.yaml）
//
//	POST /api/v1/admin/media_files    adminUploadMediaFile
//	    multipart/form-data: file（必填，≤ 20 MB）+ group（可选，≤ 64 字符）
//	    → 201 MediaFile
//
// # 本域为什么不持有存储实现
//
// 「把字节写进哪里」是存储适配器的职责（本地磁盘 / S3 / OSS / COS），
// 而 Go 侧**当前没有任何媒体存储写适配器**：`internal/content` 的
// `MediaService.Register` 只负责「文件已落地后，把元数据登记成一行」，
// 上传统道由 `cmd/` 注入的 `MediaStore` 承担——那个实现还不存在。
//
// 按本批边界（只改 `internal/platform/**`、`cmd/adapter/`），本包定义
// **能力契约**（`Storage`）而不是重写一遍登记 SQL：
//
//   - 装配层注入实现后，本端点走完整上传链路（嗅探 → 存储 → 登记 → 201）；
//   - 未注入实现时（**本批的真实状态**），参数合法的请求得到 **501**
//     `PLT_NOT_IMPLEMENTED`，detail 写明缺什么。绝不返回 200 + 伪造的
//     `MediaFile`（那会让运营以为文件已可被文章引用，而对象根本不存在）。
//
// 这与 `internal/platform/logquery` 同款口径：能力缺失是**结论**不是故障，
// 重试永远不会成功；而参数错误仍应优先报 422，让客户端先修请求。
//
// # 为什么本包不在 internal/content
//
// 契约把这条端点归在 `content` tag 下，`content_media_files` 也是 content
// 域的表。本批边界不允许改 `internal/content/**`，因此实现落在平台包、
// 由 `cmd/adapter` 桥接到 content 域的登记能力（见 `cmd/adapter/media_upload.go`）。
// 接线完成后应将本包迁回 content 域——已记入 coordinatorTodo。
//
// # 金额
//
// 本域没有金额列；`size_bytes` 是文件字节数（非金额），用 int64 接收并在
// 校验时拒绝负数（上传层解析失败可能得到负值，强转成 uint64 会变成天文数字）。

import (
	"context"
	"errors"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// 上传约束（与契约逐字对应）。
const (
	// MaxUploadBytes 是单文件上限：契约写明「单文件 ≤ 20 MB」。
	//
	// 20 MiB（不是 20_000_000）：契约的 MB 在工程语境下按 MiB 理解，
	// 与用户上传工具的「20 MB」一致；差 4.8% 会让 20.0 MB 的文件
	// 在契约允许的边界上被拒。
	MaxUploadBytes = 20 << 20
	// MaxGroupLen 是 `group` 字段上限（契约 maxLength: 64）。
	//
	// 按**字符**计而不是字节：契约的 maxLength 是字符语义，而中文字符
	// 在 UTF-8 下占 3 字节——按字节拒绝会让 22 个汉字的合法分组被 422。
	MaxGroupLen = 64
	// formFieldFile / formFieldGroup 是 multipart 字段名（契约）。
	formFieldFile  = "file"
	formFieldGroup = "group"
	// multipartSlack 是 multipart 边界与表单头的余量。
	//
	// MaxBytesReader 限制的是**整个请求体**（含边界、字段头、可能的多余
	// 字段），只给文件本身留上限会让恰好 20 MB 的合法文件在解析阶段被判超限。
	multipartSlack = 1 << 20
	// maxFilenameLen 是落库列 `filename VARCHAR(255)` 的字符上限。
	maxFilenameLen = 255
)

// Upload 是一次上传的（已解析、已嗅探）输入。
//
// 由 HTTP 层构造：ContentType 来自**服务端嗅探**（`http.DetectContentType`），
// 不信任客户端声明的 Content-Type——后者可以任意伪造，而媒体库允许
// 任意类型，伪造它只会让「下载时浏览器按错误类型渲染」。
type Upload struct {
	// Actor 是上传的管理员 ID（写进 `content_media_files.uploaded_by`）。
	// 必须非零：0 在该列语义上是「系统」，会把管理员操作记成系统操作。
	Actor uint64
	// Filename 是清洗后的文件名（去路径分隔符与控制字符）。
	Filename string
	// ContentType 是嗅探得到的 MIME。
	ContentType string
	// SizeBytes 是字节数（= len(Data)，由本层计算，不接受调用方传入）。
	SizeBytes int64
	// Data 是文件内容（已受 MaxUploadBytes 限制）。
	Data []byte
	// Group 是可选分组；空串表示未指定。
	Group string
}

// File 是上传成功后的对外视图（契约 `MediaFile` 的子集）。
//
// 字段与契约对齐；`kind` 由实现（content 域）按 mime 前缀派生，
// 本包**不复制**那张前缀表（复制即第二真源，两处漂移时同一文件在
// 列表页与上传响应里会显示成不同 kind）。
type File struct {
	// ID 是内部自增主键；对外输出为十进制字符串。
	ID uint64
	// URL 是完整访问 URL（http(s)）或站内绝对路径。
	URL string
	// Filename 是落库文件名（可能与上传时的名字不同：实现会加随机后缀
	// 防覆盖/防探测）。
	Filename string
	// SizeBytes 是落库的文件字节数。
	SizeBytes int64
	// ContentType 是落库的 MIME。
	ContentType string
	// Kind 是派生类型：image / video / document / other。
	Kind string
	// Group 为 nil 表示未指定分组。
	Group *string
	// Driver 是存储驱动标识（local / s3 / oss / cos）。
	Driver string
	// CreatedAt 是登记时刻。
	CreatedAt time.Time
}

// Storage 是「存储 + 登记」的组合能力，由 `cmd/adapter` 桥接实现。
//
// 一个方法而不是两个（先存字节、再登记元数据）：两步分开会让调用方有机会
// 只做一半——文件已写入但没登记（孤儿对象）或登记了却没有文件（死链）。
// 实现必须在**同一次调用内**完成两件事，并在失败时自行清理已写入的字节。
//
// 语义要求：
//   - 返回的 ID 必须非零、URL / Filename 必须非空（否则记录无法被文章引用）；
//   - 校验失败以 `*errs.Error`（422）返回，其余为内部错误；
//   - 实现负责把 `Upload.Group` 落成 `group_name`（空串 → 列默认值）。
type Storage interface {
	StoreMedia(ctx context.Context, in Upload) (*File, error)
}

// ErrUnsupportedMediaType 表示上传文件的类型不在允许范围内。
//
// 由存储实现返回（它按白名单校验扩展名），handler 翻译成 422：
// 这是**用户输入错误**，不是服务端故障——返回 500 会让调用方以为重试有用。
var ErrUnsupportedMediaType = errors.New("mediafiles: 不支持的文件类型")

// ErrStorageNotWired 是「存储未接入」的哨兵。
//
// 对外错误用 `errs.CodePLTNotImplemented`（501）表达，不定义一个
// 新业务码再翻译：它的处置方式（不重试、换部署或等接线）与 HTTP 状态码
// 一一对应，多一层映射只会让「哪些错误是 501」散落在两处。
// 哨兵只服务于 `errors.Is` 断言（测试与将来的装配自检），不对外输出。
var ErrStorageNotWired = errors.New("mediafiles: 媒体存储未接入")

// storageNotWiredDetail 是 501 的 detail 文案。
//
// 必须具体：只说「未接入」会让运维去查服务日志找缺口；写明「存储写入
// 适配器 + 对象存储」才知道该配什么。
const storageNotWiredDetail = "媒体上传尚未接入：本部署没有媒体存储写入适配器" +
	"（本地磁盘 / S3 / OSS / COS），对象无法落地，因此拒绝登记元数据"

// NotWiredError 返回「存储未接入」的 501 业务错误。
//
// 用 WithCause 挂上哨兵，让调用方既能按 HTTP 状态码处置（501），
// 也能用 `errors.Is(err, ErrStorageNotWired)` 在测试与自检里断言。
func NotWiredError() error {
	return errs.New(errs.CodePLTNotImplemented, storageNotWiredDetail).
		WithCause(ErrStorageNotWired)
}
