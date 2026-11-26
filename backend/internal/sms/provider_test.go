package sms

// 第五批（上游提审网关 4 条端点）的领域层与 HTTP 层单测。
//
// # 四类覆盖（任务要求：成功 / 401 / 403 / 越权404 / 仓储故障500）
//
//	成功     TestSubmitSignatureSuccess / TestSubmitTemplateSuccess /
//	         TestSyncSignatureAppliesUpstreamApproval /
//	         TestSyncTemplateAppliesUpstreamRejection …
//	401      TestProviderRequiresIdentity
//	403      TestProviderRejectsWrongTokenType
//	404 同形 TestProviderCrossTenantIs404（他人资源与不存在返回同一个体）
//	500      TestProviderStateStoreFailureIs500 / TestProviderHalfConfiguredIs500
//
// 外加本批**专属**的一类：
//
//	未接入   TestSubmitWithoutProviderIs422（显式拒绝桩的拒绝行为必须被测）
//
// # 为什么「未接入 = 422」是本文件最重要的一条
//
// 上游客户端缺失时返回 202 会让租户以为签名已提审，实际什么都没发生：
// 几天后问「为什么还在审核中」，才发现平台根本没送出去。这个 bug 在
// 任何日志里都不会出现（接口「成功」了），只会以「客户投诉」的形式到达。
// 所以桩的拒绝行为、以及「未接入时本地零写入」，都必须由测试钉死。
//
// # 桩与真实驱动的边界
//
// `memProviderClient` 是驱动契约的内存实现，用于验证**领域决策**（状态如何
// 落库、上游驳回如何映射本地）。它不验证任何 HTTP / 协议细节——真实驱动的
// 测试属于驱动实现所在批次（当前没有真实实现）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 替身
// ─────────────────────────────────────────────────────────────

// memProviderClient 是 SmsProviderClient 的内存替身。
//
// 每个方法都能单独置错：这样才能区分「提交失败」与「拉列表失败」两条路径
// （它们的对外状态码相同，但本地写入行为不同：前者零写入，后者也零写入，
// 而前者必须先完成状态机校验）。
type memProviderClient struct {
	key string
	// submitSig / submitSigErr 控制 SubmitSignature。
	submitSig    *ProviderSignature
	submitSigErr error
	// fetchSigs / fetchSigErr 控制 FetchSignatures。
	fetchSigs   []ProviderSignature
	fetchSigErr error
	// submitTpl / submitTplErr 控制 SubmitTemplate。
	submitTpl    *ProviderTemplate
	submitTplErr error
	// fetchTpls / fetchTplErr 控制 FetchTemplates。
	fetchTpls   []ProviderTemplate
	fetchTplErr error
	// gotSubmitSigReq / gotSubmitTplReq 记录最近一次提交的入参（断言用）。
	gotSubmitSigReq ProviderSignatureRequest
	gotSubmitTplReq ProviderTemplateRequest
	// submitSigCalls / fetchSigCalls 记录调用次数。
	submitSigCalls int
	fetchSigCalls  int
	submitTplCalls int
	fetchTplCalls  int
}

func newMemProviderClient() *memProviderClient {
	return &memProviderClient{key: "mcloud"}
}

func (m *memProviderClient) ProviderKey() string { return m.key }

func (m *memProviderClient) SubmitSignature(
	_ context.Context, req ProviderSignatureRequest,
) (*ProviderSignature, error) {
	m.submitSigCalls++
	m.gotSubmitSigReq = req
	if m.submitSigErr != nil {
		return nil, m.submitSigErr
	}
	if m.submitSig != nil {
		cp := *m.submitSig
		return &cp, nil
	}
	return &ProviderSignature{
		RemoteID: "remote-sig-1", Name: req.Name,
		Status: ProviderStatusPending, StatusText: "审核中",
	}, nil
}

func (m *memProviderClient) FetchSignatures(context.Context) ([]ProviderSignature, error) {
	m.fetchSigCalls++
	if m.fetchSigErr != nil {
		return nil, m.fetchSigErr
	}
	out := make([]ProviderSignature, len(m.fetchSigs))
	copy(out, m.fetchSigs)
	return out, nil
}

func (m *memProviderClient) SubmitTemplate(
	_ context.Context, req ProviderTemplateRequest,
) (*ProviderTemplate, error) {
	m.submitTplCalls++
	m.gotSubmitTplReq = req
	if m.submitTplErr != nil {
		return nil, m.submitTplErr
	}
	if m.submitTpl != nil {
		cp := *m.submitTpl
		return &cp, nil
	}
	return &ProviderTemplate{
		RemoteID: "remote-tpl-1", Name: req.Name,
		Status: ProviderStatusPending, StatusText: "审核中",
	}, nil
}

func (m *memProviderClient) FetchTemplates(context.Context) ([]ProviderTemplate, error) {
	m.fetchTplCalls++
	if m.fetchTplErr != nil {
		return nil, m.fetchTplErr
	}
	out := make([]ProviderTemplate, len(m.fetchTpls))
	copy(out, m.fetchTpls)
	return out, nil
}

// memProviderStates 是 ProviderStateRepository 的内存替身。
//
// 与 fixture 的 `sigs` / `tpls` **联动**：读取时从写仓储的行里取基础字段，
// 提审专属字段（provider_* / reviewed_by）放在本替身自己的 map 里。
// 这样「提交后回读到的 loadSignatureOwned」与「提审状态」是同一份数据，
// 不会出现「服务以为改了、回读却没改」的假绿。
type memProviderStates struct {
	sigs *memSignatureWriteRepo
	tpls *memTemplateWriteRepo
	// sigProviders / tplProviders 是按主键存的提审专属字段。
	sigProviders map[uint64]*SignatureProviderState
	tplProviders map[uint64]*TemplateProviderState
	// err 若非 nil，所有方法返回它（模拟仓储故障）。
	err error
	// saveCalls 记录写回的次数（断言「未接入时零写入」用）。
	saveCalls int
	// lastSaveExpected 记录最近一次写回的 CAS 期望状态（断言用）。
	lastSaveExpected SignatureStatus
	// lastSigWrite / lastTplWrite 是最近一次写回的载荷（断言用）。
	lastSigWrite SignatureProviderWrite
	lastTplWrite TemplateProviderWrite
	// forceNoRow 为真时读取一律返回 ErrWriteNotFound（模拟并发删除）。
	forceNoRow bool
}

func newMemProviderStates(sigs *memSignatureWriteRepo, tpls *memTemplateWriteRepo) *memProviderStates {
	return &memProviderStates{
		sigs: sigs, tpls: tpls,
		sigProviders: map[uint64]*SignatureProviderState{},
		tplProviders: map[uint64]*TemplateProviderState{},
	}
}

func (m *memProviderStates) GetSignatureProviderState(
	_ context.Context, userID, id uint64,
) (*SignatureProviderState, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.forceNoRow {
		return nil, ErrWriteNotFound
	}
	row, ok := m.sigs.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform {
		return nil, ErrWriteNotFound
	}
	base := &SignatureProviderState{
		ID: row.ID, UserID: row.UserID, Name: row.Name,
		NormalizedName: row.NormalizedName, Status: row.Status,
		ChannelType: row.ChannelType, SignType: row.SignType,
		Remark: row.Remark, RejectReason: row.RejectReason,
		ProviderKey:    row.ProviderSignID, // 占位，下面用 extra 覆盖
		ProviderSignID: row.ProviderSignID, ProviderSignName: row.ProviderSignName,
		ProviderStatus: ProviderStatus(row.ProviderStatus),
		IsDefault:      row.IsDefault, ReviewedAt: row.ReviewedAt,
		SubmittedAt: row.SubmittedAt,
	}
	if extra, ok := m.sigProviders[id]; ok {
		cp := *extra
		// 提审专属字段以 extra 为准；其余基础字段实时取自写仓储。
		base.ProviderKey = cp.ProviderKey
		base.ProviderSignID = cp.ProviderSignID
		base.ProviderSignName = cp.ProviderSignName
		base.ProviderStatus = cp.ProviderStatus
		base.ProviderStatusText = cp.ProviderStatusText
		base.ProviderReason = cp.ProviderReason
		base.ReviewedBy = cp.ReviewedBy
		base.ReviewedAt = cp.ReviewedAt
		base.SubmittedAt = cp.SubmittedAt
		base.IsDefault = cp.IsDefault
	}
	return base, nil
}

func (m *memProviderStates) SaveSignatureProviderState(
	_ context.Context, userID, id uint64,
	expected SignatureStatus, next SignatureProviderWrite,
) error {
	if m.err != nil {
		return m.err
	}
	m.saveCalls++
	m.lastSigWrite = next
	m.lastSaveExpected = expected
	row, ok := m.sigs.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || row.Status != expected {
		return ErrWriteConflict
	}
	extra, ok := m.sigProviders[id]
	if !ok {
		extra = &SignatureProviderState{ID: id, UserID: userID}
		m.sigProviders[id] = extra
	}
	extra.ProviderKey = next.ProviderKey
	extra.ProviderSignID = next.ProviderSignID
	extra.ProviderSignName = next.ProviderSignName
	extra.ProviderStatus = next.ProviderStatus
	extra.ProviderStatusText = next.ProviderStatusText
	extra.ProviderReason = next.ProviderReason
	if next.SubmittedAt != nil {
		t := *next.SubmittedAt
		extra.SubmittedAt = &t
		row.SubmittedAt = &t
	}
	if next.Status != nil {
		row.Status = *next.Status
		extra.Status = *next.Status
	}
	if next.RejectReason != nil {
		row.RejectReason = *next.RejectReason
		extra.RejectReason = *next.RejectReason
	}
	if next.ResetIsDefault {
		row.IsDefault = false
		extra.IsDefault = false
	}
	if next.ClearReviewedBy {
		extra.ReviewedBy = nil
	}
	if next.ReviewedAt != nil {
		t := *next.ReviewedAt
		extra.ReviewedAt = &t
		row.ReviewedAt = &t
	}
	return nil
}

func (m *memProviderStates) GetTemplateProviderState(
	_ context.Context, userID, id uint64,
) (*TemplateProviderState, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.forceNoRow {
		return nil, ErrWriteNotFound
	}
	row, ok := m.tpls.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform {
		return nil, ErrWriteNotFound
	}
	base := &TemplateProviderState{
		ID: row.ID, UserID: row.UserID, Name: row.Name, Scene: row.Scene,
		Content: row.Content, Remark: row.Remark,
		Status: SignatureStatus(row.Status), RejectReason: row.RejectReason,
	}
	if extra, ok := m.tplProviders[id]; ok {
		cp := *extra
		base.ProviderKey = cp.ProviderKey
		base.ProviderTemplateID = cp.ProviderTemplateID
		base.ProviderStatus = cp.ProviderStatus
		base.ProviderStatusText = cp.ProviderStatusText
		base.ProviderReason = cp.ProviderReason
		base.ReviewedBy = cp.ReviewedBy
		base.ReviewedAt = cp.ReviewedAt
		base.SubmittedAt = cp.SubmittedAt
	}
	return base, nil
}

func (m *memProviderStates) SaveTemplateProviderState(
	_ context.Context, userID, id uint64,
	expected SignatureStatus, next TemplateProviderWrite,
) error {
	if m.err != nil {
		return m.err
	}
	m.saveCalls++
	m.lastTplWrite = next
	m.lastSaveExpected = expected
	row, ok := m.tpls.rows[id]
	if !ok || row.UserID != userID || row.IsPlatform || SignatureStatus(row.Status) != expected {
		return ErrWriteConflict
	}
	extra, ok := m.tplProviders[id]
	if !ok {
		extra = &TemplateProviderState{ID: id, UserID: userID}
		m.tplProviders[id] = extra
	}
	extra.ProviderKey = next.ProviderKey
	extra.ProviderTemplateID = next.ProviderTemplateID
	extra.ProviderStatus = next.ProviderStatus
	extra.ProviderStatusText = next.ProviderStatusText
	extra.ProviderReason = next.ProviderReason
	if next.SubmittedAt != nil {
		t := *next.SubmittedAt
		extra.SubmittedAt = &t
	}
	if next.Status != nil {
		row.Status = string(*next.Status)
		extra.Status = *next.Status
	}
	if next.RejectReason != nil {
		row.RejectReason = *next.RejectReason
		extra.RejectReason = *next.RejectReason
	}
	if next.ClearReviewedBy {
		extra.ReviewedBy = nil
	}
	if next.ReviewedAt != nil {
		t := *next.ReviewedAt
		extra.ReviewedAt = &t
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 成功：提交签名
// ─────────────────────────────────────────────────────────────

// TestSubmitSignatureSuccess draft → 202，本地 pending，上游字段落库。
func TestSubmitSignatureSuccess(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(700, 508, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/700/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("draft 提交应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[700].Status; got != SignaturePending {
		t.Fatalf("提交后本地应为 pending，实际 %q", got)
	}
	extra := f.providerStates.sigProviders[700]
	if extra == nil {
		t.Fatal("提审状态未写回")
	}
	if extra.ProviderStatus != ProviderStatusPending || extra.ProviderSignID != "remote-sig-1" {
		t.Fatalf("上游字段落库错误：%+v", extra)
	}
	if f.provider.gotSubmitSigReq.Name == "" {
		t.Fatal("提交入参的签名名不能为空（上游靠它展示）")
	}
	if f.provider.gotSubmitSigReq.RemoteID != "" {
		t.Fatalf("首次提交不应带 RemoteID（上游会当成修改），实际 %q", f.provider.gotSubmitSigReq.RemoteID)
	}
}

// TestSubmitSignatureResubmitCarriesRemoteID 驳回后重提必须带上游 ID（走「修改」）。
func TestSubmitSignatureResubmitCarriesRemoteID(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedSignature(701, 508, SignatureRejected)
	row.ProviderSignID = "remote-sig-9"
	f.providerStates.sigProviders[701] = &SignatureProviderState{
		ProviderSignID: "remote-sig-9", ProviderStatus: ProviderStatusRejected,
		ProviderReason: "资料不全",
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/701/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("驳回后重提应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.provider.gotSubmitSigReq.RemoteID != "remote-sig-9" {
		t.Fatalf("重提必须带上游 ID，实际 %q", f.provider.gotSubmitSigReq.RemoteID)
	}
}

// TestSubmitSignatureImmediateApproval 上游即时通过 → 本地直接 approved。
func TestSubmitSignatureImmediateApproval(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(702, 508, SignatureDraft)
	f.provider.submitSig = &ProviderSignature{
		RemoteID: "remote-sig-2", Name: "测试签名",
		Status: ProviderStatusApproved, StatusText: "已通过",
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/702/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[702].Status; got != SignatureApproved {
		t.Fatalf("上游即时通过后本地应为 approved，实际 %q", got)
	}
	// 一次 CAS 写完终态：不应有第二次写（第二次写会留下「第一次成功、
	// 第二次失败」的中间态）。
	if f.providerStates.saveCalls != 1 {
		t.Fatalf("上游即时通过应只写一次（一次 CAS 到终态），实际 %d 次",
			f.providerStates.saveCalls)
	}
	// 写回的 expected 必须是读到的旧状态（draft），否则 CAS 形同虚设。
	if f.providerStates.lastSaveExpected != SignatureDraft {
		t.Fatalf("CAS 的期望状态应为 draft，实际 %q", f.providerStates.lastSaveExpected)
	}
}

// TestSubmitSignatureImmediateRejection 上游即时驳回 → 本地 rejected + 原因。
func TestSubmitSignatureImmediateRejection(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(703, 508, SignatureDraft)
	f.provider.submitSig = &ProviderSignature{
		RemoteID: "remote-sig-3", Name: "测试签名",
		Status: ProviderStatusRejected, StatusText: "驳回", Reason: "签名含违规词",
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/703/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	row := f.sigs.rows[703]
	if row.Status != SignatureRejected {
		t.Fatalf("上游即时驳回后本地应为 rejected，实际 %q", row.Status)
	}
	if row.RejectReason != "签名含违规词" {
		t.Fatalf("驳回原因应落库，实际 %q", row.RejectReason)
	}
}

// ─────────────────────────────────────────────────────────────
// 成功：提交模板
// ─────────────────────────────────────────────────────────────

// TestSubmitTemplateSuccess draft → 202，本地 pending，上游字段落库。
func TestSubmitTemplateSuccess(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(710, 508, templateStatusDraft)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates/710/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("draft 提交应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.tpls.rows[710].Status; got != templateStatusPendingDB {
		t.Fatalf("提交后本地应为 pending，实际 %q", got)
	}
	extra := f.providerStates.tplProviders[710]
	if extra == nil || extra.ProviderTemplateID != "remote-tpl-1" {
		t.Fatalf("上游字段落库错误：%+v", extra)
	}
	if f.provider.gotSubmitTplReq.Scene == "" {
		t.Fatal("提交入参的 scene 不能为空（上游按场景建模板）")
	}
}

// TestSubmitTemplateImmediateApproval 上游即时通过 → 本地 approved。
func TestSubmitTemplateImmediateApproval(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(711, 508, templateStatusDraft)
	f.provider.submitTpl = &ProviderTemplate{
		RemoteID: "remote-tpl-2", Name: "测试模板",
		Status: ProviderStatusApproved, StatusText: "已通过",
	}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates/711/submit", nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("应 202，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.tpls.rows[711].Status; got != templateStatusApproved {
		t.Fatalf("上游即时通过后应为 approved，实际 %q", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 成功：同步
// ─────────────────────────────────────────────────────────────

// TestSyncSignatureAppliesUpstreamApproval 同步把上游 approved 落到本地。
func TestSyncSignatureAppliesUpstreamApproval(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedSignature(720, 508, SignaturePending)
	row.ProviderSignID = "remote-sig-7"
	f.provider.fetchSigs = []ProviderSignature{{
		RemoteID: "remote-sig-7", Name: "测试签名",
		Status: ProviderStatusApproved, StatusText: "已通过",
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/720/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("同步应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[720].Status; got != SignatureApproved {
		t.Fatalf("上游通过后本地应为 approved，实际 %q", got)
	}
}

// TestSyncSignatureUpstreamRejected 上游驳回 → 本地 rejected + 原因。
func TestSyncSignatureUpstreamRejected(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedSignature(721, 508, SignaturePending)
	row.ProviderSignID = "remote-sig-8"
	f.provider.fetchSigs = []ProviderSignature{{
		RemoteID: "remote-sig-8", Name: "测试签名",
		Status: ProviderStatusRejected, Reason: "签名主体与资质不符",
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/721/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("同步应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[721].Status; got != SignatureRejected {
		t.Fatalf("上游驳回后本地应为 rejected，实际 %q", got)
	}
}

// TestSyncSignatureOfflineIsTerminal offline 是终态：同步不得改回 approved。
func TestSyncSignatureOfflineIsTerminal(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedSignature(722, 508, SignatureOffline)
	row.ProviderSignID = "remote-sig-10"
	f.provider.fetchSigs = []ProviderSignature{{
		RemoteID: "remote-sig-10", Name: "测试签名",
		Status: ProviderStatusApproved,
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/722/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("同步应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[722].Status; got != SignatureOffline {
		t.Fatalf("offline 是终态，同步不得改回，实际 %q", got)
	}
}

// TestSyncSignatureManualRejectionNotOverridden 人工驳回优先于上游通过。
func TestSyncSignatureManualRejectionNotOverridden(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedSignature(723, 508, SignatureRejected)
	row.ProviderSignID = "remote-sig-11"
	reviewer := uint64(1)
	f.providerStates.sigProviders[723] = &SignatureProviderState{
		ProviderSignID: "remote-sig-11", ReviewedBy: &reviewer,
	}
	f.provider.fetchSigs = []ProviderSignature{{
		RemoteID: "remote-sig-11", Name: "测试签名",
		Status: ProviderStatusApproved,
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/723/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("同步应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[723].Status; got != SignatureRejected {
		t.Fatalf("人工驳回不得被上游通过覆盖，实际 %q", got)
	}
}

// TestSyncSignatureUpstreamMissingIs200 上游没有该签名 → 200 且本地原样。
func TestSyncSignatureUpstreamMissingIs200(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(724, 508, SignaturePending)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/724/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("上游暂无该签名应 200（不是错误），实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[724].Status; got != SignaturePending {
		t.Fatalf("本地状态不应被改动，实际 %q", got)
	}
	if f.providerStates.saveCalls != 0 {
		t.Fatalf("无匹配时不应写库，实际写了 %d 次", f.providerStates.saveCalls)
	}
}

// TestSyncSignatureNoChangeSkipsWrite 上游结论没变时零写入。
//
// 这条守卫的是「provider_synced_at 全表刷新」：如果每次同步都写库，
// 「更新 N 条」会永远等于「检查 N 条」，运维无法从日志看出真实变化量。
func TestSyncSignatureNoChangeSkipsWrite(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedSignature(725, 508, SignaturePending)
	row.ProviderSignID = "remote-sig-12"
	row.ProviderSignName = "测试签名"
	f.providerStates.sigProviders[725] = &SignatureProviderState{
		ProviderKey: "mcloud", ProviderSignID: "remote-sig-12", ProviderSignName: "测试签名",
		ProviderStatus: ProviderStatusPending, ProviderStatusText: "审核中",
	}
	f.provider.fetchSigs = []ProviderSignature{{
		RemoteID: "remote-sig-12", Name: "测试签名",
		Status: ProviderStatusPending, StatusText: "审核中",
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/725/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.providerStates.saveCalls != 0 {
		t.Fatalf("结论无变化时不应写库，实际写了 %d 次", f.providerStates.saveCalls)
	}
}

// TestSyncSignatureMatchesByNameFallback 无上游 ID 时按归一化名匹配。
func TestSyncSignatureMatchesByNameFallback(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(726, 508, SignaturePending)
	f.provider.fetchSigs = []ProviderSignature{{
		RemoteID: "remote-sig-13", Name: "【测试签名】",
		Status: ProviderStatusApproved,
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/726/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.sigs.rows[726].Status; got != SignatureApproved {
		t.Fatalf("归一化名匹配后应 approved，实际 %q", got)
	}
}

// TestSyncTemplateAppliesUpstreamRejection 模板同步：上游驳回落到本地。
func TestSyncTemplateAppliesUpstreamRejection(t *testing.T) {
	f := newWriteFixture(t)
	row := f.seedTemplate(730, 508, templateStatusPendingDB)
	row.Status = templateStatusPendingDB
	f.providerStates.tplProviders[730] = &TemplateProviderState{
		ProviderTemplateID: "remote-tpl-9",
	}
	f.provider.fetchTpls = []ProviderTemplate{{
		RemoteID: "remote-tpl-9", Name: "测试模板",
		Status: ProviderStatusRejected, Reason: "模板变量与行业不符",
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates/730/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("同步应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.tpls.rows[730].Status; got != templateStatusRejected {
		t.Fatalf("上游驳回后本地应为 rejected，实际 %q", got)
	}
}

// TestSyncTemplateOfflineIsTerminal 模板 offline 同样是终态。
func TestSyncTemplateOfflineIsTerminal(t *testing.T) {
	f := newWriteFixture(t)
	f.seedTemplate(731, 508, templateStatusOffline)
	f.providerStates.tplProviders[731] = &TemplateProviderState{ProviderTemplateID: "remote-tpl-10"}
	f.provider.fetchTpls = []ProviderTemplate{{
		RemoteID: "remote-tpl-10", Name: "测试模板", Status: ProviderStatusApproved,
	}}
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/templates/731/sync", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if got := f.tpls.rows[731].Status; got != templateStatusOffline {
		t.Fatalf("offline 是终态，实际 %q", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 未接入：显式拒绝（本批最重要的一类）
// ─────────────────────────────────────────────────────────────

// TestSubmitWithoutProviderIs422 未注入客户端 → 422，且本地零写入。
//
// 这是「绝不伪造成功」的执行点：若这条挂了，租户会以为签名已提审。
func TestSubmitWithoutProviderIs422(t *testing.T) {
	cases := []struct {
		name   string
		method string
		path   string
		seed   func(f *writeFixture)
	}{
		{"提交签名", http.MethodPost, "/client/sms/signatures/800/submit",
			func(f *writeFixture) { f.seedSignature(800, 508, SignatureDraft) }},
		{"同步签名", http.MethodPost, "/client/sms/signatures/800/sync",
			func(f *writeFixture) { f.seedSignature(800, 508, SignaturePending) }},
		{"提交模板", http.MethodPost, "/client/sms/templates/800/submit",
			func(f *writeFixture) { f.seedTemplate(800, 508, templateStatusDraft) }},
		{"同步模板", http.MethodPost, "/client/sms/templates/800/sync",
			func(f *writeFixture) { f.seedTemplate(800, 508, templateStatusPendingDB) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newWriteFixture(t)
			f.withoutProvider(t)
			c.seed(f)
			// 记下响应前的状态快照：未接入时本地必须**逐字不变**。
			sigBefore := f.sigs.rows[800]
			var sigStatus SignatureStatus
			if sigBefore != nil {
				sigStatus = sigBefore.Status
			}
			tplBefore := f.tpls.rows[800]
			var tplStatus string
			if tplBefore != nil {
				tplStatus = tplBefore.Status
			}
			rec := doJSON(t, f.router(t), c.method, c.path, nil)
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("上游未接入应 422，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "SMS_CHANNEL_UNAVAILABLE") {
				t.Fatalf("应为 SMS_CHANNEL_UNAVAILABLE，实际 %s", rec.Body.String())
			}
			if f.sigs.rows[800] != nil && f.sigs.rows[800].Status != sigStatus {
				t.Fatalf("本地签名状态被改动：%q → %q", sigStatus, f.sigs.rows[800].Status)
			}
			if f.tpls.rows[800] != nil && f.tpls.rows[800].Status != tplStatus {
				t.Fatalf("本地模板状态被改动：%q → %q", tplStatus, f.tpls.rows[800].Status)
			}
			if f.providerStates.saveCalls != 0 {
				t.Fatalf("未接入时不得写提审状态，实际 %d 次", f.providerStates.saveCalls)
			}
		})
	}
}

// TestUnavailableProviderClientRejects 显式桩本身必须拒绝（不经服务层）。
//
// 单独测桩：装配层可能显式注入它（而不是留 nil），两条路径的行为必须一致。
func TestUnavailableProviderClientRejects(t *testing.T) {
	ctx := context.Background()
	stub := UnavailableProviderClient{Reason: "SMS_PROVIDER 未配置"}
	if stub.ProviderKey() != "" {
		t.Fatalf("桩不应有 provider key，实际 %q", stub.ProviderKey())
	}
	calls := []struct {
		name string
		call func() error
	}{
		{"SubmitSignature", func() error {
			_, err := stub.SubmitSignature(ctx, ProviderSignatureRequest{})
			return err
		}},
		{"FetchSignatures", func() error { _, err := stub.FetchSignatures(ctx); return err }},
		{"SubmitTemplate", func() error {
			_, err := stub.SubmitTemplate(ctx, ProviderTemplateRequest{})
			return err
		}},
		{"FetchTemplates", func() error { _, err := stub.FetchTemplates(ctx); return err }},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			err := c.call()
			if !errors.Is(err, ErrProviderNotConfigured) {
				t.Fatalf("桩必须返回 ErrProviderNotConfigured，实际 %v", err)
			}
			if !strings.Contains(err.Error(), "SMS_PROVIDER 未配置") {
				t.Fatalf("部署说明应带进错误，实际 %q", err.Error())
			}
		})
	}
}

// TestSubmitWithExplicitStubIs422 显式注入桩与留 nil 的行为必须一致。
func TestSubmitWithExplicitStubIs422(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(801, 508, SignatureDraft)
	svc, err := NewWriteService(WriteDeps{
		Signatures: f.sigs, Templates: f.tpls, Channels: f.channels,
		Grants: f.grants, Accounts: f.accounts, Pricing: f.pricing,
		Guards:         f.guards,
		Provider:       UnavailableProviderClient{Reason: "本地无网关"},
		ProviderStates: f.providerStates,
		Clock:          func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	_, svcErr := svc.SubmitSignature(context.Background(), 508, 801)
	if !errors.Is(svcErr, ErrProviderNotConfigured) {
		t.Fatalf("显式桩必须让服务返回 ErrProviderNotConfigured，实际 %v", svcErr)
	}
	if f.sigs.rows[801].Status != SignatureDraft {
		t.Fatalf("未接入时本地不得改动，实际 %q", f.sigs.rows[801].Status)
	}
	if f.providerStates.saveCalls != 0 {
		t.Fatalf("未接入时不得写库，实际 %d 次", f.providerStates.saveCalls)
	}
}

// TestUnavailableProviderDetailCarriesReason 「未接入」的 problem detail 必须
// 带上部署说明，且状态码是 422（不是 500、不是 200）。
//
// 这条守卫的是排障路径：只写「上游未接入」会让运维去查通道路由表，
// 而真相是部署时没配驱动。理由来自桩的 `Reason`，经
// `*providerUnavailableError` 取回（不是解析错误字符串）。
func TestUnavailableProviderDetailCarriesReason(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(844, 508, SignatureDraft)
	svc, err := NewWriteService(WriteDeps{
		Signatures: f.sigs, Templates: f.tpls, Channels: f.channels,
		Grants: f.grants, Accounts: f.accounts, Pricing: f.pricing, Guards: f.guards,
		Provider:       UnavailableProviderClient{Reason: "SMS_PROVIDER 未配置"},
		ProviderStates: f.providerStates,
		Clock:          func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	h, err := NewWriteHandler(WriteHandlerDeps{
		Service: svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			return &authz.Claims{Subject: "508", Type: authz.TypClient}, true
		},
	})
	if err != nil {
		t.Fatalf("构造 handler 失败: %v", err)
	}
	rec := doJSON(t, h.Routes(), http.MethodPost, "/client/sms/signatures/844/submit", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if err = json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v", err)
	}
	if !strings.Contains(p.Detail, "SMS_PROVIDER 未配置") {
		t.Fatalf("detail 必须带部署说明，实际 %q", p.Detail)
	}
	if !strings.Contains(p.Detail, "本地数据未做任何修改") {
		t.Fatalf("detail 必须说明本地零写入，实际 %q", p.Detail)
	}
	if p.Code != errs.CodeSMSChannelUnavailable {
		t.Fatalf("错误码应为 SMS_CHANNEL_UNAVAILABLE，实际 %q", p.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 鉴权：401 / 403 / 越权 404
// ─────────────────────────────────────────────────────────────

// TestProviderRequiresIdentity 无 claims → 401。
func TestProviderRequiresIdentity(t *testing.T) {
	f := newWriteFixture(t)
	f.claimsOK = false
	f.seedSignature(810, 508, SignatureDraft)
	for _, path := range []string{
		"/client/sms/signatures/810/submit",
		"/client/sms/signatures/810/sync",
	} {
		rec := doJSON(t, f.router(t), http.MethodPost, path, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s 无令牌应 401，实际 %d：%s", path, rec.Code, rec.Body.String())
		}
	}
	if f.sigs.rows[810].Status != SignatureDraft {
		t.Fatalf("401 不得改动状态，实际 %q", f.sigs.rows[810].Status)
	}
}

// TestProviderRejectsWrongTokenType 管理端令牌打会员端 → 403。
func TestProviderRejectsWrongTokenType(t *testing.T) {
	f := newWriteFixture(t).withAdmin()
	f.seedSignature(811, 508, SignatureDraft)
	for _, path := range []string{
		"/client/sms/signatures/811/submit",
		"/client/sms/signatures/811/sync",
		"/client/sms/templates/811/submit",
		"/client/sms/templates/811/sync",
	} {
		rec := doJSON(t, f.router(t), http.MethodPost, path, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s admin 令牌应 403，实际 %d：%s", path, rec.Code, rec.Body.String())
		}
	}
}

// TestProviderCrossTenantIs404 他人资源与不存在返回同一个 404 体。
//
// 同形性按**资源类型**分组比较：签名与模板的 404 detail 文案本就不同
// （「资源不存在」/「模板不存在」是既有的领域哨兵区分），但同一类型内
// 「存在但属于他人」与「根本不存在」必须逐字一致——否则就提供了
// 「这个 ID 存在吗」的预言机。
func TestProviderCrossTenantIs404(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(820, 999, SignatureDraft) // 属于他人
	f.seedTemplate(820, 999, templateStatusDraft)

	groups := map[string][]string{
		"签名": {
			"/client/sms/signatures/820/submit",
			"/client/sms/signatures/820/sync",
			"/client/sms/signatures/999999/submit",
			"/client/sms/signatures/999999/sync",
		},
		"模板": {
			"/client/sms/templates/820/submit",
			"/client/sms/templates/820/sync",
			"/client/sms/templates/999999/submit",
			"/client/sms/templates/999999/sync",
		},
	}
	for group, paths := range groups {
		var bodies []string
		for _, path := range paths {
			rec := doJSON(t, f.router(t), http.MethodPost, path, nil)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s 应 404，实际 %d：%s", path, rec.Code, rec.Body.String())
			}
			var p errs.Problem
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
				t.Fatalf("%s 解析 problem 失败: %v", path, err)
			}
			// instance 天然不同（URL 不同），比对其余字段。
			p.Instance = ""
			raw, err := json.Marshal(p)
			if err != nil {
				t.Fatalf("序列化 problem 失败: %v", err)
			}
			bodies = append(bodies, string(raw))
		}
		for i := 1; i < len(bodies); i++ {
			if bodies[i] != bodies[0] {
				t.Fatalf("%s：越权与不存在的 404 体必须同形：\n%s\nvs\n%s", group, bodies[0], bodies[i])
			}
		}
	}
	if f.sigs.rows[820].Status != SignatureDraft {
		t.Fatalf("越权请求不得改动他人数据，实际 %q", f.sigs.rows[820].Status)
	}
}

// TestProviderStateCrossTenantIs404 provider 投影读取失败 → 404（不是 500）。
func TestProviderStateCrossTenantIs404(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(821, 508, SignatureDraft)
	f.providerStates.forceNoRow = true
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/821/submit", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("投影读取无行应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// 状态机与装配失败
// ─────────────────────────────────────────────────────────────

// TestSubmitSignatureOfflineIs409 offline 是终态，提交必须 409。
func TestSubmitSignatureOfflineIs409(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(830, 508, SignatureOffline)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/830/submit", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("offline 提交应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.provider.submitSigCalls != 0 {
		t.Fatalf("状态机拒绝时不应调用上游，实际调用 %d 次", f.provider.submitSigCalls)
	}
}

// TestSubmitApprovedIs409 已通过的签名不能重复提交。
func TestSubmitApprovedIs409(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(831, 508, SignatureApproved)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/831/submit", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("approved 提交应 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestSubmitWithoutProviderStillChecksOwnership 上游未接入也必须先判归属。
//
// 顺序错了会让 422 先于 404 返回，越权请求就能区分「签名存在」与「不存在」。
func TestSubmitWithoutProviderStillChecksOwnership(t *testing.T) {
	f := newWriteFixture(t)
	f.withoutProvider(t)
	f.seedSignature(832, 999, SignatureDraft)
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/832/submit", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权必须 404（不能因上游未接入先返回 422），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestProviderHalfConfiguredIs500 只给客户端不给仓储 → 构造期拒绝。
func TestProviderHalfConfiguredIs500(t *testing.T) {
	f := newWriteFixture(t)
	_, err := NewWriteService(WriteDeps{
		Signatures: f.sigs, Templates: f.tpls, Channels: f.channels,
		Grants: f.grants, Accounts: f.accounts, Pricing: f.pricing,
		Provider: newMemProviderClient(), // 只给客户端
		Clock:    func() time.Time { return f.now },
	})
	if err == nil {
		t.Fatal("提审能力半配必须在构造期拒绝")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("应为 PLT_INTERNAL，实际 %T %v", err, err)
	}
}

// TestProviderStateStoreFailureIs500 仓储故障 → 5xx，不得返回零值。
func TestProviderStateStoreFailureIs500(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(840, 508, SignatureDraft)
	saveErr := errors.New("db down")
	f.providerStates.err = saveErr
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/840/submit", nil)
	if rec.Code < 500 {
		t.Fatalf("仓储故障应 5xx，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.sigs.rows[840].Status != SignatureDraft {
		t.Fatalf("写回失败时本地不应停在中间态，实际 %q", f.sigs.rows[840].Status)
	}
}

// TestProviderUpstreamFailureIs502 上游调用失败 → 502（不是 500，也不是 422）。
func TestProviderUpstreamFailureIs502(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(841, 508, SignatureDraft)
	f.provider.submitSigErr = errors.New("upstream: dial tcp 10.0.0.1:443: connect: connection refused")
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/841/submit", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("上游失败应 502，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if f.sigs.rows[841].Status != SignatureDraft {
		t.Fatalf("上游失败时本地不得改动，实际 %q", f.sigs.rows[841].Status)
	}
	if f.providerStates.saveCalls != 0 {
		t.Fatalf("上游失败时不得写库，实际 %d 次", f.providerStates.saveCalls)
	}
	// 上游原始错误文本绝不外泄（可能含凭据回显）。
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("上游原始错误不得进响应体：%s", rec.Body.String())
	}
}

// TestSyncUpstreamFetchFailureIs502 拉列表失败 → 502。
func TestSyncUpstreamFetchFailureIs502(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(842, 508, SignaturePending)
	f.provider.fetchSigErr = errors.New("upstream: timeout")
	rec := doJSON(t, f.router(t), http.MethodPost, "/client/sms/signatures/842/sync", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("拉列表失败应 502，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestSubmitProviderNilResultIs500 驱动返回 (nil, nil) → 500（实现缺陷）。
func TestSubmitProviderNilResultIs500(t *testing.T) {
	f := newWriteFixture(t)
	f.seedSignature(843, 508, SignatureDraft)
	f.provider.submitSig = nil
	f.provider.submitSigErr = nil
	// 让替身返回 nil：直接把替身换成 nilResultProvider。
	svc, err := NewWriteService(WriteDeps{
		Signatures: f.sigs, Templates: f.tpls, Channels: f.channels,
		Grants: f.grants, Accounts: f.accounts, Pricing: f.pricing,
		Guards: f.guards, Provider: nilResultProvider{newMemProviderClient()},
		ProviderStates: f.providerStates,
		Clock:          func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	_, svcErr := svc.SubmitSignature(context.Background(), 508, 843)
	e := errs.As(svcErr)
	if e == nil || e.Code != errs.CodePLTInternal {
		t.Fatalf("(nil, nil) 必须报 PLT_INTERNAL，实际 %T %v", svcErr, svcErr)
	}
}

// nilResultProvider 的 SubmitSignature / SubmitTemplate 返回 (nil, nil)。
//
// 嵌入指针而不是值：`memProviderClient` 的方法都是指针接收者，
// 只有 `nilResultProvider`（值类型）嵌 `*memProviderClient` 才能让
// 其余三个方法被提升进来；否则它不满足接口。
type nilResultProvider struct{ *memProviderClient }

func (nilResultProvider) SubmitSignature(context.Context, ProviderSignatureRequest) (*ProviderSignature, error) {
	return nil, nil
}

func (nilResultProvider) SubmitTemplate(context.Context, ProviderTemplateRequest) (*ProviderTemplate, error) {
	return nil, nil
}

// ─────────────────────────────────────────────────────────────
// 纯函数：状态决策与匹配
// ─────────────────────────────────────────────────────────────

// TestDecideProviderStatus 逐条断言上游结论 → 本地动作。
func TestDecideProviderStatus(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	reviewer := uint64(7)
	cases := []struct {
		name        string
		cur         SignatureStatus
		reviewer    *uint64
		remote      ProviderStatus
		wantStatus  *SignatureStatus
		wantReset   bool
		wantClearBy bool
	}{
		{"上游通过 → approved", SignaturePending, nil, ProviderStatusApproved,
			ptrStatus(SignatureApproved), false, true},
		{"上游驳回 → rejected", SignaturePending, nil, ProviderStatusRejected,
			ptrStatus(SignatureRejected), true, false},
		{"上游删除 → offline", SignatureApproved, nil, ProviderStatusDeleted,
			ptrStatus(SignatureOffline), true, false},
		{"上游仍待审 → 不动", SignaturePending, nil, ProviderStatusPending, nil, false, false},
		{"上游 not_required → 不动", SignaturePending, nil, ProviderStatusNotRequired, nil, false, false},
		{"本地 offline 是终态", SignatureOffline, nil, ProviderStatusApproved, nil, false, false},
		{"人工驳回不被覆盖", SignatureRejected, &reviewer, ProviderStatusApproved, nil, false, false},
		{"本地 rejected 非人工 → 可被通过", SignatureRejected, nil, ProviderStatusApproved,
			ptrStatus(SignatureApproved), false, true},
		{"上游未知状态 → 不动", SignaturePending, nil, ProviderStatus("weird"), nil, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			act := decideProviderStatus(c.cur, c.reviewer, nil, c.remote, "原因", "签名", now)
			if (act.Status == nil) != (c.wantStatus == nil) {
				t.Fatalf("Status 期望 %v，实际 %v", c.wantStatus, act.Status)
			}
			if act.Status != nil && *act.Status != *c.wantStatus {
				t.Fatalf("Status 期望 %q，实际 %q", *c.wantStatus, *act.Status)
			}
			if act.ResetIsDefault != c.wantReset {
				t.Fatalf("ResetIsDefault 期望 %v，实际 %v", c.wantReset, act.ResetIsDefault)
			}
			if act.ClearReviewedBy != c.wantClearBy {
				t.Fatalf("ClearReviewedBy 期望 %v，实际 %v", c.wantClearBy, act.ClearReviewedBy)
			}
		})
	}
}

// TestDecideProviderStatusRejectedReasonEmpty 上游驳回但没给原因 → 用默认文案。
func TestDecideProviderStatusRejectedReasonEmpty(t *testing.T) {
	act := decideProviderStatus(SignaturePending, nil, nil, ProviderStatusRejected, "",
		"签名", time.Unix(0, 0).UTC())
	if act.RejectReason == nil || *act.RejectReason != "上游审核未通过" {
		t.Fatalf("空原因应回落默认文案，实际 %v", act.RejectReason)
	}
}

// TestPlanSignatureSubmitKeepsPendingWhenUpstreamPending 上游仍待审时提交停在 pending。
func TestPlanSignatureSubmitKeepsPendingWhenUpstreamPending(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	cur := &SignatureProviderState{ID: 1, Status: SignatureDraft}
	next := planSignatureRemote(cur, &ProviderSignature{
		RemoteID: "r1", Status: ProviderStatusPending,
	}, "mcloud", true, now)
	if next.Status == nil || *next.Status != SignaturePending {
		t.Fatalf("提交后应 pending，实际 %v", next.Status)
	}
	if next.SubmittedAt == nil {
		t.Fatal("提交必须写 provider_submitted_at")
	}
	if next.SyncedAt.IsZero() {
		t.Fatal("提交必须写 provider_synced_at")
	}
}

// TestPlanSyncNeverTouchesSubmittedAt 同步不得改 provider_submitted_at。
func TestPlanSyncNeverTouchesSubmittedAt(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	cur := &SignatureProviderState{ID: 1, Status: SignaturePending}
	next := planSignatureRemote(cur, &ProviderSignature{
		RemoteID: "r1", Status: ProviderStatusApproved,
	}, "mcloud", false, now)
	if next.SubmittedAt != nil {
		t.Fatal("同步不应触碰 provider_submitted_at")
	}
}

// TestMatchProviderSignaturePrefersRemoteID 上游 ID 优先于名称。
func TestMatchProviderSignaturePrefersRemoteID(t *testing.T) {
	cur := &SignatureProviderState{NormalizedName: "甲", ProviderSignID: "r2"}
	list := []ProviderSignature{
		{RemoteID: "r1", Name: "甲", Status: ProviderStatusRejected},
		{RemoteID: "r2", Name: "乙", Status: ProviderStatusApproved},
	}
	got := matchProviderSignature(cur, list)
	if got == nil || got.RemoteID != "r2" {
		t.Fatalf("应优先按上游 ID 匹配，实际 %+v", got)
	}
}

// TestMatchProviderSignatureNoMatch 没有匹配项 → nil（不是空结构体）。
func TestMatchProviderSignatureNoMatch(t *testing.T) {
	cur := &SignatureProviderState{NormalizedName: "丙", ProviderSignID: "r9"}
	if got := matchProviderSignature(cur, []ProviderSignature{{RemoteID: "r1", Name: "甲"}}); got != nil {
		t.Fatalf("不应匹配，实际 %+v", got)
	}
}

// TestProviderClipRuneAware 按字符数截断（不是字节数）。
func TestProviderClipRuneAware(t *testing.T) {
	// 4 个汉字 = 12 字节，但只有 4 个字符。
	got := providerClip("  测试签名  ", 2)
	if got != "测试" {
		t.Fatalf("应按字符截断并去空白，实际 %q", got)
	}
	if got := providerClip("  x  ", 0); got != "" {
		t.Fatalf("limit=0 应返回空串，实际 %q", got)
	}
}

// TestNormalizeProviderStatusEmptyIsPending 空状态按 pending（旧库同口径）。
func TestNormalizeProviderStatusEmptyIsPending(t *testing.T) {
	if got := normalizeProviderStatus(""); got != ProviderStatusPending {
		t.Fatalf("空状态应为 pending，实际 %q", got)
	}
	if got := normalizeProviderStatus(" APPROVED "); got != ProviderStatusApproved {
		t.Fatalf("应去空白并小写，实际 %q", got)
	}
	if got := normalizeProviderStatus("WEIRD"); got != ProviderStatus("weird") {
		t.Fatalf("未知值不得折叠，实际 %q", got)
	}
}

// ptrStatus 返回指向 v 的新指针。
func ptrStatus(v SignatureStatus) *SignatureStatus { return &v }


// ListPendingSignatureStates 是批量同步的测试替身。
func (m *memProviderStates) ListPendingSignatureStates(
	_ context.Context, _ int,
) ([]SignatureProviderState, error) {
	if m.err != nil {
		return nil, m.err
	}
	out := make([]SignatureProviderState, 0, len(m.sigProviders))
	for _, st := range m.sigProviders {
		if st.Status == SignaturePending {
			out = append(out, *st)
		}
	}
	return out, nil
}

// ListPendingTemplateStates 是批量同步的测试替身。
func (m *memProviderStates) ListPendingTemplateStates(
	_ context.Context, _ int,
) ([]TemplateProviderState, error) {
	if m.err != nil {
		return nil, m.err
	}
	out := make([]TemplateProviderState, 0, len(m.tplProviders))
	for _, st := range m.tplProviders {
		if st.Status == SignaturePending {
			out = append(out, *st)
		}
	}
	return out, nil
}
