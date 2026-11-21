package services

// 三个只读端点的用例：连接信息（clientGetServiceConnection）、
// 监控指标（clientGetServiceMetrics）、模块状态（clientGetServiceModuleStatus）。
//
// # 共同的数据来源与共同的风险
//
// 三者的真源都是 provisioning 域的**上游原样快照**：
//
//	provisioning_service_connection_snapshots  connection_json / secret_encrypted
//	provisioning_service_runtime_snapshots     metrics_json / status_key / status_text
//
// 这些 JSON 的结构由上游插件决定，库里**没有任何约束**。因此本文件的核心
// 工作不是「读出来」，而是「按契约裁剪出一个确定的形状」：
//
//  1. 连接信息：只投影 5 个非密文字段。`secret_encrypted` / `has_secret_json`
//     里的键名可以进 `HasPassword` 布尔，密文本身**任何形式**都不出域。
//     上游快照里的 `password` / `passwd` / `root_password` 等键一律不读。
//  2. 监控指标：契约要求 `{metric, unit, points[{ts, value}]}` 且 value 是
//     千分之一整数缩放。`metrics_json` 的键名与单位都不固定，因此本文件
//     定义**内部 schema**（见 metricSnapshot），由 adapter 按它解码——
//     而不是让每个调用方自己猜 JSON 形状。
//  3. 模块状态：`status_key` 是上游自定义字符串（非枚举）。映射表写在这里并
//     单测，未知值一律 `unknown`（fail-closed），不做「看起来像 ok 就 ok」
//     的猜测。
//
// # 无快照不是错误
//
// 新开通的服务在第一次上游同步前就没有快照。三个端点一律返回「空结构 +
// 可解释的默认值」，绝不 404/500：那会让用户以为服务丢了。

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 连接信息 ───────────────────────────────────────────────────────────

// ConnectionUseCase 读服务连接信息。
type ConnectionUseCase struct {
	services ServiceRepository
	runtime  RuntimeReader
}

// NewConnectionUseCase 构造。
//
// `runtime` **必填**：本用例的全部价值就是读上游快照；注入 nil 后它只能
// 永远返回空结构，那等于把「接线漏了」伪装成「这个服务没有连接信息」。
func NewConnectionUseCase(services ServiceRepository, runtime RuntimeReader) (*ConnectionUseCase, error) {
	switch {
	case services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case runtime == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RuntimeReader 不能为 nil（连接信息无数据源）")
	}
	return &ConnectionUseCase{services: services, runtime: runtime}, nil
}

// Connection 返回服务连接信息。
//
// 返回值**恒非 nil**：无快照时是一个除 `HasPassword=false` 外全空的视图，
// 与「有快照但上游没给 IP」形状一致——两者对前端的意义相同：暂时没有可用的
// 直连信息，请稍后刷新。
func (u *ConnectionUseCase) Connection(ctx context.Context, serviceID, userID uint64) (*ConnectionInfo, error) {
	if _, err := loadOwn(ctx, u.services, serviceID, userID); err != nil {
		return nil, err
	}
	info, err := u.runtime.ReadConnection(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取连接快照失败: %w", err)
	}
	if info == nil {
		return &ConnectionInfo{}, nil
	}
	// 再兜一层：即使实现方多填了字段，也不把空串当成「有值」。
	// 空串 IP/用户名在界面上渲染成 `:` 或空白，比 null 更难排查。
	return &ConnectionInfo{
		PublicIP:    nonEmpty(info.PublicIP),
		PrivateIP:   nonEmpty(info.PrivateIP),
		SSHPort:     validPort(info.SSHPort),
		Username:    nonEmpty(info.Username),
		HasPassword: info.HasPassword,
	}, nil
}

// nonEmpty 把空串指针归一为 nil。
func nonEmpty(s *string) *string {
	if s == nil {
		return nil
	}
	if strings.TrimSpace(*s) == "" {
		return nil
	}
	v := strings.TrimSpace(*s)
	return &v
}

// validPort 过滤非法端口（0 与 > 65535 都视为「未知」）。
//
// 不报错：端口是从上游抄来的，出错不是调用方的责任；报错只会让整个
// 连接信息页挂掉，而用户本可以用 IP 自行连接。
func validPort(p *uint32) *uint32 {
	if p == nil || *p == 0 || *p > 65535 {
		return nil
	}
	v := *p
	return &v
}

// ── 监控指标 ───────────────────────────────────────────────────────────

// 契约支持的指标名（spec 的 enum）。非闭环：上游可以有更多指标，
// 但**端点参数**只接受这五个，其余一律 422。
const (
	MetricCPU        = "cpu"
	MetricMemory     = "memory"
	MetricDisk       = "disk"
	MetricNetworkIn  = "network_in"
	MetricNetworkOut = "network_out"
)

// 契约支持的采样区间（spec 的 enum）。
const (
	Range1h  = "1h"
	Range6h  = "6h"
	Range24h = "24h"
	Range7d  = "7d"
	Range30d = "30d"
)

// minStepSeconds 是采样粒度下限（spec: minimum 60）。
const minStepSeconds int32 = 60

// MetricPoint 是一个采样点。
//
// `Value` 是**千分之一整数缩放**（milli-unit）：契约明确要求避免浮点。
// 上游若给的是浮点（如 12.5%），adapter 必须自己乘 1000 再转整数，
// 本域不接受 float 入参。
type MetricPoint struct {
	TS    time.Time
	Value int64
}

// MetricSeries 是一条指标的时序。
type MetricSeries struct {
	Metric string
	Unit   string
	Points []MetricPoint
}

// MetricQuery 是监控指标查询参数。
type MetricQuery struct {
	ServiceID uint64
	UserID    uint64
	Metric    string
	Range     string
	StepSec   *int32
}

// MetricsUseCase 读监控指标。
type MetricsUseCase struct {
	services ServiceRepository
	runtime  RuntimeReader
	clock    Clock
}

// NewMetricsUseCase 构造。
func NewMetricsUseCase(services ServiceRepository, runtime RuntimeReader, clock Clock) (*MetricsUseCase, error) {
	switch {
	case services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case runtime == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RuntimeReader 不能为 nil（指标无数据源）")
	}
	if clock == nil {
		clock = time.Now
	}
	return &MetricsUseCase{services: services, runtime: runtime, clock: clock}, nil
}

// Query 返回一条指标序列。
//
// 无快照时返回**空序列但形状完整**（metric/unit 有值、points 为空数组）：
// 前端画图需要知道「这条线叫什么、单位是什么」，返回 nil 会让它连图例都画不出。
func (u *MetricsUseCase) Query(ctx context.Context, q *MetricQuery) (*MetricSeries, error) {
	if q == nil {
		return nil, errs.New(errs.CodePLTValidationFailed, "查询入参不能为 nil")
	}
	if _, err := loadOwn(ctx, u.services, q.ServiceID, q.UserID); err != nil {
		return nil, err
	}

	metric := strings.TrimSpace(q.Metric)
	if !validMetric(metric) {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"metric 非法：%q（只允许 cpu / memory / disk / network_in / network_out）", q.Metric).
			WithFields(errs.FieldError{
				Field:   "metric",
				Message: "只允许 cpu / memory / disk / network_in / network_out",
			})
	}

	rng := strings.TrimSpace(q.Range)
	if rng == "" {
		rng = Range24h
	}
	window, ok := rangeWindow(rng)
	if !ok {
		return nil, errs.Newf(errs.CodePLTValidationFailed,
			"range 非法：%q（只允许 1h / 6h / 24h / 7d / 30d）", q.Range).
			WithFields(errs.FieldError{Field: "range", Message: "只允许 1h / 6h / 24h / 7d / 30d"})
	}
	if q.StepSec != nil {
		if err := validateStep(*q.StepSec, window); err != nil {
			return nil, err
		}
	}

	series := &MetricSeries{Metric: metric, Unit: unitFor(metric), Points: []MetricPoint{}}

	info, err := u.runtime.ReadRuntime(ctx, q.ServiceID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取运行态快照失败: %w", err)
	}
	if info == nil || len(info.MetricsJSON) == 0 {
		return series, nil
	}

	snap, err := decodeMetricSnapshot(info.MetricsJSON)
	if err != nil {
		// 快照结构坏了不是调用方的错，也不是「没有指标」：按 500 暴露，
		// 否则运营永远不知道上游同步写进了什么形状。
		return nil, errs.Newf(errs.CodePLTInternal,
			"服务 %d 的指标快照无法解析: %v", q.ServiceID, err)
	}

	points := snap.pointsFor(metric)
	if len(points) == 0 {
		return series, nil
	}

	now := u.clock().UTC()
	from := now.Add(-window)
	step := defaultStep(window)
	if q.StepSec != nil {
		step = time.Duration(*q.StepSec) * time.Second
	}

	// 时间窗裁剪 + 降采样都在这里做：**先裁剪后抽样**，
	// 否则一个 30 天窗口里的十万个点会先全部走一遍降采样，白烧 CPU。
	out := make([]MetricPoint, 0, len(points))
	for _, p := range points {
		if p.TS.Before(from) || p.TS.After(now) {
			continue
		}
		out = append(out, p)
	}
	out = downsample(out, step)
	// 上游给的点顺序不保证（有的插件按 DESC 返回）。统一升序，
	// 前端画折线不依赖顺序，但「时间倒着走」会让导出的 CSV 无法直接对账。
	sort.Slice(out, func(i, j int) bool { return out[i].TS.Before(out[j].TS) })
	series.Points = out
	return series, nil
}

// validMetric 报告指标名是否在契约枚举内。
func validMetric(m string) bool {
	switch m {
	case MetricCPU, MetricMemory, MetricDisk, MetricNetworkIn, MetricNetworkOut:
		return true
	default:
		return false
	}
}

// rangeWindow 把区间名转成时长。
func rangeWindow(rng string) (time.Duration, bool) {
	switch rng {
	case Range1h:
		return time.Hour, true
	case Range6h:
		return 6 * time.Hour, true
	case Range24h:
		return 24 * time.Hour, true
	case Range7d:
		return 7 * 24 * time.Hour, true
	case Range30d:
		return 30 * 24 * time.Hour, true
	default:
		return 0, false
	}
}

// validateStep 校验采样粒度（spec: >= 60 秒且不超过区间的 1/10）。
//
// 「不超过 1/10」是契约明文。超过时报 422 而不是静默夹到上限：
// 调用方以为拿到了 300 个点，实际只有 10 个，那种差异必须在参数层暴露。
func validateStep(step int32, window time.Duration) error {
	if step < minStepSeconds {
		return errs.Newf(errs.CodePLTValidationFailed,
			"step 不能小于 %d 秒（当前 %d）", minStepSeconds, step).
			WithFields(errs.FieldError{
				Field:   "step",
				Message: fmt.Sprintf("不能小于 %d", minStepSeconds),
			})
	}
	maxStep := int64(window / time.Second / 10)
	if maxStep < int64(minStepSeconds) {
		maxStep = int64(minStepSeconds)
	}
	if int64(step) > maxStep {
		return errs.Newf(errs.CodePLTValidationFailed,
			"step 不能超过区间长度的 1/10（当前上限 %d 秒）", maxStep).
			WithFields(errs.FieldError{
				Field:   "step",
				Message: fmt.Sprintf("不能超过 %d 秒", maxStep),
			})
	}
	return nil
}

// defaultStep 是未指定 step 时的采样粒度。
//
// 目标约 200 个点：足够画出趋势，又不会让 30 天窗口产生一万个点。
func defaultStep(window time.Duration) time.Duration {
	const targetPoints = 200
	step := window / targetPoints
	// 对齐到整分钟：非整分钟的采样点在图上肉眼不可辨，却让缓存键与
	// 导出文件名多出一堆无意义的秒数。
	if step < time.Minute {
		step = time.Minute
	}
	return step.Round(time.Minute)
}

// downsample 按 step 抽稀：每个 step 桶保留**最后一个**点。
//
// 为什么保留最后一个而不是平均：桶内平均需要把「上游没给值」与「值为 0」
// 混在一起算，而零值在 CPU/网络指标里是常见真实值。取最后一个点的语义是
// 「该桶结束时的瞬时值」，不需要额外假设。
func downsample(points []MetricPoint, step time.Duration) []MetricPoint {
	if step <= 0 || len(points) == 0 {
		return points
	}
	out := make([]MetricPoint, 0, len(points))
	var bucket int64 = math.MinInt64
	for _, p := range points {
		key := p.TS.UnixNano() / int64(step)
		if key != bucket {
			bucket = key
			out = append(out, p)
			continue
		}
		out[len(out)-1] = p
	}
	return out
}

// 单位常量（goconst：这些字符串在多处出现，集中成常量避免拼错）。
const (
	unitPercent = "percent"
	unitKBps    = "kbps"
)

// 上游状态键常量（同样因多处出现而提取）。
const (
	statusKeyRunning = "running"
)

// unitFor 返回指标的单位（供前端显示）。
//
// 单位是**展示用**的：契约里 unit 是 string 而非 enum，上游也可能给别的。
// 这里给出一份稳定的默认值，比让前端按 metric 硬编码要好。
func unitFor(metric string) string {
	switch metric {
	case MetricCPU, MetricMemory, MetricDisk:
		return unitPercent
	case MetricNetworkIn, MetricNetworkOut:
		return unitKBps
	default:
		return ""
	}
}

// metricSnapshot 是**内部 schema**：`provisioning_service_runtime_snapshots.metrics_json`
// 在本域内的解码形状。
//
// 为什么要定义它：库注释明确说「三份 JSON 结构由上游决定，本层不校验」。
// 不定义 schema 就只能「形状未知的空实现」。这份结构由 adapter 在写快照时
// 按它归一（上游插件差异在 adapter 内消化），读路径因此可以依赖它。
//
// 形状（全部字段可选，缺失即无点）：
//
//	{"series":{"cpu":[{"ts":"2026-11-21T10:00:00Z","value":12500}, ...]}}
//
// `value` 必须是**已按 1000 倍缩放的整数**。出现小数时解码失败——那说明
// adapter 漏了缩放，静默取整会让 12.5% 变成 12%。
type metricSnapshot struct {
	Series map[string][]metricSnapshotPoint `json:"series"`
}

// metricSnapshotPoint 是一个原始采样点。
type metricSnapshotPoint struct {
	TS    json.RawMessage `json:"ts"`
	Value json.RawMessage `json:"value"`
}

// decodeMetricSnapshot 解码内部 schema。
func decodeMetricSnapshot(raw json.RawMessage) (*metricSnapshot, error) {
	var s metricSnapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	if s.Series == nil {
		s.Series = map[string][]metricSnapshotPoint{}
	}
	return &s, nil
}

// pointsFor 取出某个指标的采样点，并逐个解析时间与整数值。
//
// 单点解析失败**跳过该点**而不是整体报错：一条坏点不该让整张图消失，
// 而连续坏点会在图上表现为断线，运营能立刻看出上游数据有问题。
func (s *metricSnapshot) pointsFor(metric string) []MetricPoint {
	raw := s.Series[metric]
	if len(raw) == 0 {
		return nil
	}
	out := make([]MetricPoint, 0, len(raw))
	for _, p := range raw {
		ts, ok := parseSnapshotTime(p.TS)
		if !ok {
			continue
		}
		val, ok := parseSnapshotValue(p.Value)
		if !ok {
			continue
		}
		out = append(out, MetricPoint{TS: ts, Value: val})
	}
	return out
}

// parseSnapshotTime 解析 RFC 3339 时间戳（也接受 Unix 秒整数）。
func parseSnapshotTime(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		t, perr := time.Parse(time.RFC3339, s)
		if perr != nil {
			return time.Time{}, false
		}
		return t.UTC(), true
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		// 13 位以上按毫秒解释：Unix 秒在 2286 年前都是 10 位，
		// 11 位以上的数只可能是毫秒/微秒。这里按毫秒处理（最常见）。
		if n > 1e11 {
			return time.UnixMilli(n).UTC(), true
		}
		return time.Unix(n, 0).UTC(), true
	}
	return time.Time{}, false
}

// parseSnapshotValue 解析整数值。
//
// **拒绝小数**：契约要求 value 是 milli-unit 整数，出现小数说明上游口径
// 没被 adapter 归一。静默取整会让 12.5% 显示成 12%，属于无提示的数据失真。
func parseSnapshotValue(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	return 0, false
}

// ── 模块状态 ───────────────────────────────────────────────────────────

// 模块状态的闭集（spec 的 ServiceModuleStatus.state）。
const (
	ModuleOK       = "ok"
	ModuleDegraded = "degraded"
	ModuleDown     = "down"
	ModuleUnknown  = "unknown"
)

// ModuleStatus 是一个模块的状态。
type ModuleStatus struct {
	Code   string
	Name   string
	State  string
	Detail *string
}

// ModuleStatusUseCase 读服务的模块状态。
type ModuleStatusUseCase struct {
	services ServiceRepository
	runtime  RuntimeReader
}

// NewModuleStatusUseCase 构造。
func NewModuleStatusUseCase(services ServiceRepository, runtime RuntimeReader) (*ModuleStatusUseCase, error) {
	switch {
	case services == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: ServiceRepository 不能为 nil")
	case runtime == nil:
		return nil, errs.New(errs.CodePLTInternal, "services: RuntimeReader 不能为 nil（模块状态无数据源）")
	}
	return &ModuleStatusUseCase{services: services, runtime: runtime}, nil
}

// List 返回模块状态列表。
//
// 返回**恒非 nil 的数组**：无快照时给一条 `{code:"runtime", state:"unknown"}`，
// 让前端能画出「暂未知」而不是空白区。空数组与「没有模块」不可区分，
// 而后者在本系统里不存在（每个服务都有运行态）。
func (u *ModuleStatusUseCase) List(ctx context.Context, serviceID, userID uint64) ([]ModuleStatus, error) {
	if _, err := loadOwn(ctx, u.services, serviceID, userID); err != nil {
		return nil, err
	}

	info, err := u.runtime.ReadRuntime(ctx, serviceID)
	if err != nil {
		return nil, fmt.Errorf("services: 读取运行态快照失败: %w", err)
	}
	if info == nil {
		return []ModuleStatus{{
			Code:  "runtime",
			Name:  "运行状态",
			State: ModuleUnknown,
		}}, nil
	}

	state := MapModuleState(info.StatusKey)
	detail := nonEmpty(info.StatusText)
	return []ModuleStatus{{
		Code:   "runtime",
		Name:   "运行状态",
		State:  state,
		Detail: detail,
	}}, nil
}

// MapModuleState 把上游状态键映射到契约的 state 枚举。
//
// **fail-closed**：未列出的键一律 `unknown`，不做「包含 running 子串就算 ok」
// 这类模糊匹配——上游键的拼写不受本系统控制，模糊匹配会把
// `not_running` / `pending_restart` 判成正常运行，那是最危险的方向。
//
// 大小写与前后空白统一归一后再比对：上游同一状态有 running/Running/RUNNING
// 三种写法（见 catalog 的 mapPowerState 注释，同一批插件同一套毛病）。
func MapModuleState(key *string) string {
	if key == nil {
		return ModuleUnknown
	}
	switch strings.ToLower(strings.TrimSpace(*key)) {
	case statusKeyRunning, "active", "on", "ok", "healthy", "up":
		return ModuleOK
	case "degraded", "warning", "unstable", "partial":
		return ModuleDegraded
	case "stopped", "suspended", "off", "shutdown", "down", "error", "failed", "offline":
		return ModuleDown
	default:
		return ModuleUnknown
	}
}

// loadOwn 是三个只读用例共用的「读 + 归属校验」。
//
// 抽成包级函数而不是给每个 UseCase 加方法：三者都只持有一个
// ServiceRepository，重复实现只会让「越权返回 404」这条规则出现三个版本。
func loadOwn(ctx context.Context, repo ServiceRepository, serviceID, userID uint64) (*Service, error) {
	if serviceID == 0 {
		return nil, errs.New(errs.CodePLTValidationFailed, "服务 ID 不能为 0").
			WithFields(errs.FieldError{Field: "id", Message: "必须是正整数"})
	}
	if userID == 0 {
		return nil, errs.New(errs.CodePLTInternal, "services: 当前用户 ID 为 0（claims 解析缺失）")
	}
	svc, err := repo.Get(ctx, serviceID)
	if err != nil {
		return nil, err
	}
	if svc == nil {
		return nil, ErrServiceNotFound
	}
	if svc.UserID != userID {
		return nil, ErrNotOwned
	}
	if err := svc.Validate(); err != nil {
		return nil, err
	}
	return svc, nil
}
