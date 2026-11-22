package adapter

// 本地文件系统的媒体存储实现。
//
// # 用途
//
// 同时实现两个消费方接口：
//
//	ticket.AttachmentUploader   `POST /client/tickets/attachments`（工单图片）
//	mediafiles.Storage          `POST /admin/media_files`（管理端媒体上传）
//
// 加一个 `content_media_files` 登记行：`path` 是相对路径、`url` 是可直接
// 展示的地址、`disk='local'`、`object_key` 为 NULL（本地无对象键）。
//
// # 为什么是本地文件系统
//
// 仓库此前没有任何落盘抽象，上传端点在装配层保持 nil，因此两条端点都是
// 「明确拒绝」。本实现提供一个**可运行的最小能力**：单机部署立刻可用，
// 多机部署应换成 S3 兼容实现——接口不变，只需替换装配层的那一行。
//
// 这一点必须说清楚：本地盘的 `url` 由 `MediaBaseURL` 拼出，它指向的是
// **本进程所在机器**的静态目录。多实例部署时，用户可能被路由到没有该文件
// 的实例上。因此装配层把这个实现标为「单实例」能力，多实例部署应改用
// 共享存储（同一个 `MediaStore` 接口）。
//
// # 文件名与路径
//
// 不用用户上传的原始文件名做路径：那是路径穿越的入口（`../../etc/passwd`）。
// 落盘名由「时间前缀 + 随机串 + 白名单扩展名」组成，原始文件名只存进
// `content_media_files.filename` 供展示。
//
// 扩展名走白名单而不是从 Content-Type 推断：后者是客户端声称的，可伪造；
// 而扩展名决定了 web 服务器将来怎么响应这个文件。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/platform/mediafiles"
	"caiwu/reconstruction/internal/ticket"
)

// allowedUploadExts 是允许落盘的扩展名白名单。
//
// 只收图片与常见文档：可执行脚本（.php/.sh/.exe）一律拒绝——即使 web 服务器
// 配置正确，把可执行文件存进可访问目录也只是在赌配置不出错。
var allowedUploadExts = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".gif":  "image/gif",
	".pdf":  "application/pdf",
}

// LocalMediaStore 把上传写到本地目录并登记到 `content_media_files`。
type LocalMediaStore struct {
	db *sql.DB
	q  *dbgen.Queries
	// root 是落盘根目录（绝对路径）。文件写到 root/<group>/<YYYYMMDD>/<name>。
	root string
	// baseURL 是 `url` 列的前缀（如 `https://example.com/uploads`）。
	baseURL string
}

// NewLocalMediaStore 构造。
//
// root 必须可写：构造期就 `MkdirAll` 并做一次写探测，把「目录不存在/只读」
// 这类问题暴露在启动期，而不是等第一个用户上传失败。
func NewLocalMediaStore(db *sql.DB, root, baseURL string) (*LocalMediaStore, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（LocalMediaStore）")
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, errors.New("adapter: 媒体存储根目录不能为空")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("adapter: 解析媒体根目录失败: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("adapter: 创建媒体根目录 %s 失败: %w", abs, err)
	}
	// 写探测：目录存在不等于可写（只读挂载、权限位错误都很常见）。
	probe := filepath.Join(abs, ".write-probe")
	if werr := os.WriteFile(probe, []byte("ok"), 0o644); werr != nil {
		return nil, fmt.Errorf("adapter: 媒体根目录 %s 不可写: %w", abs, werr)
	}
	if rerr := os.Remove(probe); rerr != nil {
		// 删不掉不算致命，只记在错误链里由调用方决定是否告警。
		return nil, fmt.Errorf("adapter: 媒体根目录可写但无法清理探测文件: %w", rerr)
	}
	return &LocalMediaStore{
		db:      db,
		q:       dbgen.New(db),
		root:    abs,
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
	}, nil
}

// 编译期断言：两个消费方接口。
var (
	_ ticket.AttachmentUploader = (*LocalMediaStore)(nil)
	_ mediafiles.Storage        = (*LocalMediaStore)(nil)
)

// UploadTicketAttachment 实现 `ticket.AttachmentUploader`。
//
// 工单图片归到 `ticket` 分组，与内容素材分开——两者的保留策略与展示位置不同。
func (s *LocalMediaStore) UploadTicketAttachment(ctx context.Context, in ticket.AttachmentUpload) (*ticket.UploadedAttachment, error) {
	if s == nil || s.q == nil {
		return nil, errors.New("adapter: 媒体存储未初始化")
	}
	if len(in.Data) == 0 {
		return nil, errors.New("adapter: 上传内容为空")
	}
	stored, err := s.store(ctx, storeInput{
		Group:       "ticket",
		Filename:    in.Filename,
		ContentType: in.ContentType,
		Data:        in.Data,
		UploaderID:  uint64(in.Actor.ID),
	})
	if err != nil {
		return nil, err
	}
	return &ticket.UploadedAttachment{
		ID:          formatIDUint(stored.ID),
		URL:         stored.URL,
		Filename:    stored.Filename,
		ContentType: stored.MimeType,
		SizeBytes:   stored.SizeBytes,
	}, nil
}

// storeInput 是两条上传路径的公共入参。
type storeInput struct {
	Group       string
	Filename    string
	ContentType string
	Data        []byte
	UploaderID  uint64
}

// storedFile 是落盘 + 登记后的结果。
type storedFile struct {
	ID        uint64
	URL       string
	Filename  string
	MimeType  string
	SizeBytes int64
	RelPath   string
}

// store 落盘并登记。
//
// 顺序：先写文件、再插登记行。反过来的话，登记成功而写盘失败会留下一条
// 指向不存在文件的记录（列表里能看到、点开 404）。
func (s *LocalMediaStore) store(ctx context.Context, in storeInput) (*storedFile, error) {
	ext, mime, err := classifyUpload(in.Filename, in.ContentType)
	if err != nil {
		return nil, err
	}
	name, err := randomFilename(ext)
	if err != nil {
		return nil, err
	}

	day := time.Now().UTC().Format("20060102")
	relDir := path.Join(in.Group, day)
	absDir := filepath.Join(s.root, filepath.FromSlash(relDir))
	// 纵深防御：即便校验层被绕过，也确保最终目录仍在媒体根目录之内。
	// `filepath.Join` 会解析 `..`，分组含穿越片段时 absDir 会跑出 root——这里最后一道闸。
	if !pathWithinRoot(s.root, absDir) {
		return nil, fmt.Errorf("adapter: 上传目录 %q 越出媒体根目录（拒绝路径穿越）", relDir)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return nil, fmt.Errorf("adapter: 创建上传目录失败: %w", err)
	}
	relPath := path.Join(relDir, name)
	absPath := filepath.Join(absDir, name)
	// O_EXCL：同名文件已存在时报错而不是覆盖。名字是随机的，
	// 撞名说明随机源出了问题，盖掉别人的文件是不可接受的。
	f, err := os.OpenFile(absPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("adapter: 创建上传文件失败: %w", err)
	}
	if _, werr := f.Write(in.Data); werr != nil {
		_ = f.Close()
		_ = os.Remove(absPath)
		return nil, fmt.Errorf("adapter: 写入上传文件失败: %w", werr)
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(absPath)
		return nil, fmt.Errorf("adapter: 关闭上传文件失败: %w", cerr)
	}

	url := s.baseURL + "/" + relPath
	res, insErr := s.q.InsertMediaFile(ctx, dbgen.InsertMediaFileParams{
		Filename:   sanitizeFilename(in.Filename),
		Path:       relPath,
		Url:        url,
		MimeType:   sql.NullString{String: mime, Valid: mime != ""},
		SizeBytes:  uint64(len(in.Data)),
		Width:      sql.NullInt32{},
		Height:     sql.NullInt32{},
		GroupName:  in.Group,
		Disk:       "local",
		ObjectKey:  sql.NullString{},
		UploadedBy: in.UploaderID,
	})
	if insErr != nil {
		// 登记失败必须删掉已写入的文件：否则磁盘会慢慢堆满没人引用的孤儿文件。
		_ = os.Remove(absPath)
		return nil, fmt.Errorf("adapter: 登记媒体文件失败: %w", insErr)
	}
	id, idErr := res.LastInsertId()
	if idErr != nil {
		return nil, fmt.Errorf("adapter: 读取媒体文件 ID 失败: %w", idErr)
	}
	return &storedFile{
		ID:        uint64(id),
		URL:       url,
		Filename:  in.Filename,
		MimeType:  mime,
		SizeBytes: int64(len(in.Data)),
		RelPath:   relPath,
	}, nil
}

// classifyUpload 从文件名取扩展名并校验白名单。
//
// **不信任 Content-Type**：客户端可以随便声称。这里以扩展名为准，
// 并在返回的 mime 上使用白名单里的规范值（而不是客户端给的值），
// 这样数据库里不会出现 `text/html` 配 `.png` 这种能被浏览器当脚本执行的组合。
func classifyUpload(filename, claimedType string) (ext, mime string, err error) {
	ext = strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if ext == "" {
		return "", "", errors.New("adapter: 上传文件缺少扩展名")
	}
	mime, ok := allowedUploadExts[ext]
	if !ok {
		// 用域哨兵而不是普通 error：handler 靠 errors.Is 把它翻成 422。
		// 返回裸 error 会让用户输入错误以 500 出现，调用方会以为重试有用。
		return "", "", fmt.Errorf("%w：%q（允许 jpg/png/webp/gif/pdf）",
			mediafiles.ErrUnsupportedMediaType, ext)
	}
	// 客户端声明的类型与白名单冲突时以白名单为准，但把冲突记进错误链的
	// 场景留给调用方判断——这里只做「用规范值」。
	_ = claimedType
	return ext, mime, nil
}

// randomFilename 生成「时间前缀 + 16 字节随机」的落盘名。
//
// 时间前缀让目录里的文件按时间自然排序；随机段防止可预测。
func randomFilename(ext string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("adapter: 生成上传文件名失败: %w", err)
	}
	return time.Now().UTC().Format("150405") + "-" + hex.EncodeToString(buf) + ext, nil
}

// sanitizeFilename 清理原始文件名用于展示（去掉路径段与控制字符）。
//
// 只影响 `filename` 列的展示值：落盘名是随机生成的，原始名从不参与路径拼接。
func sanitizeFilename(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." {
		return "upload"
	}
	if len(name) > 255 {
		name = name[:255]
	}
	return name
}

// formatIDUint 把 ID 转成十进制字符串（对外 ID 一律字符串，ADR-014）。
func formatIDUint(v uint64) string {
	return fmt.Sprintf("%d", v)
}

// StoreMedia 实现 `mediafiles.Storage`（管理端上传）。
//
// 分组取调用方给的 Group，空则落 `content`——与 `content_media_files.group_name`
// 的默认值一致。
func (s *LocalMediaStore) StoreMedia(ctx context.Context, in mediafiles.Upload) (*mediafiles.File, error) {
	if s == nil || s.q == nil {
		return nil, errors.New("adapter: 媒体存储未初始化")
	}
	if len(in.Data) == 0 {
		return nil, errors.New("adapter: 上传内容为空")
	}
	if in.Actor == 0 {
		// 0 在该列语义上是「系统」；管理员上传记成系统操作会让审计失真。
		return nil, errors.New("adapter: 媒体上传缺少管理员 ID")
	}
	group := strings.TrimSpace(in.Group)
	if group == "" {
		group = "content"
	}
	stored, err := s.store(ctx, storeInput{
		Group:       group,
		Filename:    in.Filename,
		ContentType: in.ContentType,
		Data:        in.Data,
		UploaderID:  in.Actor,
	})
	if err != nil {
		return nil, err
	}
	groupPtr := group
	return &mediafiles.File{
		ID:          stored.ID,
		URL:         stored.URL,
		Filename:    stored.Filename,
		SizeBytes:   stored.SizeBytes,
		ContentType: stored.MimeType,
		Kind:        mediaKindOf(stored.MimeType),
		Group:       &groupPtr,
		Driver:      "local",
		CreatedAt:   time.Now().UTC(),
	}, nil
}

// mediaKindOf 按 MIME 前缀派生展示类型。
//
// 与 content 域列表页的派生口径一致（image/video/document/other）：
// 两处不一致会让同一个文件在上传响应与列表里显示成不同类型。
func mediaKindOf(mime string) string {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case mime == "application/pdf",
		strings.HasPrefix(mime, "text/"),
		strings.Contains(mime, "word"), strings.Contains(mime, "excel"),
		strings.Contains(mime, "presentation"):
		return "document"
	default:
		return "other"
	}
}

// pathWithinRoot 报告 target 是否在 root 之内（含 root 本身）。
//
// 用于上传目录的纵深防御：`filepath.Join` 会解析 `..`，分组含穿越片段时
// 拼出的目录可能跑出媒体根。比较前各自 Clean，避免 `root/../x` 这类绕法。
func pathWithinRoot(root, target string) bool {
	rc := filepath.Clean(root)
	tc := filepath.Clean(target)
	if tc == rc {
		return true
	}
	// 用带尾分隔符的前缀比较，防止 `/data/media-evil` 误判为 `/data/media` 的子路径。
	return strings.HasPrefix(tc, rc+string(filepath.Separator))
}
