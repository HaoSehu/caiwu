package dashboard

// 本文件是「管理端仪表盘摘要」的用例层（1 个端点）。
//
// # 一个用例：Summary
//
// 做的事情只有三件：
//
//  1. 按**注入的时区**算出「今日」的边界；
//  2. 取快照；
//  3. 汇总降级字段，生成 `generated_at`。
//
// 没有任何业务规则——口径全部在 `Repository` 的 SQL 里（见
// `db/queries/platform/dashboard.sql` 的逐条注释）。
//
// # 为什么「今日边界」必须在服务层算
//
// SQL 里写 `CURDATE()` 会用**数据库会话时区**，而 DSN 强制 `loc=UTC`：
// 结果就是「今日」按 UTC 切分，在 Asia/Shanghai 下早 8 小时。
// 而 `NOW()` 与 Go 侧 `time.Now()` 也可能来自不同机器。
// 因此边界一律由 Go 算好、以参数传入 —— 只有一个真源。
//
// # 单点失败为什么不是 500
//
// 契约里八个字段都是 `integer, minimum: 0`（**非可空**），前端拿到
// `undefined` 会渲染成空白或 NaN。因此单点失败时输出 0 + 记 Degraded，
// 让前端能画出完整卡片，同时由 `degraded` 提示「这个 0 不可信」。
//
// 只有两种整体失败：
//   - `Repository.Snapshot` 返回 error（连接池不可用等）；
//   - **全部**八个计数都失败（表全没了 / 权限错误）——此时输出一整页 0
//     会是一张「看起来一切正常」的假仪表盘，必须 500。
//
// # 时区
//
// `Location` 必填（fail-closed）。理由见 model.go 文件头
// 「时间口径」：静默回落 UTC 会让数字与财务口径差 8 小时且不报错。

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Repository 计数器仓储（必填）。
	Repository Repository
	// Location 是「今日」的时区（必填，装配层用 Asia/Shanghai）。
	Location *time.Location
	// Clock 可为 nil（回落 time.Now）。
	Clock func() time.Time
}

// Service 是仪表盘摘要的用例集。
type Service struct {
	repo  Repository
	loc   *time.Location
	clock func() time.Time
}

// NewService 构造用例集；Repository / Location 为 nil 即拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	switch {
	case deps.Repository == nil:
		return nil, missingDep("Repository 不能为 nil（否则八个计数器只能编造 0）")
	case deps.Location == nil:
		return nil, missingDep(
			"Location 不能为 nil（缺它会静默按 UTC 切「今日」，数字与财务口径差一个时区且不报错）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	return &Service{repo: deps.Repository, loc: deps.Location, clock: clock}, nil
}

// Clock 返回服务使用的时钟（测试用）。
func (s *Service) Clock() time.Time { return s.clock() }

// Summary 生成一次仪表盘摘要。
func (s *Service) Summary(ctx context.Context) (*Summary, error) {
	now := s.clock().In(s.loc)
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
	// dayEnd 是「明日 00:00」。传给它而不是 now：调用方若想按
	// `created_at < dayEnd` 切分，直接可用；而 `<= now` 的写法会在
	// 跨日瞬间漏掉最后一毫秒。
	dayEnd := dayStart.AddDate(0, 0, 1)

	// 传给仓储的边界统一转 UTC：驱动按 DSN 的 loc=UTC 解释时间参数，
	// 传本地时区进去会被当成 UTC 字面值（表现为整体偏移 8 小时）。
	counts, failures, err := s.repo.Snapshot(ctx, dayStart.UTC(), dayEnd.UTC())
	if err != nil {
		return nil, fmt.Errorf("dashboard: 读取仪表盘计数失败: %w", err)
	}

	degraded := make([]string, 0, len(failures))
	for field, cause := range failures {
		// 键来自适配器，是字段名常量（不是用户输入）：这里只做稳定排序。
		slog.WarnContext(ctx, "仪表盘计数器读取失败，已降级为 0",
			slog.String("field", field),
			slog.String("error", cause.Error()))
		degraded = append(degraded, field)
	}
	if len(failures) >= allCounterFields {
		// 全部失败：输出整页 0 会是一张「一切正常」的假仪表盘。
		// 只有这种情况是 500 —— 它意味着表全没了或权限全错。
		return nil, errs.New(errs.CodePLTInternal,
			"仪表盘全部计数器读取失败（数据库不可用或表结构缺失）")
	}
	sortStrings(degraded)

	return &Summary{
		GeneratedAt: s.clock().UTC(),
		Counts:      counts,
		Degraded:    degraded,
	}, nil
}

// allCounterFields 是计数器的字段总数（用于判断「全部失败」）。
//
// 与 `Counts` 的字段数一致；新增计数器时必须同步。
const allCounterFields = 8

// sortStrings 是一个不引入 sort 包依赖的小排序（稳定且原地）。
//
// 用插入排序而不是 sort.Strings：最多 8 个元素，插入排序更快且
// 没有额外分配。更重要的原因是**确定性**——`Degraded` 会进响应体，
// 顺序不稳定会让快照测试与前端 diff 反复失败。
func sortStrings(v []string) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}
