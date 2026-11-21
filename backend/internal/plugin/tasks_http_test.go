package plugin

// 升级（POST .../upgrade）与扫描（POST .../scans）的 HTTP 层单测。
//
// 每个端点覆盖五类出口：成功（202）、401、403、404、500。
// 断言重心：
//   - 202 的响应体是契约 `BackgroundTask` 的逐字形状（含显式 null）；
//   - 身份只从 claims 取，且操作人必须能解析成正整数（否则 403）；
//   - 插件不存在先于任务创建（404 且不建任务）；
//   - 存储/装配故障归一为 500 且不回显内部原文。

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/background"
	"caiwu/reconstruction/internal/platform/errs"
)

const (
	testUpgradeSuffix = "/1/upgrade"
	testScansSuffix   = "/1/scans"
)

// decodeTaskEnvelope 解出 `{code,message,data: BackgroundTask}`。
//
// 用独立结构体而不是复用 background.TaskView：后者是编码侧类型，
// 拿它解码只能证明「自己和自己一致」，证明不了线上 JSON 的字段名。
// 这里逐字段声明契约名，字段名写错会直接红。
type taskEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		ID              string  `json:"id"`
		Kind            string  `json:"kind"`
		Status          string  `json:"status"`
		ProgressPercent *uint8  `json:"progress_percent"`
		Error           *string `json:"error"`
		CreatedAt       string  `json:"created_at"`
		FinishedAt      *string `json:"finished_at"`
	} `json:"data"`
}

// ── 扫描：成功 ──────────────────────────────────────────────────────────

// TestScanAcceptedReturnsBackgroundTask 202 + 契约形状的后台任务。
func TestScanAcceptedReturnsBackgroundTask(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "aliyun"}}, nil, newFakeTasks())

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var env taskEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析失败: %v\nbody=%s", err, rec.Body.String())
	}
	if env.Code != 0 || env.Message != "ok" {
		t.Fatalf("信封错误: %+v", env)
	}
	if env.Data.ID != "1" {
		t.Fatalf("任务 ID 应为十进制字符串，实际 %q", env.Data.ID)
	}
	if env.Data.Kind != string(background.KindPluginScan) {
		t.Fatalf("kind = %q，期望 %q", env.Data.Kind, background.KindPluginScan)
	}
	// 响应里的状态是**受理那一刻**的快照（Create 的返回值），
	// 真实环境里 worker 在请求返回之后才会推进它，所以这里必然是 pending。
	// 「执行后变成什么」由下面的持久化行断言，不由响应断言——
	// 把响应断言成 failed 会依赖调度时机，是脆弱测试。
	if env.Data.Status != string(background.StatusPending) {
		t.Fatalf("受理响应应为 pending，实际 %q", env.Data.Status)
	}
	if env.Data.ProgressPercent == nil {
		t.Fatal("progress_percent 必须存在（0 是合法值，不能靠 omitempty 省略）")
	}
	if env.Data.CreatedAt == "" {
		t.Fatal("created_at 必须存在")
	}
	// 未完成态的两个可空字段必须是 null（显式出现），不是缺字段。
	body := rec.Body.String()
	if !strings.Contains(body, `"finished_at":null`) {
		t.Fatalf("pending 的 finished_at 必须显式 null，实际 %s", body)
	}
	if !strings.Contains(body, `"error":null`) {
		t.Fatalf("pending 的 error 必须显式 null，实际 %s", body)
	}
	// 端点确实调度了执行体：持久化的那一行已进入 failed（同步调度）。
	if row := f.tasks.rows[1]; row == nil || row.Status != background.StatusFailed {
		t.Fatalf("受理后应调度执行体（桩失败），实际行 %+v", row)
	}
}

// TestScanAcceptedBodyContainsNoSecrets 响应体不得含 payload（域名/slug 之外）。
//
// 任务参数可能被前端顺手展示；本域 payload 只有标识，但这条用例是回归闸门：
// 将来若有人往 payload 里塞配置值或凭据，这里会红。
func TestScanAcceptedBodyContainsNoSecrets(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "aliyun"}},
		map[uint64]*Config{1: {PluginID: 1, Values: map[string]any{"api_key": "s3cret"}}},
		newFakeTasks())

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "s3cret") {
		t.Fatalf("响应体泄漏了配置值: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "payload") {
		t.Fatalf("响应体不应包含 payload 字段: %s", rec.Body.String())
	}
}

// ── 扫描：401 / 403 ────────────────────────────────────────────────────

// TestScanRequiresClaims 缺 claims → 401，且不创建任务。
func TestScanRequiresClaims(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 应 401，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != testProblemJSONType {
		t.Fatalf("错误应为 problem+json，实际 %q", ct)
	}
	if len(tasks.created) != 0 {
		t.Fatal("未认证请求不得创建任务")
	}
}

// TestScanRejectsClientToken 客户端令牌 → 403。
func TestScanRejectsClientToken(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "",
		&authz.Claims{Subject: "7", Type: authz.TypClient})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("client 令牌应 403，实际 %d", rec.Code)
	}
	if len(tasks.created) != 0 {
		t.Fatal("越权请求不得创建任务")
	}
}

// TestScanRejectsUnparsableSubject 主体不是数字 → 403（不回退成 0）。
func TestScanRejectsUnparsableSubject(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, tasks)

	for _, subject := range []string{"admin-x", "0", ""} {
		rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "",
			&authz.Claims{Subject: subject, Type: authz.TypAdmin})
		if rec.Code != http.StatusForbidden {
			t.Errorf("主体 %q 应 403，实际 %d", subject, rec.Code)
		}
	}
	if len(tasks.created) != 0 {
		t.Fatal("主体非法时不得创建任务（否则审计主体为 0）")
	}
}

// ── 扫描：404 ──────────────────────────────────────────────────────────

// TestScanPluginNotFound 插件不存在 → 404，且不创建任务。
func TestScanPluginNotFound(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, nil, nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTNotFound {
		t.Fatalf("错误码 = %q", p.Code)
	}
	if len(tasks.created) != 0 {
		t.Fatal("插件不存在时不得创建任务")
	}
}

// TestScanRejectsBadPathID 非法路径 ID → 422（在查库之前拒绝）。
func TestScanRejectsBadPathID(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, nil, nil, tasks)

	for _, id := range []string{"abc", "0", "-1"} {
		rec := f.do(t, http.MethodPost, testPluginsPath+"/"+id+"/scans", "", adminClaims())
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("ID=%q 应 422，实际 %d", id, rec.Code)
		}
	}
	if len(tasks.created) != 0 {
		t.Fatal("非法 ID 不得创建任务")
	}
}

// ── 扫描：500 ──────────────────────────────────────────────────────────

// TestScanInternalErrorOnRepoFailure 插件读取故障 → 500 且不回显原文。
func TestScanInternalErrorOnRepoFailure(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, newFakeTasks())
	f.repo.getErr = errRepoDown

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTInternal {
		t.Fatalf("错误码 = %q", p.Code)
	}
	if strings.Contains(rec.Body.String(), errRepoDown.Error()) {
		t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
	}
}

// TestScanInternalErrorOnTaskCreateFailure 任务创建故障 → 500。
func TestScanInternalErrorOnTaskCreateFailure(t *testing.T) {
	tasks := newFakeTasks()
	tasks.createErr = errRepoDown
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("任务创建失败应 500，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), errRepoDown.Error()) {
		t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
	}
}

// TestScanInternalErrorWhenTasksNotWired 未装配任务能力 → 500（不是 404/202）。
func TestScanInternalErrorWhenTasksNotWired(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil)

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("未装配 Tasks 应 500，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTInternal {
		t.Fatalf("错误码 = %q", p.Code)
	}
}

// TestScanIgnoresRequestBody 契约没有请求体，传了也不影响受理。
func TestScanIgnoresRequestBody(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, newFakeTasks())

	rec := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, `{"unexpected":true}`, adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("多余 body 应被忽略，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// ── 升级：成功 ──────────────────────────────────────────────────────────

// TestUpgradeAcceptedReturnsBackgroundTask 202 + 契约形状的后台任务。
func TestUpgradeAcceptedReturnsBackgroundTask(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, newFakeTasks())

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, adminClaims())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	var env taskEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析失败: %v\nbody=%s", err, rec.Body.String())
	}
	if env.Data.Kind != string(background.KindPluginUpgrade) {
		t.Fatalf("kind = %q，期望 %q", env.Data.Kind, background.KindPluginUpgrade)
	}
	// 响应是受理快照（pending）；执行体（桩）的结果落在持久化行上。
	if env.Data.Status != string(background.StatusPending) {
		t.Fatalf("受理响应应为 pending，实际 %q", env.Data.Status)
	}
	row := f.tasks.rows[1]
	if row == nil {
		t.Fatal("受理后应有任务行")
	}
	if row.Status != background.StatusFailed {
		t.Fatalf("执行体是桩，任务必须 failed，实际 %s", row.Status)
	}
	// 失败原因必须说明「清单真源未定义」——这是本批次唯一允许的失败理由。
	if !strings.Contains(row.Error, "清单真源") {
		t.Fatalf("error 应说明清单真源未定义，实际 %q", row.Error)
	}
}

// ── 升级：401 / 403 ────────────────────────────────────────────────────

// TestUpgradeRequiresClaims 缺 claims → 401，且不创建任务。
func TestUpgradeRequiresClaims(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 应 401，实际 %d", rec.Code)
	}
	if len(tasks.created) != 0 {
		t.Fatal("未认证请求不得创建任务")
	}
}

// TestUpgradeRejectsClientToken 客户端令牌 → 403。
func TestUpgradeRejectsClientToken(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, &authz.Claims{Subject: "7", Type: authz.TypClient})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("client 令牌应 403，实际 %d", rec.Code)
	}
	if len(tasks.created) != 0 {
		t.Fatal("越权请求不得创建任务")
	}
}

// ── 升级：404 ──────────────────────────────────────────────────────────

// TestUpgradePluginNotFound 插件不存在 → 404，且不创建任务。
func TestUpgradePluginNotFound(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, nil, nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, adminClaims())
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if len(tasks.created) != 0 {
		t.Fatal("插件不存在时不得创建任务")
	}
}

// ── 升级：422 ──────────────────────────────────────────────────────────

// TestUpgradeBodyValidation 请求体各种不合法形态 → 422，且不建任务。
func TestUpgradeBodyValidation(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, tasks)

	cases := []struct {
		name string
		body string
	}{
		{"空 body", ""},
		{"非法 JSON", `{`},
		{"缺 target_version", `{}`},
		{"null", `{"target_version":null}`},
		{"非字符串", `{"target_version":120}`},
		{"未知顶层字段", `{"target_version":"1.2.0","extra":1}`},
		{"多余 JSON", `{"target_version":"1.2.0"}{}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix, c.body, adminClaims())
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("状态码 = %d，期望 422（body=%s）", rec.Code, rec.Body.String())
			}
		})
	}
	if len(tasks.created) != 0 {
		t.Fatalf("非法请求不得创建任务，实际 %d 次", len(tasks.created))
	}
}

// TestUpgradeSameVersionRejected 目标版本与当前相同 → 422（不建一条必然失败的任务）。
func TestUpgradeSameVersionRejected(t *testing.T) {
	tasks := newFakeTasks()
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":" 1.0.0 "}`, adminClaims())
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); !strings.Contains(p.Detail, "相同") {
		t.Fatalf("detail 应说明版本相同，实际 %q", p.Detail)
	}
	if len(tasks.created) != 0 {
		t.Fatal("同版本不得创建任务")
	}
}

// ── 升级：500 ──────────────────────────────────────────────────────────

// TestUpgradeInternalErrorOnRepoFailure 插件读取故障 → 500。
func TestUpgradeInternalErrorOnRepoFailure(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, newFakeTasks())
	f.repo.getErr = errRepoDown

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), errRepoDown.Error()) {
		t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
	}
}

// TestUpgradeInternalErrorOnTaskCreateFailure 任务创建故障 → 500。
func TestUpgradeInternalErrorOnTaskCreateFailure(t *testing.T) {
	tasks := newFakeTasks()
	tasks.createErr = errors.New("db down: INSERT platform_background_tasks")
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}},
		nil, tasks)

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "platform_background_tasks") {
		t.Fatalf("响应体泄漏了内部错误原文: %s", rec.Body.String())
	}
}

// TestUpgradeInternalErrorWhenTasksNotWired 未装配任务能力 → 500。
func TestUpgradeInternalErrorWhenTasksNotWired(t *testing.T) {
	f := newFixture(t, []Plugin{{ID: 1, Domain: DomainMail, Slug: "smtp", Version: "1.0.0"}}, nil)

	rec := f.do(t, http.MethodPost, testPluginsPath+testUpgradeSuffix,
		`{"target_version":"1.2.0"}`, adminClaims())
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("未装配 Tasks 应 500，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// ── 幂等与不越权 ────────────────────────────────────────────────────────

// TestScanDedupesViaHTTP 连点两次拿到同一个任务 ID（仍是 202）。
func TestScanDedupesViaHTTP(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, newFakeTasks())
	// 关闭同步执行：模拟「第一条仍在执行中」的窗口。
	f.svc.dispatch = func(func()) {}

	first := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())
	second := f.do(t, http.MethodPost, testPluginsPath+testScansSuffix, "", adminClaims())

	var a, b taskEnvelope
	if err := json.Unmarshal(first.Body.Bytes(), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if first.Code != http.StatusAccepted || second.Code != http.StatusAccepted {
		t.Fatalf("两次都应 202，实际 %d / %d", first.Code, second.Code)
	}
	if a.Data.ID != b.Data.ID {
		t.Fatalf("去重失效：任务 %q 与 %q", a.Data.ID, b.Data.ID)
	}
}

// TestTaskEndpointsArePostOnly 两条端点只接受 POST（GET 应 405，不是 202）。
func TestTaskEndpointsArePostOnly(t *testing.T) {
	f := newTaskFixture(t, []Plugin{{ID: 1, Domain: DomainSMS, Slug: "a"}}, nil, newFakeTasks())

	for _, path := range []string{
		testPluginsPath + testScansSuffix,
		testPluginsPath + testUpgradeSuffix,
	} {
		rec := f.do(t, http.MethodGet, path, "", adminClaims())
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s 应 405，实际 %d", path, rec.Code)
		}
	}
}
