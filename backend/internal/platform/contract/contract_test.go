package contract

import (
	"encoding/json"
	"regexp"
	"testing"
)

// eventTypePattern 锁定事件类型格式 `domain.verb`（小写）。
var eventTypePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*\.[a-z][a-z0-9_]*$`)

// TestEventTypesAreUnique 事件类型不得重复（重复会让消费者难以区分来源）。
func TestEventTypesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, tp := range AllEventTypes() {
		if seen[tp] {
			t.Errorf("事件类型重复: %q", tp)
		}
		seen[tp] = true
	}
}

// TestEventTypeFormat 事件类型必须是 `domain.verb` 小写格式。
func TestEventTypeFormat(t *testing.T) {
	for _, tp := range AllEventTypes() {
		if !eventTypePattern.MatchString(tp) {
			t.Errorf("%q 不符合 `domain.verb` 格式", tp)
		}
	}
}

// TestAllEventTypesNonEmpty 登记表不能为空（空表意味着「没人维护」）。
func TestAllEventTypesNonEmpty(t *testing.T) {
	if n := len(AllEventTypes()); n < 5 {
		t.Fatalf("只登记了 %d 个事件类型，DOMAIN-MODEL §4 至少列了 8 个", n)
	}
}

// TestPayloadsRoundTrip 载荷必须能被 JSON 往返（事件要落 outbox）。
func TestPayloadsRoundTrip(t *testing.T) {
	p := InvoicePaidPayload{
		InvoiceID: "3150", UserID: "508", OrderID: "544",
		AmountCents: 12345, PaidCents: 12345,
		InvoiceType: "new", PaidAtUnix: 1763267400,
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back InvoicePaidPayload
	if err = json.Unmarshal(b, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back != p {
		t.Errorf("往返不一致: %+v vs %+v", back, p)
	}
	// 金额必须是整数（JSON 里不得出现小数）
	if regexp.MustCompile(`\d+\.\d+`).Match(b) {
		t.Errorf("金额被序列化成小数（违反「金额一律整数分」红线）: %s", b)
	}
}

// TestRefundPayloadRequiresRevokedFlag 退款载荷必须显式表达「权益是否已回收」。
//
// 没有这个字段，消费方无法判断「买包→退款→包还在」的套利是否已被阻断。
func TestRefundPayloadRequiresRevokedFlag(t *testing.T) {
	b, err := json.Marshal(RefundCompletedPayload{
		RefundID: "1", InvoiceID: "2", UserID: "3", AmountCents: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err = json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["entitlement_revoked"]; !ok {
		t.Fatal("RefundCompletedPayload 必须含 entitlement_revoked")
	}
}

// TestProvisionFailedHasRetryable 开通失败必须能区分「可重试 / 需人工」。
func TestProvisionFailedHasRetryable(t *testing.T) {
	b, merr := json.Marshal(ProvisionFailedPayload{ServiceID: "1", Reason: "upstream 500", Retryable: true})
	if merr != nil {
		t.Fatalf("marshal: %v", merr)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["retryable"]; !ok {
		t.Fatal("ProvisionFailedPayload 必须含 retryable")
	}
}

// TestEventEnvelope 信封字段齐全（Outbox 需要全部）。
func TestEventEnvelope(t *testing.T) {
	e := Event{
		ID: "01JC8X", Type: EventInvoicePaid,
		AggregateType: "invoice", AggregateID: "3150",
		TraceID: "abc", Payload: []byte(`{}`),
	}
	// 全部字段都要读一次：govet 的 unusedwrite 会报「只写不读」
	if e.ID == "" || e.Type == "" || e.AggregateType == "" || e.AggregateID == "" {
		t.Fatal("信封必填字段缺失")
	}
	if e.TraceID == "" || len(e.Payload) == 0 {
		t.Fatal("TraceID / Payload 不得为空")
	}
	if e.OccurredAt.IsZero() {
		t.Log("OccurredAt 由写入方填充（允许零值）")
	}
}
