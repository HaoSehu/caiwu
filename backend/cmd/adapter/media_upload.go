package adapter

// 管理端「上传媒体」（adminUploadMediaFile）的桥接适配器。
//
// # 对应关系
//
//	MediaUploadRepo → mediafiles.Storage（StoreMedia）
//
// # 本批的真实状态：存储未接入
//
// 上传链路有两半：**把字节写进存储**（本地磁盘 / S3 / OSS / COS）与
// **把元数据登记成 `content_media_files` 一行**。后者由 content 域的
// `MediaService.Register` 承担；前者在 Go 侧**没有任何实现**——
// `internal/content/media.go` 文件头明确写道「本文件不处理文件字节：
// 上传流、缩略图生成、病毒扫描属于存储适配器（cmd/ 注入的 MediaStore）」，
// 而那个适配器至今不存在（`mediaStorageDriverSpecs` 里只有 local 是
// active，远程三个都是 false，见 `internal/content/media_storage.go`）。
//
// 因此本适配器**不做「只登记元数据」的半套实现**：
//
//	文件没落地 → 登记出的行是一个必然 404 的死链（url 指向不存在的对象），
//	而运营会以为上传成功。这比返回 501 糟得多。
//
// `StoreMedia` 因此返回 `mediafiles.NotWiredError()`（501 + 具体缺口），
// 由域层原样上抛。装配层**不应**用本适配器构造一个有存储的 Handler——
// 它存在的意义是让接线形状完整、让 501 有一个可测试的出口。
//
// # 接线后要改的地方（已记入 coordinatorTodo）
//
//  1. 新增真实的 `MediaStore` 实现（写盘 + 生成 path/url/object_key）；
//  2. 在 `cmd/api` 里把 `mediafiles.NewService(ServiceDeps{Storage: <实现>})`
//     接上，并把 `x-implemented` 改成 true；
//  3. 本适配器替换为「MediaStore + MediaService.Register」的组合实现，
//     保持 `mediafiles.Storage` 的语义（两半在一次调用内完成）。
//
// # 为什么仍要构造一个返回 501 的适配器
//
// 域层的 501 分支需要被测试驱动（见 `internal/platform/mediafiles` 的测试），
// 而「没有存储」是生产也会出现的真实状态（例如部署时漏配对象存储）。
// 把它写成装配期的 panic 会让整个管理端起不来——一个只读部署不该因为
// 媒体上传未配置而无法提供其它 300+ 个端点。

import (
	"context"

	"caiwu/reconstruction/internal/platform/mediafiles"
)

// MediaUploadRepo 把「尚无存储实现」桥接成 `mediafiles.Storage`。
//
// 无字段：它不持有 DB 也不持有路径——不该有的依赖一个都不给，
// 这样「接线时忘了注入存储」会在编译期（类型不满足）而不是运行期暴露。
type MediaUploadRepo struct{}

// NewMediaUploadRepo 构造适配器。
//
// 没有参数，也没有可失败的条件（nil 检查无从谈起）：返回值保留 error
// 是为了与其它适配器同形，装配层可以统一写 `repo, err := New...`。
func NewMediaUploadRepo() (*MediaUploadRepo, error) {
	return &MediaUploadRepo{}, nil
}

// 编译期断言：本适配器满足 `mediafiles.Storage`。
var _ mediafiles.Storage = (*MediaUploadRepo)(nil)

// StoreMedia 始终返回「未接入」（501）。
//
// 不写任何字节、不登记任何行：见文件头「为什么不做半套实现」。
//
// 返回的是 `mediafiles.NotWiredError()`（`*errs.Error`，501）而不是普通
// error：后者会被域层包成「存储并登记失败」再由 `errs.From` 归一成 500，
// 把「这个部署没有存储」伪装成服务端故障，客户端会开始重试。
func (r *MediaUploadRepo) StoreMedia(
	_ context.Context, _ mediafiles.Upload,
) (*mediafiles.File, error) {
	return nil, mediafiles.NotWiredError()
}
