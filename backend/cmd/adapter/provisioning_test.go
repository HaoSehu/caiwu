package adapter

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"math"
	"testing"
	"time"

	"caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/provisioning"
)

// TestNewProvisioningRepoRejectsNil nil DB 必须构造失败，而不是等到第一次查询 panic。
func TestNewProvisioningRepoRejectsNil(t *testing.T) {
	if _, err := NewProvisioningRepo(nil); err == nil {
		t.Fatal("nil DB 应报错")
	}
}

// TestProvisioningInsertAttemptRejectsNil nil 尝试必须拒绝（不能落 panic 到 handler）。
func TestProvisioningInsertAttemptRejectsNil(t *testing.T) {
	r := &ProvisioningRepo{}
	if _, err := r.InsertAttempt(t.Context(), nil); err == nil {
		t.Fatal("nil 尝试应报错")
	}
}

// TestProvisioningUpsertConnectionSnapshotRejectsNil 同上。
func TestProvisioningUpsertConnectionSnapshotRejectsNil(t *testing.T) {
	r := &ProvisioningRepo{}
	if err := r.UpsertConnectionSnapshot(t.Context(), nil); err == nil {
		t.Fatal("nil 快照应报错")
	}
}

// TestProvisioningAttemptFromRowMapsNullable **核心**：可空列必须保持「NULL → nil」，
// 不得把 NULL 压成 0 —— 0 是非法的假引用（域模型 validateOptionalID 会拒绝），
// 且会让后续按 binding_id 关联永远查不到。
func TestProvisioningAttemptFromRowMapsNullable(t *testing.T) {
	attempted := time.Date(2026, 11, 17, 10, 0, 0, 123_000_000, time.UTC)
	row := &dbgen.ProvisioningServiceProvisionAttempt{
		ID:                       42,
		ServiceID:                sql.NullInt64{}, // NULL
		ServiceUpstreamBindingID: sql.NullInt64{Int64: 7, Valid: true},
		PluginID:                 sql.NullInt64{},
		ProviderKey:              sql.NullString{String: "mcloud", Valid: true},
		Action:                   "renew",
		AttemptStatus:            "failed",
		TraceID:                  sql.NullString{},
		RequestMetaJson:          rawPtr(`{"order_no":"O1"}`),
		ResponseMetaJson:         nil,
		ErrorCode:                sql.NullString{String: "renew_failed", Valid: true},
		ErrorMessage:             sql.NullString{String: "上游超时", Valid: true},
		AttemptedAt:              sql.NullTime{Time: attempted, Valid: true},
		CreatedAt:                sql.NullTime{},
		UpdatedAt:                sql.NullTime{},
	}

	got := provAttemptFromRow(row)

	if got.ID != 42 {
		t.Fatalf("ID = %d, want 42", got.ID)
	}
	if got.ServiceID != nil {
		t.Fatalf("ServiceID 应为 nil（NULL 不能变 0），实际 %d", *got.ServiceID)
	}
	if got.ServiceUpstreamBindingID == nil || *got.ServiceUpstreamBindingID != 7 {
		t.Fatalf("ServiceUpstreamBindingID = %v, want 7", got.ServiceUpstreamBindingID)
	}
	if got.PluginID != nil {
		t.Fatal("PluginID 应保持 nil")
	}
	if got.ProviderKey == nil || *got.ProviderKey != "mcloud" {
		t.Fatal("ProviderKey 搬运错误")
	}
	if got.Action != provisioning.ActionRenew || got.Action.Known() != true {
		t.Fatalf("Action = %q，应为 renew", got.Action)
	}
	if got.Status != provisioning.AttemptFailed || !got.Status.Retryable() {
		t.Fatalf("Status = %q，应为 failed 且可重试", got.Status)
	}
	if got.TraceID != nil {
		t.Fatal("TraceID NULL 应为 nil，不能变空串指针")
	}
	if got.ErrorCode == nil || *got.ErrorCode != "renew_failed" {
		t.Fatal("ErrorCode 搬运错误")
	}
	if got.AttemptedAt == nil || !got.AttemptedAt.Equal(attempted) {
		t.Fatalf("AttemptedAt = %v, want %v（不做时区换算）", got.AttemptedAt, attempted)
	}
	if got.CreatedAt != nil || got.UpdatedAt != nil {
		t.Fatal("NULL 时间必须保持 nil，不得伪造成零值时间")
	}
	if got.AttemptNo != 0 {
		t.Fatal("AttemptNo 不是库列，回读必须为 0")
	}
	if string(got.RequestMeta) != `{"order_no":"O1"}` {
		t.Fatalf("RequestMeta 被改写: %s", got.RequestMeta)
	}
	if got.ResponseMeta != nil {
		t.Fatal("空响应摘要应为 nil")
	}
}

// TestProvisioningConnectionSnapshotSecretIsRawBytes **核心**：secret_encrypted 必须
// 原样搬运——不得 trim、不得按文本处理、不得做任何编码转换；nil 与空串语义不同。
func TestProvisioningConnectionSnapshotSecretIsRawBytes(t *testing.T) {
	// 构造含前后空白、NUL 与 >127 字节的假信封：任何 trim/编码转换都会改变长度。
	secret := []byte("  cw1:v1:opaque\x00\xffbytes  ")
	row := &dbgen.ProvisioningServiceConnectionSnapshot{
		ID:             9,
		ServiceID:      3,
		ConnectionType: "default",
		Port:           sql.NullInt32{Int32: 22, Valid: true},
		ConnectionJson: rawPtr(`{"assigned_ips":["1.2.3.4"]}`),
		SecretEncrypted: sql.NullString{
			String: string(secret),
			Valid:  true,
		},
		HasSecretJson: rawPtr(`{"password":true}`),
	}

	got := provConnectionSnapshotFromRow(row)

	if !bytes.Equal(got.SecretEncrypted, secret) {
		t.Fatalf("密文被改写：len got=%d want=%d", len(got.SecretEncrypted), len(secret))
	}
	if !got.HasSecret() {
		t.Fatal("非空密文 HasSecret 应为 true")
	}
	if got.Port == nil || *got.Port != 22 {
		t.Fatalf("Port = %v, want 22", got.Port)
	}
	if got.IPAddress != nil {
		t.Fatal("IPAddress NULL 应为 nil")
	}

	// NULL 密文 → nil（尚未配置凭据），不是空切片。
	nullRow := &dbgen.ProvisioningServiceConnectionSnapshot{SecretEncrypted: sql.NullString{}}
	if s := provConnectionSnapshotFromRow(nullRow).SecretEncrypted; s != nil {
		t.Fatalf("NULL 密文应为 nil，实际 %#v", s)
	}
}

// TestProvisioningSecretRoundTrip 写入方向：nil 必须写 NULL（COALESCE 才会保留
// 库里已有密文），非 nil 必须逐字节写回。
func TestProvisioningSecretRoundTrip(t *testing.T) {
	if got := provSecretToDB(nil); got.Valid {
		t.Fatal("nil 密文必须写 NULL（否则 COALESCE 保护失效，凭据被清空）")
	}

	raw := []byte("cw1:v1:\x00\xff 尾 ")
	got := provSecretToDB(raw)
	if !got.Valid {
		t.Fatal("非 nil 密文必须写有效值")
	}
	if got.String != string(raw) {
		t.Fatal("写入方向改写了密文")
	}

	// 空串不是 nil：保持「有值但损坏」，交给 DB CHECK 拒绝，绝不在这里归一成 NULL。
	if empty := provSecretToDB([]byte{}); !empty.Valid || empty.String != "" {
		t.Fatal("空串应保持有效空串（不得归一成 NULL）")
	}
}

// TestProvisioningJSONHelpers 空 JSON 写 NULL、非空原样保留。// TestProvJSONToPtr 空 JSON 应写成 SQL NULL（MySQL JSON 列拒绝空串）。
func TestProvJSONToPtr(t *testing.T) {
	if jsonToPtr(nil) != nil {
		t.Fatal("nil 应转成 NULL")
	}
	if jsonToPtr(json.RawMessage{}) != nil {
		t.Fatal("空内容应转成 NULL（MySQL JSON 列拒绝空串）")
	}
	raw := json.RawMessage(`{"a":1}`)
	if got := jsonToPtr(raw); got == nil || string(*got) != `{"a":1}` {
		t.Fatalf("非空内容应原样保留，实际 %v", got)
	}
}

// TestProvisioningListRowOmitsMeta 列表行不含 request/response 摘要（查询有意不选）。
func TestProvisioningListRowOmitsMeta(t *testing.T) {
	row := &dbgen.ListAttemptsByServiceRow{
		ID:            5,
		ServiceID:     sql.NullInt64{Int64: 3, Valid: true},
		Action:        "provision",
		AttemptStatus: "success",
	}
	got := provAttemptFromListRow(row)
	if got.RequestMeta != nil || got.ResponseMeta != nil {
		t.Fatal("列表行不应带请求/响应摘要")
	}
	if got.Status.Succeeded() != true {
		t.Fatal("success 应被识别为成功终态")
	}
	if got.ServiceID == nil || *got.ServiceID != 3 {
		t.Fatal("ServiceID 搬运错误")
	}
}

// TestProvisioningUnknownValuesPassThrough **读路径必须原样接受未知值**：
// 未知 action/status 是历史事实，拒读会丢失证据链。
func TestProvisioningUnknownValuesPassThrough(t *testing.T) {
	row := &dbgen.ProvisioningServiceProvisionAttempt{
		ID:            11,
		Action:        "suspend",      // 二期新动作，尚未登记
		AttemptStatus: "half_applied", // 旧库未知状态
	}
	got := provAttemptFromRow(row)
	if got.Action.Known() {
		t.Fatal("suspend 尚未登记，Known 应为 false")
	}
	if string(got.Action) != "suspend" || string(got.Status) != "half_applied" {
		t.Fatal("未知值必须原样透传，不得被归零或映射成默认值")
	}
}

// TestProvisioningIDConversionRejectsOverflow **安全边界**：uint64 → int64 的参数
// 转换不能静默截断——截断后可能写/查到**另一个** ID 的行。超过上限必须报错；
// 回读路径的负值（非 UNSIGNED 值域）按「无归属」处理，不能回绕成巨大 ID。
func TestProvisioningIDConversionRejectsOverflow(t *testing.T) {
	if _, err := provUint64PtrToNull(nil); err != nil {
		t.Fatalf("nil 不应报错: %v", err)
	}
	ok := uint64(42)
	got, err := provUint64PtrToNull(&ok)
	if err != nil || !got.Valid || got.Int64 != 42 {
		t.Fatalf("正常 ID 转换错误: %+v, %v", got, err)
	}
	tooBig := uint64(math.MaxInt64) + 1
	if _, overflowErr := provUint64PtrToNull(&tooBig); overflowErr == nil {
		t.Fatal("超出 int64 上限的 ID 必须报错（否则会截断成另一个 ID）")
	}

	if p := provNullToUint64Ptr(sql.NullInt64{Int64: -1, Valid: true}); p != nil {
		t.Fatalf("负值不属于 UNSIGNED 列值域，应为 nil，实际 %d", *p)
	}

	// 端口：int32 上限之外必须报错，不能回绕。
	okPort := uint32(22)
	nullPort, err := provUint32PtrToNull(&okPort)
	if err != nil || !nullPort.Valid || nullPort.Int32 != 22 {
		t.Fatalf("正常端口转换错误: %+v, %v", nullPort, err)
	}
	badPort := uint32(math.MaxInt32) + 1
	if _, portErr := provUint32PtrToNull(&badPort); portErr == nil {
		t.Fatal("超出 int32 上限的端口必须报错")
	}
	if p := provNullInt32ToUint32Ptr(sql.NullInt32{Int32: -1, Valid: true}); p != nil {
		t.Fatalf("负端口应为 nil，实际 %d", *p)
	}
}

// TestProvisioningQueriesPrefersTxScope 事务作用域优先——与 finance 共用同一
// txScope 机制，保证同事务内的证据写入看到同一连接。
func TestProvisioningQueriesPrefersTxScope(t *testing.T) {
	// 不连库：只验证「选哪个 Queries」。零值 *sql.DB 不会发起连接。
	r := &ProvisioningRepo{db: &sql.DB{}, q: &dbgen.Queries{}}
	scopeQ := &dbgen.Queries{}
	ctx := withTxScope(t.Context(), &txScope{q: scopeQ})

	if q, err := r.queries(ctx); err != nil || q != scopeQ {
		t.Fatalf("事务内必须使用事务的 Queries（否则行锁/原子性失效），err=%v", err)
	}
	if q, err := r.queries(t.Context()); err != nil || q != r.q {
		t.Fatalf("无事务作用域时应回落到 DB 的 Queries，err=%v", err)
	}
}

// TestProvisioningZeroValueRepoErrors 零值适配器必须报错而不是 nil 解引用 panic
// （panic 在 handler 里会变成 500，伪装成服务端 bug）。
func TestProvisioningZeroValueRepoErrors(t *testing.T) {
	r := &ProvisioningRepo{}
	if _, err := r.queries(t.Context()); err == nil {
		t.Fatal("零值适配器应返回装配错误")
	}
}
