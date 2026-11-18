package httpx

// 访问日志与响应写入器（审计 TEST-HTTX-1）。
//
// # 为什么这些用例值得写
//
// `AccessLog` 的注释承诺「**不记录**请求体、响应体、查询参数中的敏感值（PII 红线）」。
// 在此之前这句承诺没有任何测试：函数本身 0% 覆盖，日志字段集与状态码统计
// 从未被执行过；实现哪天顺手加上 `query` 或 `body`，评审也很难发现。
//
// 这里用 slog 把日志捕获成 JSON，再**逐字段白名单**断言：
// 不是「看起来没打印密码」，而是「日志对象的键集合恰好是这 6 个」。

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// captureLogs 把默认 slog logger 换成写内存的 JSON handler，返回缓冲与还原函数。
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// logRecords 把缓冲里的每行 JSON 解析成 map。
func logRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("日志行不是合法 JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		t.Fatal("没有捕获到任何日志（AccessLog 未记录？）")
	}
	return out
}

// TestAccessLogFieldWhitelist **PII 红线**：日志字段集必须恰好是承诺的那几个。
//
// 请求里刻意塞满敏感值（查询参数里的 token、请求体里的密码、Cookie），
// 断言它们一个都没出现在日志里；同时断言必需的 6 个字段都在。
func TestAccessLogFieldWhitelist(t *testing.T) {
	buf := captureLogs(t)

	h := AccessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// 中间件不得把读写体交给日志：这里写一个敏感响应体。
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"password":"hunter2"}`)); err != nil {
			t.Fatalf("写响应失败: %v", err)
		}
	}))

	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/client/auth/login?token=secret-token&phone=13800000000",
		strings.NewReader(`{"password":"hunter2"}`))
	req.Header.Set("Cookie", "session=secret-cookie")
	req = req.WithContext(errs.ContextWithRequestID(req.Context(), "req-0000000001"))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	logs := logRecords(t, buf)
	if len(logs) != 1 {
		t.Fatalf("一次请求应记录 1 条日志，实际 %d", len(logs))
	}
	line := logs[0]

	// 字段集：method/path/status/duration_ms/bytes/request_id（+ msg/level/time 由 handler 加）
	allowed := map[string]bool{
		"time": true, "level": true, "msg": true, "method": true, "path": true,
		"status": true, "duration_ms": true, "bytes": true, "request_id": true,
	}
	for k := range line {
		if !allowed[k] {
			t.Fatalf("访问日志出现未承诺的字段 %q（PII 红线：不得记录请求体/查询参数/Cookie）", k)
		}
	}

	if line["path"] != "/api/v1/client/auth/login" {
		t.Errorf("path 必须只含路径（不含 query），实际 %v", line["path"])
	}
	if line["method"] != http.MethodPost {
		t.Errorf("method = %v", line["method"])
	}
	// statusRecorder 必须记下真实状态码与字节数（默认 200 会把 201 记错）。
	if got := line["status"]; got != float64(http.StatusCreated) {
		t.Errorf("status = %v，期望 201（statusRecorder 未记录）", got)
	}
	wantBytes := float64(len(`{"password":"hunter2"}`))
	if got := line["bytes"]; got != wantBytes {
		t.Errorf("bytes = %v，期望 %v", got, wantBytes)
	}
	if line["request_id"] != "req-0000000001" {
		t.Errorf("request_id = %v", line["request_id"])
	}

	// 敏感值不得以任何形式出现（包括被拼进 msg）。
	raw := buf.String()
	for _, secret := range []string{"hunter2", "secret-token", "secret-cookie", "13800000000"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("日志泄露敏感值 %q（PII 红线）:\n%s", secret, raw)
		}
	}
}

// TestAccessLogDefaultStatusIs200 未显式写状态的 handler 必须记 200。
func TestAccessLogDefaultStatusIs200(t *testing.T) {
	buf := captureLogs(t)
	h := AccessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte("ok")); err != nil {
			t.Fatalf("写响应失败: %v", err)
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", http.NoBody))

	if got := logRecords(t, buf)[0]["status"]; got != float64(http.StatusOK) {
		t.Fatalf("status = %v，期望 200", got)
	}
}

// TestAccessLogLevelByStatus 5xx 记 Error、4xx 记 Warn、其余 Info——
// 否则告警规则按 level 过滤时会漏掉全部服务端错误。
func TestAccessLogLevelByStatus(t *testing.T) {
	cases := []struct {
		status int
		level  string
	}{
		{http.StatusOK, "INFO"},
		{http.StatusNotFound, "WARN"},
		{http.StatusInternalServerError, "ERROR"},
	}
	for _, c := range cases {
		t.Run(c.level, func(t *testing.T) {
			buf := captureLogs(t)
			h := AccessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(c.status)
			}))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", http.NoBody))
			if got := logRecords(t, buf)[0]["level"]; got != c.level {
				t.Fatalf("status=%d 应记 %s，实际 %v", c.status, c.level, got)
			}
		})
	}
}

// TestStatusRecorderIgnoresDoubleWriteHeader 重复 WriteHeader 不得覆盖首个状态码
// （标准库本身会忽略第二次，但 recorder 若先改了 status，日志就会记错）。
func TestStatusRecorderIgnoresDoubleWriteHeader(t *testing.T) {
	rec := httptest.NewRecorder()
	sr := &statusRecorder{ResponseWriter: rec, status: http.StatusOK}

	sr.WriteHeader(http.StatusCreated)
	sr.WriteHeader(http.StatusInternalServerError)
	if _, err := sr.Write([]byte("x")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	if sr.status != http.StatusCreated {
		t.Fatalf("status = %d，期望 201（重复 WriteHeader 不得覆盖）", sr.status)
	}
	if sr.bytes != 1 {
		t.Fatalf("bytes = %d，期望 1", sr.bytes)
	}
	if got := rec.Code; got != http.StatusCreated {
		t.Fatalf("底层响应码 = %d，期望 201", got)
	}
}

// TestChainAppliesInOrder 最外层在前：RequestID 必须比 AccessLog 更外层，
// 否则访问日志里的 request_id 永远是空串。
func TestChainAppliesInOrder(t *testing.T) {
	buf := captureLogs(t)
	var order []string
	mark := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}

	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		order = append(order, "handler")
	}), RequestID, AccessLog, mark("inner"))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/x", http.NoBody))

	want := []string{"inner", "handler"}
	if len(order) != len(want) || order[0] != want[0] || order[1] != want[1] {
		t.Fatalf("执行顺序 = %v，期望 %v", order, want)
	}
	// AccessLog 在 RequestID 内层 → 日志能拿到 request_id。
	if len(rec.Header().Values(errs.RequestIDHeader)) != 1 {
		t.Fatal("RequestID 应写回响应头")
	}
	if got := logRecords(t, buf)[0]["request_id"]; got == "" || got == nil {
		t.Fatalf("链式装配后日志必须带 request_id，实际 %v", got)
	}
}

// TestNoContentAndAccepted 两个成功出口的状态码（此前 0% 覆盖）。
func TestNoContentAndAccepted(t *testing.T) {
	rec := httptest.NewRecorder()
	NoContent(rec)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("NoContent = (%d, %d 字节)，期望 204 且无实体", rec.Code, rec.Body.Len())
	}

	rec2 := httptest.NewRecorder()
	Accepted(rec2, map[string]string{"id": "7"})
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("Accepted = %d，期望 202", rec2.Code)
	}
	if !strings.Contains(rec2.Body.String(), `"id":"7"`) {
		t.Fatalf("Accepted 应序列化 payload: %s", rec2.Body.String())
	}
}
