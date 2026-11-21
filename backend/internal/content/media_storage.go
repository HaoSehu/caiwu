package content

// 媒体库存储驱动清单（adminListMediaStorageDrivers）。
//
// # 为什么驱动清单是静态常量而不是一张表
//
// 「某驱动可用」的判据是**本进程是否装配了该驱动的读写适配器**，而适配器
// 是编译期由 `cmd/` 注入的（`internal/content` 只存 `disk` 标识，不 import
// 任何存储实现）。把驱动放进数据库会造出第二个真源：表里有一行 `s3`
// 并不代表这个进程能把文件写进 S3——两个真源一旦分叉，前端会向用户展示
// 一个「可选但必然失败」的上传目标。
//
// 因此清单在此以常量给出，`active` 也只由代码决定（见 mediaStorageDriverSpecs）。
//
// # 枚举与契约
//
// `api/openapi.yaml` 的 `MediaStorageDriver.code` 是闭集 `[local, s3, oss, cos]`，
// 本清单与它逐字一致。注意 `content_media_files.disk` 本身是**自由 slug**
// （插件可注册任意 `[a-z0-9_-]{1,24}`），历史行里可能出现不在本清单内的值；
// 这类行不进本接口（枚举是闭集，扩枚举要同步改 spec），但仍是合法数据，
// 媒体库按 disk 过滤时照常可见。
//
// # file_count / total_bytes
//
// 来自 `content_media_files` 的 `GROUP BY disk` 真实聚合，不是估算。聚合失败
// 一律报错（500），**不回退成 0**：0 会被运营读成「这个存储区没有文件」，
// 与「读不到」是完全相反的结论。
//
// # 未提供 configured
//
// 契约里 `configured` 是可选字段，含义是「该驱动的连接参数是否齐备」。Go
// 侧没有存储驱动的配置真源（插件配置在 plugin 域，本域只存 ID/slug），
// 编造一个 `configured` 只会成为第三个真源。省略比猜测安全——契约允许缺省。

import (
	"context"
	"fmt"
	"strings"

	"caiwu/reconstruction/internal/platform/errs"
)

// 远程存储驱动的标识（与 `content_media_files.disk` 的取值一致）。
//
// 只登记契约枚举里的三个远程驱动；插件自定义 slug 不在此列（见文件头）。
const (
	// MediaDiskS3 是 Amazon S3 兼容存储。
	MediaDiskS3 MediaDisk = "s3"
	// MediaDiskOss 是阿里云对象存储 OSS。
	MediaDiskOss MediaDisk = "oss"
	// MediaDiskCos 是腾讯云对象存储 COS。
	MediaDiskCos MediaDisk = "cos"
)

// MediaDiskUsage 是某个存储驱动上的文件数与总字节数（`GROUP BY disk` 的一行）。
//
// TotalBytes 是文件字节数之和（非金额），与 `size_bytes BIGINT UNSIGNED`
// 的语义一致；负数说明适配器扫描错列，必须报错而不是取绝对值。
type MediaDiskUsage struct {
	Disk       MediaDisk
	FileCount  int64
	TotalBytes int64
}

// MediaStorageUsageReader 是存储用量聚合的持久化契约，由 `cmd/adapter` 实现。
//
// 实现必须返回**按 disk 分组的全部行**（不得分页、不得只取前 N 行）：
// 本接口的消费方是「每个驱动一行」的完整清单，漏行会让某个驱动的
// file_count 永远显示 0。
type MediaStorageUsageReader interface {
	MediaUsageByDisk(ctx context.Context) ([]MediaDiskUsage, error)
}

// MediaStorageDriver 是契约 `MediaStorageDriver` 的领域形状。
type MediaStorageDriver struct {
	// Code 是驱动标识（契约闭集 local/s3/oss/cos）。
	Code MediaDisk
	// Name 是展示名（中文，前端直接渲染）。
	Name string
	// Active 表示本进程内可直接用于上传与迁移目标（见 mediaStorageDriverSpecs）。
	Active bool
	// FileCount / TotalBytes 是该驱动上已登记文件的统计。
	FileCount  int64
	TotalBytes int64
}

// mediaStorageDriverSpec 是一条静态驱动定义。
//
// Active 写死在常量里而不是运行时探测：探测需要存储适配器的注册表，
// 而 Go 侧目前没有任何远程适配器（`cmd/` 只注入了本地路径拼接），
// 让它在运行时返回 true 只能靠编造。接线远程适配器时，本表的 Active
// 与探测来源必须一起改（见 coordinatorTodo）。
type mediaStorageDriverSpec struct {
	Code   MediaDisk
	Name   string
	Active bool
}

// mediaStorageDriverSpecs 是驱动清单的唯一真源（顺序即响应顺序）。
//
// local 固定在首位：它是默认驱动（`content_media_files.disk` 的列默认值），
// 也是唯一不依赖外部配置的驱动。远程驱动按字母序排列，保证响应稳定。
var mediaStorageDriverSpecs = []mediaStorageDriverSpec{
	{Code: MediaDiskLocal, Name: "本地存储", Active: true},
	{Code: MediaDiskCos, Name: "腾讯云 COS", Active: false},
	{Code: MediaDiskOss, Name: "阿里云 OSS", Active: false},
	{Code: MediaDiskS3, Name: "Amazon S3", Active: false},
}

// MediaStorageService 是存储驱动清单的用例层。
type MediaStorageService struct {
	usage MediaStorageUsageReader
}

// NewMediaStorageService 构造服务。
//
// **fail-closed**：usage 为 nil 直接拒绝构造。没有用量来源时接口仍可返回
// 驱动名与 active，但 file_count/total_bytes 只能编造——两个来源混在一张
// 响应里比整只接口缺席更难排查。
func NewMediaStorageService(usage MediaStorageUsageReader) (*MediaStorageService, error) {
	if usage == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaStorageUsageReader 不能为 nil（存储用量未注入）")
	}
	return &MediaStorageService{usage: usage}, nil
}

// Drivers 返回驱动清单（每个已登记驱动一行，含用量统计）。
func (s *MediaStorageService) Drivers(ctx context.Context) ([]MediaStorageDriver, error) {
	if s == nil || s.usage == nil {
		return nil, errs.New(errs.CodePLTInternal,
			"content: MediaStorageService 未初始化（必须用 NewMediaStorageService 构造）")
	}
	rows, err := s.usage.MediaUsageByDisk(ctx)
	if err != nil {
		return nil, fmt.Errorf("content: 查询媒体存储用量失败: %w", err)
	}
	usage, err := indexMediaDiskUsage(rows)
	if err != nil {
		return nil, err
	}

	out := make([]MediaStorageDriver, 0, len(mediaStorageDriverSpecs))
	for i := range mediaStorageDriverSpecs {
		spec := &mediaStorageDriverSpecs[i]
		driver := MediaStorageDriver{
			Code:   spec.Code,
			Name:   spec.Name,
			Active: spec.Active,
		}
		if u, ok := usage[spec.Code]; ok {
			driver.FileCount = u.FileCount
			driver.TotalBytes = u.TotalBytes
		}
		out = append(out, driver)
	}
	return out, nil
}

// indexMediaDiskUsage 把聚合行收成 disk → 用量 的映射，并校验数据形状。
//
// 校验项都是「适配器扫描错列 / 数据损坏」的信号：
//   - 空 disk：无法归属到任何驱动，含它的汇总必然失真；
//   - 负数计数/字节数：`size_bytes` 是 UNSIGNED，负数只可能来自扫描错位；
//   - 重复 disk：`GROUP BY disk` 不可能产出重复行，重复即适配器违约。
//
// 未登记 slug（插件自定义驱动）**不报错**，收进映射后由调用方忽略：它们是
// 正常的历史数据，只是不在这张闭集清单里。
func indexMediaDiskUsage(rows []MediaDiskUsage) (map[MediaDisk]MediaDiskUsage, error) {
	out := make(map[MediaDisk]MediaDiskUsage, len(rows))
	for i := range rows {
		row := rows[i]
		disk := MediaDisk(strings.TrimSpace(string(row.Disk)))
		if disk == "" {
			return nil, errs.New(errs.CodePLTInternal,
				"content: 存储用量聚合返回了空 disk（仓储适配器扫描错列）")
		}
		if row.FileCount < 0 || row.TotalBytes < 0 {
			return nil, errs.Newf(errs.CodePLTInternal,
				"content: 存储驱动 %s 的用量为负（文件数 %d、字节数 %d），数据需要人工核查",
				string(disk), row.FileCount, row.TotalBytes)
		}
		if _, dup := out[disk]; dup {
			return nil, errs.Newf(errs.CodePLTInternal,
				"content: 存储用量聚合对驱动 %s 返回了重复行（GROUP BY 违约）", string(disk))
		}
		out[disk] = MediaDiskUsage{Disk: disk, FileCount: row.FileCount, TotalBytes: row.TotalBytes}
	}
	return out, nil
}
